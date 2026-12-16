// Package memory is the in-memory datastore, used for tests, embedding and the
// playground. It keeps superseded revisions readable for a retention window.
package memory

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/tuple"
)

const live = datastore.Revision(math.MaxUint64)

// Option configures a Store.
type Option func(*Store)

// WithRetention sets how long a superseded revision stays readable.
func WithRetention(d time.Duration) Option { return func(s *Store) { s.retention = d } }

// WithClock sets the clock used for retention.
func WithClock(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// Store is an in-memory Datastore.
type Store struct {
	retention time.Duration
	now       func() time.Time
	id        string

	mu      sync.RWMutex
	head    datastore.Revision
	oldest  datastore.Revision
	entries map[string]*entry
	// fwd: resource type, id and relation, then subject type#relation.
	fwd map[fwdKey]map[string]map[string]struct{}
	// rev: subject type and id, then resource type.
	rev        map[revKey]map[string]map[string]struct{}
	byType     map[string]map[string]struct{}
	bySubjType map[string]map[string]struct{}
	schemas    []datastore.StoredSchema
	changes    []datastore.Change // one per revision after oldest
	commits    []time.Time        // commit time of each of those revisions
	dead       []deadInterval     // closed intervals, by closing revision
	notify     chan struct{}
	closed     bool
}

// entry is one relationship key: rel without an expiration, and its
// versions, each with the expiration it had.
type entry struct {
	rel      tuple.Relationship
	versions []interval
}

// interval is a span of revisions [from, to) in which a relationship exists,
// with the expiration it has then.
type interval struct {
	from, to datastore.Revision
	exp      tuple.Expiration
	cav      tuple.Caveat
}

type deadInterval struct {
	key string
	to  datastore.Revision
}

type fwdKey struct{ typ, id, rel string }
type revKey struct{ typ, id string }

// New returns an empty store.
func New(opts ...Option) *Store {
	s := &Store{
		retention:  time.Hour,
		now:        time.Now,
		entries:    map[string]*entry{},
		fwd:        map[fwdKey]map[string]map[string]struct{}{},
		rev:        map[revKey]map[string]map[string]struct{}{},
		byType:     map[string]map[string]struct{}{},
		bySubjType: map[string]map[string]struct{}{},
		notify:     make(chan struct{}),
		id:         rand.Text(),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

var _ datastore.Datastore = (*Store)(nil)

// at returns the version visible at r.
func (e *entry) at(r datastore.Revision) (interval, bool) {
	for _, v := range e.versions {
		if v.from <= r && r < v.to {
			return v, true
		}
	}
	return interval{}, false
}

func (e *entry) visible(r datastore.Revision) bool {
	_, ok := e.at(r)
	return ok
}

func (e *entry) live() bool {
	return len(e.versions) > 0 && e.versions[len(e.versions)-1].to == live
}

// current returns the live relationship, with its expiration. Only for a
// live entry.
func (e *entry) current() tuple.Relationship {
	r := e.rel
	v := e.versions[len(e.versions)-1]
	r.Expiration, r.Caveat = v.exp, v.cav
	return r
}

// unexpired reports whether the entry is live and hasn't expired at now.
func (e *entry) unexpired(now time.Time) bool {
	return e.live() && !e.versions[len(e.versions)-1].exp.Expired(now)
}

// Head returns the latest revision.
func (s *Store) Head(ctx context.Context) (datastore.Revision, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return 0, datastore.ErrClosed
	}
	return s.head, nil
}

// At returns a reader pinned to rev.
func (s *Store) At(rev datastore.Revision) datastore.Reader { return &reader{s: s, rev: rev} }

type reader struct {
	s   *Store
	rev datastore.Revision
}

func (r *reader) Revision() datastore.Revision { return r.rev }

// readable must be called with the lock held.
func (s *Store) readable(rev datastore.Revision) error {
	if s.closed {
		return datastore.ErrClosed
	}
	if rev > s.head || rev < s.oldest {
		return fmt.Errorf("%w: revision %d (readable: %d to %d)", datastore.ErrRevisionUnavailable, rev, s.oldest, s.head)
	}
	return nil
}

func (r *reader) Query(ctx context.Context, f datastore.Filter, p datastore.Page) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) {
		if err := ctx.Err(); err != nil {
			yield(tuple.Relationship{}, err)
			return
		}
		if err := f.Validate(); err != nil {
			yield(tuple.Relationship{}, err)
			return
		}
		if p.Limit < 0 {
			yield(tuple.Relationship{}, datastore.Invalid("negative limit"))
			return
		}
		r.s.mu.RLock()
		if err := r.s.readable(r.rev); err != nil {
			r.s.mu.RUnlock()
			yield(tuple.Relationship{}, err)
			return
		}
		keys := r.s.matching(f, func(e *entry) bool { return e.visible(r.rev) }, p.After)
		if p.Limit > 0 && len(keys) > p.Limit {
			keys = keys[:p.Limit]
		}
		rels := make([]tuple.Relationship, len(keys))
		for i, k := range keys {
			e := r.s.entries[k]
			v, _ := e.at(r.rev)
			rels[i] = e.rel
			rels[i].Expiration, rels[i].Caveat = v.exp, v.cav
		}
		r.s.mu.RUnlock()
		for _, rel := range rels {
			if !yield(rel, nil) {
				return
			}
		}
	}
}

