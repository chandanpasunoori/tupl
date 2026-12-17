// Package redis is a datastore on Redis (or Valkey), for low-latency or
// simple setups on a single node.
//
// Every operation is one Lua script, so writes are atomic and serialised,
// and each read checks its revision against the history in the same script.
// Durability is the server's: with appendfsync always no acknowledged write
// is lost; with everysec a crash may lose up to a second of them. Only
// commands that Redis 7.2 also has are used.
package redis

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	goredis "github.com/redis/go-redis/v9"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

// MaxDelete is the most relationships one Delete removes. A script blocks
// the whole server while it runs, so a larger delete fails with ErrTooMany
// unless AllowPartial is set; then it deletes MaxDelete and reports More.
const MaxDelete = 10_000

var (
	//go:embed common.lua
	common string
	//go:embed write.lua
	writeLua string
	//go:embed delete.lua
	deleteLua string
	//go:embed schema.lua
	schemaLua string
	//go:embed query.lua
	queryLua string
	//go:embed queryeach.lua
	queryEachLua string
	//go:embed schemaread.lua
	schemaReadLua string
	//go:embed changes.lua
	changesLua string
	//go:embed compact.lua
	compactLua string
	//go:embed init.lua
	initLua string
	//go:embed sweep.lua
	sweepLua string
)

func script(body string) *goredis.Script { return goredis.NewScript(common + "\n" + body) }

var (
	writeScript      = script(writeLua)
	deleteScript     = script(deleteLua)
	schemaScript     = script(schemaLua)
	queryScript      = script(queryLua)
	queryEachScript  = script(queryEachLua)
	schemaReadScript = script(schemaReadLua)
	changesScript    = script(changesLua)
	compactScript    = script(compactLua)
	initScript       = script(initLua)
	sweepScript      = script(sweepLua)
)

// Option configures a Store.
type Option func(*config)

type config struct {
	prefix    string
	retention time.Duration
	now       func() time.Time
	poll      time.Duration
	log       *slog.Logger
}

// WithPrefix sets the name all of the store's keys share. Default "tupl".
func WithPrefix(name string) Option { return func(c *config) { c.prefix = name } }

// WithRetention sets how long a superseded revision stays readable. Default
// one hour.
func WithRetention(d time.Duration) Option { return func(c *config) { c.retention = d } }

// WithClock sets the clock used for retention, instead of the server's. For
// tests.
func WithClock(now func() time.Time) Option { return func(c *config) { c.now = now } }

// WithPollInterval sets how long Watch blocks waiting for a change before
// checking the history again. Default 1s.
func WithPollInterval(d time.Duration) Option { return func(c *config) { c.poll = d } }

// WithLogger sets where background failures are logged. Default slog.Default().
func WithLogger(l *slog.Logger) Option { return func(c *config) { c.log = l } }

// Store is a Redis Datastore.
type Store struct {
	cfg    config
	client *goredis.Client
	keys   []string // the prefix, as KEYS[1] of every script

	mu          sync.Mutex
	closed      bool
	lastCompact time.Time
	compacting  bool
	background  sync.WaitGroup
	done        chan struct{}
}

var _ datastore.Datastore = (*Store)(nil)

// Open connects to url (redis://host:port/db) and logs the server's
// durability settings.
func Open(ctx context.Context, url string, opts ...Option) (*Store, error) {
	cfg := config{prefix: "tupl", retention: time.Hour, poll: time.Second, log: slog.Default()}
	for _, o := range opts {
		o(&cfg)
	}
	ropts, err := goredis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("redis: %w", err)
	}
	client := goredis.NewClient(ropts)
	s := &Store{cfg: cfg, client: client, keys: []string{"{" + cfg.prefix + "}:"}, done: make(chan struct{})}
	if err := initScript.Run(ctx, client, s.keys, rand.Text()).Err(); err != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis: %w", err)
	}
	s.logDurability(ctx)
	return s, nil
}

func (s *Store) logDurability(ctx context.Context) {
	settings, err := s.client.ConfigGet(ctx, "append*").Result()
	if err != nil {
		s.cfg.log.Warn("redis: can't read the server's durability settings", "error", err)
		return
	}
	attrs := []any{"appendonly", settings["appendonly"], "appendfsync", settings["appendfsync"]}
	switch {
	case settings["appendonly"] != "yes":
		s.cfg.log.Warn("redis durability: AOF is off, so a crash loses writes since the last snapshot", attrs...)
	case settings["appendfsync"] != "always":
		s.cfg.log.Warn("redis durability: a crash may lose up to a second of acknowledged writes", attrs...)
	default:
		s.cfg.log.Info("redis durability: every acknowledged write is on disk", attrs...)
	}
}

func (s *Store) open(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return datastore.ErrClosed
	}
	return nil
}

func (s *Store) key(name string) string { return s.keys[0] + name }

func (s *Store) testNow() string {
	if s.cfg.now == nil {
		return ""
	}
	return strconv.FormatInt(s.cfg.now().UnixMilli(), 10)
}

// Head returns the latest revision.
func (s *Store) Head(ctx context.Context) (datastore.Revision, error) {
	if err := s.open(ctx); err != nil {
		return 0, err
	}
	n, err := s.client.Get(ctx, s.key("head")).Uint64()
	return datastore.Revision(n), err
}

// ID returns the id made when the store was first opened.
func (s *Store) ID(ctx context.Context) (string, error) {
	if err := s.open(ctx); err != nil {
		return "", err
	}
	return s.client.Get(ctx, s.key("id")).Result()
}

// filterJSON is a filter as the scripts read it: missing fields match anything.
type filterJSON struct {
	All bool         `json:"all,omitempty"`
	RT  string       `json:"rt,omitempty"`
	RI  string       `json:"ri,omitempty"`
	RL  string       `json:"rl,omitempty"`
	S   *subjectJSON `json:"s,omitempty"`
}

type subjectJSON struct {
	T  string  `json:"t"`
	I  string  `json:"i,omitempty"`
	R  *string `json:"r,omitempty"`
	NW bool    `json:"nw,omitempty"`
}

func toJSON(f datastore.Filter) filterJSON {
	out := filterJSON{All: f.All, RT: f.ResourceType, RI: f.ResourceID, RL: f.Relation}
	if sub := f.Subject; sub != nil {
		out.S = &subjectJSON{T: sub.Type, I: sub.ID, R: sub.Relation, NW: sub.NonWildcard}
	}
	return out
}

type conditionJSON struct {
	F filterJSON `json:"f"`
	M int        `json:"m"`
}

func conditions(list []datastore.Precondition) []conditionJSON {
	out := make([]conditionJSON, len(list))
	for i, c := range list {
		out[i] = conditionJSON{F: toJSON(c.Filter)}
		if c.Must == datastore.Match {
			out[i].M = 1
		}
	}
	return out
}

// reply interprets a script's status reply. ok returns the remaining fields.
func reply(res any, pre, post []datastore.Precondition) ([]any, error) {
	vals, ok := res.([]any)
	if !ok || len(vals) == 0 {
		return nil, fmt.Errorf("redis: unexpected script reply %v", res)
	}
	str := func(i int) string {
		if i < len(vals) {
			s, _ := vals[i].(string)
			return s
		}
		return ""
	}
	switch str(0) {
	case "ok":
		return vals[1:], nil
	case "schema":
		return nil, fmt.Errorf("%w: the current schema is from revision %s", datastore.ErrSchemaChanged, str(1))
	case "head":
		return nil, fmt.Errorf("%w: the head is revision %s", datastore.ErrHeadMoved, str(1))
	case "exists":
		return nil, fmt.Errorf("%w: %s", datastore.ErrAlreadyExists, str(1))
	case "condition":
		i, _ := strconv.Atoi(str(1))
		list := pre
		if str(2) == "1" {
			list = post
		}
		return nil, &datastore.ConditionError{Post: str(2) == "1", Index: i, Condition: list[i]}
	case "toomany":
		if str(2) == "1" {
			return nil, fmt.Errorf("%w: a Redis delete removes at most %s relationships at once; set AllowPartial and repeat", datastore.ErrTooMany, str(1))
		}
		return nil, fmt.Errorf("%w: more than %s match", datastore.ErrTooMany, str(1))
	}
	return nil, fmt.Errorf("redis: unexpected script reply %v", res)
}

func revisionOf(v any) datastore.Revision {
	s, _ := v.(string)
	n, _ := strconv.ParseUint(s, 10, 64)
	return datastore.Revision(n)
}