func (r *reader) Schema(ctx context.Context) (datastore.StoredSchema, error) {
	if err := ctx.Err(); err != nil {
		return datastore.StoredSchema{}, err
	}
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	if err := r.s.readable(r.rev); err != nil {
		return datastore.StoredSchema{}, err
	}
	return r.s.schemaAt(r.rev), nil
}

func (s *Store) schemaAt(rev datastore.Revision) datastore.StoredSchema {
	for _, v := range slices.Backward(s.schemas) {
		if v.Revision <= rev {
			return v
		}
	}
	return datastore.StoredSchema{}
}

// matching returns the sorted keys after `after` whose entries match f and
// pass keep. The lock must be held.
func (s *Store) matching(f datastore.Filter, keep func(*entry) bool, after string) []string {
	var keys []string
	add := func(k string) {
		if k <= after && after != "" {
			return
		}
		if e := s.entries[k]; e != nil && f.Matches(e.rel) && keep(e) {
			keys = append(keys, k)
		}
	}
	addSet := func(set map[string]struct{}) {
		for k := range set {
			add(k)
		}
	}
	sub := f.Subject
	switch {
	case f.All:
		for k := range s.entries {
			add(k)
		}
	case f.ResourceType != "" && f.ResourceID != "" && f.Relation != "":
		kinds := s.fwd[fwdKey{f.ResourceType, f.ResourceID, f.Relation}]
		switch {
		case sub != nil && sub.ID != "" && sub.Relation != nil:
			add(tuple.Relationship{
				Resource: tuple.Object{Type: f.ResourceType, ID: f.ResourceID},
				Relation: f.Relation,
				Subject:  tuple.Subject{Type: sub.Type, ID: sub.ID, Relation: *sub.Relation},
			}.String())
		case sub != nil && sub.Relation != nil:
			addSet(kinds[sub.Type+"#"+*sub.Relation])
		default:
			for _, set := range kinds {
				addSet(set)
			}
		}
	case sub != nil && sub.ID != "":
		byRes := s.rev[revKey{sub.Type, sub.ID}]
		if f.ResourceType != "" {
			addSet(byRes[f.ResourceType])
		} else {
			for _, set := range byRes {
				addSet(set)
			}
		}
	case f.ResourceType != "":
		addSet(s.byType[f.ResourceType])
	case sub != nil:
		addSet(s.bySubjType[sub.Type])
	}
	slices.Sort(keys)
	return keys
}

// overlay is the state a pending write would produce.
type overlay struct {
	created []tuple.Relationship
	deleted map[string]bool
}

// anyMatch reports whether a live relationship, unexpired at now, matches f
// after applying ov.
func (s *Store) anyMatch(f datastore.Filter, ov *overlay, now time.Time) bool {
	keep := func(e *entry) bool { return e.unexpired(now) && (ov == nil || !ov.deleted[e.rel.String()]) }
	if len(s.matching(f, keep, "")) > 0 {
		return true
	}
	if ov != nil {
		if slices.ContainsFunc(ov.created, f.Matches) {
			return true
		}
	}
	return false
}