// Write applies req atomically.
func (s *Store) Write(ctx context.Context, req datastore.WriteRequest) (datastore.Revision, error) {
	if err := datastore.ValidateWrite(req); err != nil {
		return 0, err
	}
	if err := s.open(ctx); err != nil {
		return 0, err
	}
	// Expirations and now go as strings of microseconds: cjson would print
	// a number this long with fewer digits. A caveat goes as versions keep
	// it.
	type update struct {
		Op int    `json:"op"`
		K  string `json:"k"`
		X  string `json:"x"`
		C  string `json:"c"`
	}
	body := struct {
		IfSchema uint64          `json:"ifs"`
		Pre      []conditionJSON `json:"pre"`
		Post     []conditionJSON `json:"post"`
		Now      string          `json:"now"`
		Updates  []update        `json:"ups"`
	}{IfSchema: uint64(req.IfSchema), Pre: conditions(req.Preconditions), Post: conditions(req.Postconditions), Now: micros(req.At()), Updates: []update{}}
	for _, u := range req.Updates {
		body.Updates = append(body.Updates, update{Op: int(u.Op), K: u.Rel.String(), X: strconv.FormatInt(int64(u.Rel.Expiration), 10), C: caveatCode(u.Rel.Caveat)})
	}
	res, err := writeScript.Run(ctx, s.client, s.keys, jsonString(body), s.testNow()).Result()
	if err != nil {
		return 0, err
	}
	vals, err := reply(res, req.Preconditions, req.Postconditions)
	if err != nil {
		return 0, err
	}
	s.committed()
	return revisionOf(vals[0]), nil
}

// Delete removes the relationships that match req.Filter; see MaxDelete.
func (s *Store) Delete(ctx context.Context, req datastore.DeleteRequest) (datastore.DeleteResult, error) {
	if req.Filter.All {
		return datastore.DeleteResult{}, datastore.Invalid("delete doesn't accept All")
	}
	if err := req.Filter.Validate(); err != nil {
		return datastore.DeleteResult{}, err
	}
	if req.Limit < 0 {
		return datastore.DeleteResult{}, datastore.Invalid("negative limit")
	}
	if err := datastore.ValidateConditions(req.Preconditions, req.Postconditions); err != nil {
		return datastore.DeleteResult{}, err
	}
	if err := s.open(ctx); err != nil {
		return datastore.DeleteResult{}, err
	}
	body := struct {
		F       filterJSON      `json:"f"`
		Limit   int             `json:"limit"`
		Partial bool            `json:"partial"`
		Dry     bool            `json:"dry"`
		Pre     []conditionJSON `json:"pre"`
		Post    []conditionJSON `json:"post"`
		Now     string          `json:"now"`
	}{toJSON(req.Filter), req.Limit, req.AllowPartial, req.DryRun, conditions(req.Preconditions), conditions(req.Postconditions), micros(req.At())}
	res, err := deleteScript.Run(ctx, s.client, s.keys, jsonString(body), s.testNow(), MaxDelete).Result()
	if err != nil {
		return datastore.DeleteResult{}, err
	}
	vals, err := reply(res, req.Preconditions, req.Postconditions)
	if err != nil {
		return datastore.DeleteResult{}, err
	}
	count, _ := strconv.Atoi(vals[1].(string))
	out := datastore.DeleteResult{Revision: revisionOf(vals[0]), Count: count, More: vals[2] == "1"}
	if !req.DryRun && count > 0 {
		s.committed()
	}
	return out, nil
}

// WriteSchema stores a new schema version.
func (s *Store) WriteSchema(ctx context.Context, req datastore.SchemaWrite) (datastore.Revision, error) {
	if err := datastore.ValidateConditions(req.Preconditions); err != nil {
		return 0, err
	}
	if err := s.open(ctx); err != nil {
		return 0, err
	}
	body := struct {
		Text     string          `json:"text"`
		IfSchema uint64          `json:"ifs"`
		Pre      []conditionJSON `json:"pre"`
		Now      string          `json:"now"`
		IfHead   uint64          `json:"ifh"`
	}{req.Text, uint64(req.IfSchema), conditions(req.Preconditions), micros(time.Now()), uint64(req.IfHead)}
	res, err := schemaScript.Run(ctx, s.client, s.keys, jsonString(body), s.testNow()).Result()
	if err != nil {
		return 0, err
	}
	vals, err := reply(res, req.Preconditions, nil)
	if err != nil {
		return 0, err
	}
	s.committed()
	return revisionOf(vals[0]), nil
}

// At returns a reader pinned to rev.
func (s *Store) At(rev datastore.Revision) datastore.Reader { return &reader{s: s, rev: rev} }

type reader struct {
	s   *Store
	rev datastore.Revision
}

func (r *reader) Revision() datastore.Revision { return r.rev }

func readable(rev datastore.Revision, head, oldest uint64) error {
	if uint64(rev) > head || uint64(rev) < oldest {
		return fmt.Errorf("%w: revision %d (readable: %d to %d)", datastore.ErrRevisionUnavailable, rev, oldest, head)
	}
	return nil
}

func rangeOf(vals []any) (head, oldest uint64) {
	head, _ = strconv.ParseUint(vals[0].(string), 10, 64)
	oldest, _ = strconv.ParseUint(vals[1].(string), 10, 64)
	return head, oldest
}

const (
	queryBatch = 1000
	scanBudget = 2000 // keys one script call looks at, so no read blocks the server for long
)

func (r *reader) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) {
		fail := func(err error) { yield(tuple.Relationship{}, err) }
		if err := r.s.open(ctx); err != nil {
			fail(err)
			return
		}
		if err := f.Validate(); err != nil {
			fail(err)
			return
		}
		if p.Limit < 0 {
			fail(datastore.Invalid("negative limit"))
			return
		}
		fj := jsonString(toJSON(f))
		after, left := p.After, p.Limit
		for {
			n := queryBatch
			if p.Limit > 0 {
				n = min(n, left)
			}
			res, err := queryScript.Run(ctx, r.s.client, r.s.keys, fj, uint64(r.rev), after, n, scanBudget).Slice()
			if err != nil {
				fail(err)
				return
			}
			head, oldest := rangeOf(res)
			if err := readable(r.rev, head, oldest); err != nil {
				fail(err)
				return
			}
			ended := res[2].(string) == "1"
			for _, v := range res[4:] {
				rel, err := relOf(v.(string))
				if err != nil {
					fail(err)
					return
				}
				if !yield(rel, nil) {
					return
				}
				if p.Limit > 0 {
					if left--; left == 0 {
						return
					}
				}
			}
			if ended {
				return
			}
			after = res[3].(string)
		}
	}
}

// eachFilters is how many filters one call of the batched read script
// reads.
const eachFilters = 100

// eachBudget is how many keys one such call may look at, in all, so that it
// doesn't block the server for long. Tests lower it.
var eachBudget = 5000

// QueryEach reads every filter in fs with calls of a script that reads
// eachFilters of them at once, all the calls in one pipeline. The filters a
// call didn't finish, at a batch, at its budget, or not reached, are read
// on from where each stopped, together in the next pipeline, until none is
// left.
func (r *reader) QueryEach(ctx context.Context, fs []datastore.Filter) ([][]tuple.Relationship, error) {
	if err := r.s.open(ctx); err != nil {
		return nil, err
	}
	if err := datastore.ValidateEach(fs); err != nil {
		return nil, err
	}
	args := make([]string, len(fs))
	for i, f := range fs {
		args[i] = jsonString(toJSON(f))
	}
	out := make([][]tuple.Relationship, len(fs))
	after := make([]string, len(fs))
	left := make([]int, len(fs))
	for i := range fs {
		left[i] = i
	}
	// calls splits left into the calls of one pipeline.
	calls := func() [][]int {
		var cs [][]int
		for i := 0; i < len(left); i += eachFilters {
			cs = append(cs, left[i:min(i+eachFilters, len(left))])
		}
		return cs
	}
	send := func(cs [][]int) ([]*goredis.Cmd, error) {
		cmds := make([]*goredis.Cmd, len(cs))
		_, err := r.s.client.Pipelined(ctx, func(p goredis.Pipeliner) error {
			for j, c := range cs {
				fjs, afters := make([]string, len(c)), make([]string, len(c))
				for k, i := range c {
					fjs[k], afters[k] = args[i], after[i]
				}
				cmds[j] = queryEachScript.EvalSha(ctx, p, r.s.keys, "["+strings.Join(fjs, ",")+"]", jsonString(afters),
					uint64(r.rev), queryBatch, eachBudget)
			}
			return nil
		})
		return cmds, err
	}
	for len(left) > 0 {
		cs := calls()
		cmds, err := send(cs)
		if goredis.HasErrorPrefix(err, "NOSCRIPT") {
			// The server hasn't seen the script, or has dropped it since.
			if err := queryEachScript.Load(ctx, r.s.client).Err(); err != nil {
				return nil, err
			}
			cmds, err = send(cs)
		}
		if err != nil {
			return nil, err
		}
		var more []int
		for j, cmd := range cmds {
			res, err := cmd.Slice()
			if err != nil {
				return nil, err
			}
			head, oldest := rangeOf(res)
			if err := readable(r.rev, head, oldest); err != nil {
				return nil, err
			}
			at := 2
			for _, i := range cs[j] {
				ended, last := res[at].(string) == "1", res[at+1].(string)
				n, err := strconv.Atoi(res[at+2].(string))
				if err != nil {
					return nil, fmt.Errorf("redis: a batched read's count: %w", err)
				}
				for _, v := range res[at+3 : at+3+n] {
					rel, err := relOf(v.(string))
					if err != nil {
						return nil, err
					}
					out[i] = append(out[i], rel)
				}
				at += 3 + n
				if !ended {
					after[i] = last
					more = append(more, i)
				}
			}
		}
		left = more
	}
	return out, nil
}