func (s *Store) checkConditions(list []datastore.Precondition, post bool, ov *overlay, now time.Time) error {
	for i, c := range list {
		matched := s.anyMatch(c.Filter, ov, now)
		if matched != (c.Must == datastore.Match) {
			return &datastore.ConditionError{Post: post, Index: i, Condition: c}
		}
	}
	return nil
}

func (s *Store) schemaRev() datastore.Revision { return s.schemaAt(s.head).Revision }

func (s *Store) lockForWrite(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return datastore.ErrClosed
	}
	return nil
}

// Write applies req atomically.
func (s *Store) Write(ctx context.Context, req datastore.WriteRequest) (datastore.Revision, error) {
	if err := datastore.ValidateWrite(req); err != nil {
		return 0, err
	}
	if err := s.lockForWrite(ctx); err != nil {
		return 0, err
	}
	defer s.mu.Unlock()
	if req.IfSchema != 0 && req.IfSchema != s.schemaRev() {
		return 0, fmt.Errorf("%w: write expects the schema of revision %d, current is %d", datastore.ErrSchemaChanged, req.IfSchema, s.schemaRev())
	}
	now := req.At()
	if err := s.checkConditions(req.Preconditions, false, nil, now); err != nil {
		return 0, err
	}
	ov := &overlay{deleted: map[string]bool{}}
	var deleted []tuple.Relationship
	// An expired relationship still stored is absent: Touch and Create
	// replace it, and Delete removes it.
	replace := func(e *entry, k string) {
		if e != nil && e.live() {
			ov.deleted[k] = true
			deleted = append(deleted, e.current())
		}
	}
	for _, u := range req.Updates {
		k := u.Rel.String()
		e := s.entries[k]
		exists := e != nil && e.unexpired(now)
		switch u.Op {
		case datastore.Touch:
			if !exists || e.current().Expiration != u.Rel.Expiration || e.current().Caveat != u.Rel.Caveat {
				replace(e, k)
				ov.created = append(ov.created, u.Rel)
			}
		case datastore.Create:
			if exists {
				return 0, fmt.Errorf("%w: %s", datastore.ErrAlreadyExists, k)
			}
			replace(e, k)
			ov.created = append(ov.created, u.Rel)
		case datastore.Delete:
			replace(e, k)
		}
	}
	if err := s.checkConditions(req.Postconditions, true, ov, now); err != nil {
		return 0, err
	}
	if len(ov.created) == 0 && len(deleted) == 0 {
		return s.head, nil
	}
	return s.commit(ov.created, deleted, nil), nil
}

// Delete removes the relationships that match req.Filter.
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
	if err := s.lockForWrite(ctx); err != nil {
		return datastore.DeleteResult{}, err
	}
	defer s.mu.Unlock()
	now := req.At()
	if err := s.checkConditions(req.Preconditions, false, nil, now); err != nil {
		return datastore.DeleteResult{}, err
	}
	keys := s.matching(req.Filter, func(e *entry) bool { return e.unexpired(now) }, "")
	more := false
	if req.Limit > 0 && len(keys) > req.Limit {
		if !req.AllowPartial {
			return datastore.DeleteResult{}, fmt.Errorf("%w: %d match, limit %d", datastore.ErrTooMany, len(keys), req.Limit)
		}
		keys, more = keys[:req.Limit], true
	}
	ov := &overlay{deleted: make(map[string]bool, len(keys))}
	rels := make([]tuple.Relationship, len(keys))
	for i, k := range keys {
		ov.deleted[k] = true
		rels[i] = s.entries[k].current()
	}
	if err := s.checkConditions(req.Postconditions, true, ov, now); err != nil {
		return datastore.DeleteResult{}, err
	}
	res := datastore.DeleteResult{Revision: s.head, Count: len(keys), More: more}
	if req.DryRun || len(keys) == 0 {
		return res, nil
	}
	res.Revision = s.commit(nil, rels, nil)
	return res, nil
}

// DeleteExpired removes up to limit live relationships expired by before,
// the earliest first, in one revision. It holds the store's lock
// throughout, so nothing can change between choosing and deleting.
func (s *Store) DeleteExpired(ctx context.Context, before time.Time, limit int) (datastore.SweepResult, error) {
	if err := datastore.ValidateSweep(limit); err != nil {
		return datastore.SweepResult{}, err
	}
	if err := s.lockForWrite(ctx); err != nil {
		return datastore.SweepResult{}, err
	}
	defer s.mu.Unlock()
	type cand struct {
		key string
		exp tuple.Expiration
	}
	var expired []cand
	var next tuple.Expiration
	for k, e := range s.entries {
		if !e.live() {
			continue
		}
		x := e.versions[len(e.versions)-1].exp
		switch {
		case x == 0:
		case x.Expired(before):
			expired = append(expired, cand{k, x})
		case next == 0 || x < next:
			next = x
		}
	}
	slices.SortFunc(expired, func(a, b cand) int {
		if a.exp != b.exp {
			return cmp.Compare(a.exp, b.exp)
		}
		return strings.Compare(a.key, b.key)
	})
	if len(expired) > limit {
		next = expired[limit].exp
		expired = expired[:limit]
	}
	res := datastore.SweepResult{Revision: s.head, Count: len(expired), Next: next}
	if len(expired) == 0 {
		return res, nil
	}
	deleted := make([]tuple.Relationship, len(expired))
	for i, c := range expired {
		deleted[i] = s.entries[c.key].current()
	}
	res.Revision = s.commit(nil, deleted, nil)
	return res, nil
}

// WriteSchema stores a new schema version.
func (s *Store) WriteSchema(ctx context.Context, req datastore.SchemaWrite) (datastore.Revision, error) {
	if err := datastore.ValidateConditions(req.Preconditions); err != nil {
		return 0, err
	}
	if err := s.lockForWrite(ctx); err != nil {
		return 0, err
	}
	defer s.mu.Unlock()
	if cur := s.schemaRev(); req.IfSchema != cur {
		return 0, fmt.Errorf("%w: schema write expects revision %d, current is %d", datastore.ErrSchemaChanged, req.IfSchema, cur)
	}
	if req.IfHead != 0 && req.IfHead != s.head {
		return 0, fmt.Errorf("%w: schema write expects head %d, current is %d", datastore.ErrHeadMoved, req.IfHead, s.head)
	}
	if err := s.checkConditions(req.Preconditions, false, nil, time.Now()); err != nil {
		return 0, err
	}
	text := req.Text
	return s.commit(nil, nil, &text), nil
}

// commit applies a change as the next revision. The write lock must be held.
func (s *Store) commit(created, deleted []tuple.Relationship, schema *string) datastore.Revision {
	rev := s.head + 1
	// Deletes first: a key replaced in this revision, to change its
	// expiration, closes its old version before the new one opens.
	for _, r := range deleted {
		k := r.String()
		e := s.entries[k]
		e.versions[len(e.versions)-1].to = rev
		s.dead = append(s.dead, deadInterval{key: k, to: rev})
	}
	for _, r := range created {
		k := r.String()
		e := s.entries[k]
		if e == nil {
			key := r
			key.Expiration, key.Caveat = 0, tuple.Caveat{}
			e = &entry{rel: key}
			s.entries[k] = e
			s.index(k, key)
		}
		e.versions = append(e.versions, interval{from: rev, to: live, exp: r.Expiration, cav: r.Caveat})
	}
	if schema != nil {
		s.schemas = append(s.schemas, datastore.StoredSchema{Text: *schema, Revision: rev})
	}
	byKey := func(a, b tuple.Relationship) int {
		ka, kb := a.String(), b.String()
		switch {
		case ka < kb:
			return -1
		case ka > kb:
			return 1
		}
		return 0
	}
	c := datastore.Change{Revision: rev, Created: slices.Clone(created), Deleted: slices.Clone(deleted), Schema: schema}
	slices.SortFunc(c.Created, byKey)
	slices.SortFunc(c.Deleted, byKey)
	s.changes = append(s.changes, c)
	s.commits = append(s.commits, s.now())
	s.head = rev
	close(s.notify)
	s.notify = make(chan struct{})
	s.compact()
	return rev
}

func addKey[K comparable](m map[K]map[string]struct{}, k K, key string) {
	set := m[k]
	if set == nil {
		set = map[string]struct{}{}
		m[k] = set
	}
	set[key] = struct{}{}
}

func dropKey[K comparable](m map[K]map[string]struct{}, k K, key string) {
	if set := m[k]; set != nil {
		delete(set, key)
		if len(set) == 0 {
			delete(m, k)
		}
	}
}