func (r *reader) Schema(ctx context.Context) (datastore.StoredSchema, error) {
	if err := r.s.open(ctx); err != nil {
		return datastore.StoredSchema{}, err
	}
	res, err := schemaReadScript.Run(ctx, r.s.client, r.s.keys, uint64(r.rev)).Slice()
	if err != nil {
		return datastore.StoredSchema{}, err
	}
	head, oldest := rangeOf(res)
	if err := readable(r.rev, head, oldest); err != nil {
		return datastore.StoredSchema{}, err
	}
	rev := revisionOf(res[2])
	if rev == 0 {
		return datastore.StoredSchema{}, nil
	}
	return datastore.StoredSchema{Text: res[3].(string), Revision: rev}, nil
}

func (s *Store) now() time.Time {
	if s.cfg.now != nil {
		return s.cfg.now()
	}
	return time.Now()
}

// committed starts, at most once a second, a compaction in the background.
func (s *Store) committed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.compacting || s.closed || s.now().Sub(s.lastCompact) < time.Second {
		return
	}
	s.lastCompact, s.compacting = s.now(), true
	s.background.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := s.Compact(ctx); err != nil && !errors.Is(err, datastore.ErrClosed) {
			s.cfg.log.Error("redis compaction failed", "error", err)
		}
		s.mu.Lock()
		s.compacting = false
		s.mu.Unlock()
	})
}

// Compact drops history older than the retention window, in short script
// calls. The oldest readable revision moves before anything is deleted.
func (s *Store) Compact(ctx context.Context) error {
	for {
		if err := s.open(ctx); err != nil {
			return err
		}
		more, err := compactScript.Run(ctx, s.client, s.keys, s.cfg.retention.Milliseconds(), s.testNow(), 500).Int()
		if err != nil || more == 0 {
			return err
		}
	}
}

// Watch yields changes after `after`, then waits for more.
func (s *Store) Watch(ctx context.Context, after datastore.Revision) iter.Seq2[datastore.Change, error] {
	return func(yield func(datastore.Change, error) bool) {
		for {
			if err := s.open(ctx); err != nil {
				yield(datastore.Change{}, err)
				return
			}
			res, err := changesScript.Run(ctx, s.client, s.keys, uint64(after), 1000).Slice()
			if err != nil {
				yield(datastore.Change{}, err)
				return
			}
			head, oldest := rangeOf(res)
			if uint64(after) < oldest || uint64(after) > head {
				yield(datastore.Change{}, fmt.Errorf("%w: can't watch after revision %d (history: %d to %d)", datastore.ErrRevisionUnavailable, after, oldest, head))
				return
			}
			entries, _ := res[2].([]any)
			for _, e := range entries {
				c, err := changeOf(e)
				if err != nil {
					yield(datastore.Change{}, err)
					return
				}
				if !yield(c, nil) {
					return
				}
				after = c.Revision
			}
			if len(entries) > 0 {
				continue
			}
			// Block until the next entry or the poll interval, then check the
			// history again.
			err = s.client.XRead(ctx, &goredis.XReadArgs{
				Streams: []string{s.key("changes"), fmt.Sprintf("%d-1", after)},
				Count:   1, Block: s.cfg.poll,
			}).Err()
			if err != nil && !errors.Is(err, goredis.Nil) {
				if ctx.Err() != nil {
					yield(datastore.Change{}, ctx.Err())
				} else {
					yield(datastore.Change{}, err)
				}
				return
			}
		}
	}
}