func (s *Store) index(k string, r tuple.Relationship) {
	fk := fwdKey{r.Resource.Type, r.Resource.ID, r.Relation}
	if s.fwd[fk] == nil {
		s.fwd[fk] = map[string]map[string]struct{}{}
	}
	addKey(s.fwd[fk], r.Subject.Type+"#"+r.Subject.Relation, k)
	rk := revKey{r.Subject.Type, r.Subject.ID}
	if s.rev[rk] == nil {
		s.rev[rk] = map[string]map[string]struct{}{}
	}
	addKey(s.rev[rk], r.Resource.Type, k)
	addKey(s.byType, r.Resource.Type, k)
	addKey(s.bySubjType, r.Subject.Type, k)
}

func (s *Store) unindex(k string, r tuple.Relationship) {
	fk := fwdKey{r.Resource.Type, r.Resource.ID, r.Relation}
	dropKey(s.fwd[fk], r.Subject.Type+"#"+r.Subject.Relation, k)
	if len(s.fwd[fk]) == 0 {
		delete(s.fwd, fk)
	}
	rk := revKey{r.Subject.Type, r.Subject.ID}
	dropKey(s.rev[rk], r.Resource.Type, k)
	if len(s.rev[rk]) == 0 {
		delete(s.rev, rk)
	}
	dropKey(s.byType, r.Resource.Type, k)
	dropKey(s.bySubjType, r.Subject.Type, k)
}

// Compact drops history older than the retention window. Writes call it; it
// is exported so tests and operators can run it on demand.
func (s *Store) Compact() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compact()
}

func (s *Store) compact() {
	horizon := s.now().Add(-s.retention)
	n := 0
	// A revision stays readable until the commit that superseded it is older
	// than the window.
	for n < len(s.commits) && s.commits[n].Before(horizon) {
		n++
	}
	if n == 0 {
		return
	}
	s.oldest = s.changes[n-1].Revision
	s.changes = slices.Delete(s.changes, 0, n)
	s.commits = slices.Delete(s.commits, 0, n)
	for len(s.schemas) > 1 && s.schemas[1].Revision <= s.oldest {
		s.schemas = s.schemas[1:]
	}
	d := 0
	for d < len(s.dead) && s.dead[d].to <= s.oldest {
		k := s.dead[d].key
		e := s.entries[k]
		e.versions = slices.DeleteFunc(e.versions, func(v interval) bool { return v.to <= s.oldest })
		if len(e.versions) == 0 {
			s.unindex(k, e.rel)
			delete(s.entries, k)
		}
		d++
	}
	s.dead = slices.Delete(s.dead, 0, d)
}

// Watch yields changes after `after`, then waits for more.
func (s *Store) Watch(ctx context.Context, after datastore.Revision) iter.Seq2[datastore.Change, error] {
	return func(yield func(datastore.Change, error) bool) {
		for {
			pending, notify, err := s.pending(after)
			if err != nil {
				yield(datastore.Change{}, err)
				return
			}
			for _, c := range pending {
				if !yield(c, nil) {
					return
				}
				after = c.Revision
			}
			if len(pending) > 0 {
				continue
			}
			select {
			case <-ctx.Done():
				yield(datastore.Change{}, ctx.Err())
				return
			case <-notify:
			}
		}
	}
}

// pending returns copies of the changes after `after` and a channel that
// closes on the next write.
func (s *Store) pending(after datastore.Revision) ([]datastore.Change, chan struct{}, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return nil, nil, datastore.ErrClosed
	}
	if after < s.oldest || after > s.head {
		return nil, nil, fmt.Errorf("%w: can't watch after revision %d (history: %d to %d)", datastore.ErrRevisionUnavailable, after, s.oldest, s.head)
	}
	out := make([]datastore.Change, 0, s.head-after)
	for _, c := range s.changes[after-s.oldest:] {
		c.Created, c.Deleted = slices.Clone(c.Created), slices.Clone(c.Deleted)
		out = append(out, c)
	}
	return out, s.notify, nil
}

// ID returns the store's random id.
func (s *Store) ID(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return "", datastore.ErrClosed
	}
	return s.id, nil
}

// Close stops the store. Reads, writes and watches fail with ErrClosed.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.notify)
	}
	return nil
}