// DeleteExpired removes up to limit live relationships expired by before,
// the earliest first, in one revision: one script, so nothing can write
// between choosing and deleting. The x index only suggests candidates; each
// one's own version decides.
func (s *Store) DeleteExpired(ctx context.Context, before time.Time, limit int) (datastore.SweepResult, error) {
	if err := datastore.ValidateSweep(limit); err != nil {
		return datastore.SweepResult{}, err
	}
	if err := s.open(ctx); err != nil {
		return datastore.SweepResult{}, err
	}
	res, err := sweepScript.Run(ctx, s.client, s.keys, micros(before), limit, s.testNow()).StringSlice()
	if err != nil {
		return datastore.SweepResult{}, err
	}
	if len(res) != 3 {
		return datastore.SweepResult{}, fmt.Errorf("redis: unexpected sweep reply %v", res)
	}
	count, err1 := strconv.Atoi(res[1])
	next, err2 := strconv.ParseInt(res[2], 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return datastore.SweepResult{}, fmt.Errorf("redis: unexpected sweep reply %v: %w", res, err)
	}
	if count > 0 {
		s.committed()
	}
	return datastore.SweepResult{Revision: revisionOf(res[0]), Count: count, Next: tuple.Expiration(next)}, nil
}

// micros writes t as the scripts take it: microseconds, as a string.
func micros(t time.Time) string { return strconv.FormatInt(t.UnixMicro(), 10) }

// caveatCode is a caveat as versions keep it: "name:context" in base64, so
// it holds none of the characters that separate versions; empty for none.
func caveatCode(c tuple.Caveat) string {
	if c.Name == "" {
		return ""
	}
	return base64.StdEncoding.EncodeToString([]byte(c.Name + ":" + c.Context))
}

// relOf parses a key as the scripts return it: with its expiration in
// microseconds after a tab when it has one, and its caveat after another
// when it has one ("0" then standing for no expiration).
func relOf(s string) (tuple.Relationship, error) {
	k, rest, ok := strings.Cut(s, "\t")
	r, err := tuple.Parse(k)
	if err != nil || !ok {
		return r, err
	}
	x, code, hasCaveat := strings.Cut(rest, "\t")
	n, err := strconv.ParseInt(x, 10, 64)
	if err != nil || n < 0 || (n == 0 && !hasCaveat) {
		return tuple.Relationship{}, fmt.Errorf("redis: bad expiration %q on %s", x, k)
	}
	r.Expiration = tuple.Expiration(n)
	if hasCaveat {
		b, err := base64.StdEncoding.DecodeString(code)
		name, ctx, found := strings.Cut(string(b), ":")
		if err != nil || !found || name == "" {
			return tuple.Relationship{}, fmt.Errorf("redis: bad caveat %q on %s", code, k)
		}
		r.Caveat = tuple.Caveat{Name: name, Context: ctx}
	}
	return r, nil
}

// changeOf decodes a stream entry: [id, [field, value, ...]].
func changeOf(e any) (datastore.Change, error) {
	pair, ok := e.([]any)
	if !ok || len(pair) != 2 {
		return datastore.Change{}, fmt.Errorf("redis: unexpected stream entry %v", e)
	}
	id, _ := pair[0].(string)
	rev, _, _ := strings.Cut(id, "-")
	c := datastore.Change{Revision: revisionOf(rev)}
	fields, _ := pair[1].([]any)
	for i := 0; i+1 < len(fields); i += 2 {
		name, _ := fields[i].(string)
		value, _ := fields[i+1].(string)
		switch name {
		case "s":
			text := value
			c.Schema = &text
		case "c", "d":
			if value == "" {
				continue
			}
			for k := range strings.SplitSeq(value, "\n") {
				r, err := relOf(k)
				if err != nil {
					return datastore.Change{}, err
				}
				if name == "c" {
					c.Created = append(c.Created, r)
				} else {
					c.Deleted = append(c.Deleted, r)
				}
			}
		}
	}
	slices.SortFunc(c.Deleted, func(a, b tuple.Relationship) int { return strings.Compare(a.String(), b.String()) })
	return c, nil
}

// Drop deletes every key of the store. For tests and decommissioning.
func (s *Store) Drop(ctx context.Context) error {
	if err := s.open(ctx); err != nil {
		return err
	}
	var keys []string
	for k := range s.client.Scan(ctx, 0, s.keys[0]+"*", 1000).Iterator().Vals(ctx) {
		keys = append(keys, k)
	}
	for len(keys) > 0 {
		n := min(len(keys), 1000)
		if err := s.client.Del(ctx, keys[:n]...).Err(); err != nil {
			return err
		}
		keys = keys[n:]
	}
	return nil
}

// Close stops background work and closes the connections.
func (s *Store) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.done)
	s.mu.Unlock()
	s.background.Wait()
	return s.client.Close()
}

func jsonString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}
