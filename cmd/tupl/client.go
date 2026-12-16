package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	zclient "github.com/chandanpasunoori/tupl/client"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/gen/tupl/v1/tuplv1connect"
	"github.com/chandanpasunoori/tupl/internal/caveatpb"
	"github.com/chandanpasunoori/tupl/migrate"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

const clientUsage = `Commands that talk to a server take --server (default $TUPL_SERVER or
http://localhost:8080) and --key (default $TUPL_KEY; prefer the variable, so the key
stays out of shell history), and reads take --consistency: min (the default), full, or
a revision token printed by an earlier command.

  tupl check <resource> <permission> <subject> [--explain] [--context <json>]
      exit 0 allowed, 1 denied or conditional (a caveat the context doesn't decide)
  tupl expand <resource> <relation>
  tupl lookup resources <type> <permission> <subject> [--context <json>]
  tupl lookup subjects <resource> <permission> <subject-type> [--context <json>]
      --context gives caveats' parameters as a JSON object, such as '{"user_ip": "10.0.0.1"}'.
  tupl schema read | write <file> [--force] [--dry-run] | diff <file>
  tupl rel write [--create] <relationship>... | -        (- reads lines from stdin)
  tupl rel delete <relationship>... | -
  tupl rel delete --where <type[:id][#relation]> [--subject <type[:id][#relation]>] [--limit N] [--allow-partial] [--dry-run]
  tupl rel read <type[:id][#relation]> [--subject <type[:id][#relation]>]
  tupl rel import <file> | - [--dry-run] [--legacy <listing>] [--allow-widening] [--json] [-j N] [--quiet]
      --dry-run plans the import on a snapshot and writes nothing: the
      relationships that are new, and the access the import gives and takes
      away. --legacy judges the whole store after the import against a listing
      of all the access the old system allows (one resource#permission@subject
      a line), and refuses, writing nothing, when anything widens beyond it,
      unless --allow-widening, which imports and reports the widening. Exit 1
      on widening.
  tupl rel export
`

// client is a connection to a server, with the flags every client command
// shares.
type client struct {
	fs          *flag.FlagSet
	server, key string
	consistency string

	perms  tuplv1connect.PermissionsServiceClient
	rels   tuplv1connect.RelationshipsServiceClient
	schema tuplv1connect.SchemaServiceClient
	stdout io.Writer
	stderr io.Writer
}

func newClient(name string, stdout, stderr io.Writer) *client {
	c := &client{fs: flags(name, stderr), stdout: stdout, stderr: stderr}
	c.fs.Usage = func() { fmt.Fprint(stderr, clientUsage) }
	def := os.Getenv("TUPL_SERVER")
	if def == "" {
		def = "http://localhost:8080"
	}
	c.fs.StringVar(&c.server, "server", def, "server URL")
	c.fs.StringVar(&c.key, "key", os.Getenv("TUPL_KEY"), "API key")
	c.fs.StringVar(&c.consistency, "consistency", "min", "min, full or a revision token")
	return c
}

// parse parses flags and connects. It returns the positional arguments.
func (c *client) parse(args []string) ([]string, bool) {
	pos, err := parseAnywhere(c.fs, args)
	if err != nil {
		return nil, false
	}
	auth := connect.WithInterceptors(bearerKey(c.key))
	h := http.DefaultClient
	c.perms = tuplv1connect.NewPermissionsServiceClient(h, c.server, auth)
	c.rels = tuplv1connect.NewRelationshipsServiceClient(h, c.server, auth)
	c.schema = tuplv1connect.NewSchemaServiceClient(h, c.server, auth)
	return pos, true
}

func (c *client) cons() *tuplv1.Consistency {
	switch c.consistency {
	case "", "min":
		return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_MinimizeLatency{MinimizeLatency: true}}
	case "full":
		return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_FullyConsistent{FullyConsistent: true}}
	}
	return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_AtLeastAsFresh{AtLeastAsFresh: c.consistency}}
}

// fail reports an error and returns the exit status for it.
func (c *client) fail(err error) int {
	fmt.Fprintln(c.stderr, "tupl:", err)
	return 2
}

type bearerKey string

func (b bearerKey) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if b != "" {
			req.Header().Set("Authorization", "Bearer "+string(b))
		}
		return next(ctx, req)
	}
}

func (b bearerKey) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		if b != "" {
			conn.RequestHeader().Set("Authorization", "Bearer "+string(b))
		}
		return conn
	}
}

func (b bearerKey) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func objPB(s string) (*tuplv1.ObjectRef, error) {
	o, err := tuple.ParseObject(s)
	if err != nil {
		return nil, err
	}
	return &tuplv1.ObjectRef{Type: o.Type, Id: o.ID}, nil
}

func subjPB(s string) (*tuplv1.SubjectRef, error) {
	x, err := tuple.ParseSubject(s)
	if err != nil {
		return nil, err
	}
	return &tuplv1.SubjectRef{Type: x.Type, Id: x.ID, Relation: x.Relation}, nil
}

func relPB(s string) (*tuplv1.Relationship, error) {
	r, err := tuple.Parse(s)
	if err != nil {
		return nil, err
	}
	out := &tuplv1.Relationship{
		Resource: &tuplv1.ObjectRef{Type: r.Resource.Type, Id: r.Resource.ID}, Relation: r.Relation,
		Subject: &tuplv1.SubjectRef{Type: r.Subject.Type, Id: r.Subject.ID, Relation: r.Subject.Relation},
	}
	if r.Expiration != 0 {
		out.ExpiresAt = timestamppb.New(r.Expiration.Time())
	}
	out.Caveat = caveatpb.Out(r.Caveat)
	return out, nil
}

// relString writes r as Parse reads it, with its caveat and expiration.
func relString(r *tuplv1.Relationship) string {
	out := tuple.Relationship{
		Resource: tuple.Object{Type: r.GetResource().GetType(), ID: r.GetResource().GetId()}, Relation: r.GetRelation(),
		Subject: tuple.Subject{Type: r.GetSubject().GetType(), ID: r.GetSubject().GetId(), Relation: r.GetSubject().GetRelation()},
	}
	if ts := r.GetExpiresAt(); ts != nil {
		out.Expiration = tuple.ExpiresAt(ts.AsTime())
	}
	out.Caveat = caveatpb.In(r.GetCaveat())
	return out.Full()
}

// filterPB parses type[:id][#relation] and an optional subject of the same form.
func filterPB(where, subject string) (*tuplv1.RelationshipFilter, error) {
	f := &tuplv1.RelationshipFilter{}
	head, rel, _ := strings.Cut(where, "#")
	f.ResourceType, f.ResourceId, _ = strings.Cut(head, ":")
	f.Relation = rel
	if subject != "" {
		shead, srel, hasRel := strings.Cut(subject, "#")
		st, sid, _ := strings.Cut(shead, ":")
		f.Subject = &tuplv1.SubjectFilter{Type: st, Id: sid}
		if hasRel {
			if srel == tuple.Ellipsis {
				srel = ""
			}
			f.Subject.Relation = &srel
		}
	}
	if f.ResourceType == "" && f.Subject == nil {
		return nil, errors.New("give a resource type, or --subject")
	}
	return f, nil
}

// lines returns the arguments, or the lines of stdin when the only argument
// is "-", without blank lines and // comments.
func lines(args []string, stdin io.Reader) ([]string, error) {
	if len(args) != 1 || args[0] != "-" {
		return args, nil
	}
	return readLines(stdin)
}

func readLines(r io.Reader) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l != "" && !strings.HasPrefix(l, "//") {
			out = append(out, l)
		}
	}
	return out, sc.Err()
}

func cmdCheck(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newClient("check", stdout, stderr)
	explain := c.fs.Bool("explain", false, "print why")
	contextText := c.fs.String("context", "", "caveats' parameters, as a JSON object")
	pos, ok := c.parse(args)
	if !ok || len(pos) != 3 {
		fmt.Fprint(stderr, clientUsage)
		return 2
	}
	cctx, err := contextArg(*contextText)
	if err != nil {
		return c.fail(err)
	}
	res, err := objPB(pos[0])
	if err != nil {
		return c.fail(err)
	}
	sub, err := subjPB(pos[2])
	if err != nil {
		return c.fail(err)
	}
	resp, err := c.perms.Check(ctx, connect.NewRequest(&tuplv1.CheckRequest{
		Consistency: c.cons(), Resource: res, Permission: pos[1], Subject: sub, Explain: *explain, Context: cctx,
	}))
	if err != nil {
		return c.fail(err)
	}
	m := resp.Msg
	verdict := "denied"
	switch m.GetResult() {
	case tuplv1.Result_RESULT_HAS_PERMISSION:
		verdict = "allowed"
	case tuplv1.Result_RESULT_CONDITIONAL:
		verdict = "conditional"
		if missing := m.GetMissingContext(); len(missing) > 0 {
			verdict += ", missing " + strings.Join(missing, ", ")
		}
	}
	fmt.Fprintf(stdout, "%s (at %s)\n", verdict, m.GetCheckedAt())
	if e := m.GetExplanation(); e != nil {
		writeExplanation(stdout, e, "")
	}
	if verdict != "allowed" {
		return 1
	}
	return 0
}

func writeExplanation(w io.Writer, e *tuplv1.Explanation, indent string) {
	mark := "✗"
	switch {
	case e.GetAllowed():
		mark = "✓"
	case e.GetConditional():
		mark = "?"
	}
	label := e.GetExpr()
	switch e.GetKind() {
	case "permission":
		label = e.GetObject().GetType() + ":" + e.GetObject().GetId() + "#" + e.GetRelation() + " = " + e.GetExpr()
	case "relation", "cycle", "fixpoint", "self":
		label = e.GetObject().GetType() + ":" + e.GetObject().GetId() + "#" + e.GetRelation()
	case "relationship", "wildcard":
		label = e.GetRelationship()
	}
	if e.GetNote() != "" {
		label += " (" + e.GetNote() + ")"
	}
	fmt.Fprintf(w, "%s%s %s\n", indent, mark, label)
	for _, c := range e.GetChildren() {
		writeExplanation(w, c, indent+"  ")
	}
	if e.GetMore() > 0 {
		fmt.Fprintf(w, "%s  … %d more\n", indent, e.GetMore())
	}
}

func cmdExpand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	c := newClient("expand", stdout, stderr)
	pos, ok := c.parse(args)
	if !ok || len(pos) != 2 {
		fmt.Fprint(stderr, clientUsage)
		return 2
	}
	res, err := objPB(pos[0])
	if err != nil {
		return c.fail(err)
	}
	resp, err := c.perms.Expand(ctx, connect.NewRequest(&tuplv1.ExpandRequest{Consistency: c.cons(), Resource: res, Relation: pos[1]}))
	if err != nil {
		return c.fail(err)
	}
	writeTree(stdout, resp.Msg.GetTree(), "")
	return 0
}

func writeTree(w io.Writer, t *tuplv1.PermissionTree, indent string) {
	node := t.GetObject().GetType() + ":" + t.GetObject().GetId() + "#" + t.GetRelation()
	switch t.GetKind() {
	case "relation":
		subs := make([]string, len(t.GetSubjects()))
		for i, s := range t.GetSubjects() {
			subs[i] = tuple.Subject{Type: s.GetType(), ID: s.GetId(), Relation: s.GetRelation()}.String()
		}
		fmt.Fprintf(w, "%s%s: [%s]\n", indent, node, strings.Join(subs, ", "))
	case "permission":
		fmt.Fprintf(w, "%s%s = %s\n", indent, node, t.GetExpr())
	case "cycle":
		fmt.Fprintf(w, "%s%s (cycle)\n", indent, node)
	default:
		fmt.Fprintf(w, "%s%s: %s\n", indent, t.GetKind(), t.GetExpr())
	}
	for _, c := range t.GetChildren() {
		writeTree(w, c, indent+"  ")
	}
}

func cmdLookup(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "resources" && args[0] != "subjects" {
		fmt.Fprint(stderr, clientUsage)
		return 2
	}
	c := newClient("lookup "+args[0], stdout, stderr)
	contextText := c.fs.String("context", "", "caveats' parameters, as a JSON object")
	pos, ok := c.parse(args[1:])
	if !ok || len(pos) != 3 {
		fmt.Fprint(stderr, clientUsage)
		return 2
	}
	cctx, err := contextArg(*contextText)
	if err != nil {
		return c.fail(err)
	}
	cons, cursor := c.cons(), ""
	for {
		var ids []string
		var next string
		if args[0] == "resources" {
			sub, err := subjPB(pos[2])
			if err != nil {
				return c.fail(err)
			}
			resp, err := c.perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{
				Consistency: cons, ResourceType: pos[0], Permission: pos[1], Subject: sub, Cursor: cursor, Context: cctx,
			}))
			if err != nil {
				return c.fail(err)
			}
			ids, next = resp.Msg.GetResourceIds(), resp.Msg.GetNextCursor()
		} else {
			res, err := objPB(pos[0])
			if err != nil {
				return c.fail(err)
			}
			resp, err := c.perms.LookupSubjects(ctx, connect.NewRequest(&tuplv1.LookupSubjectsRequest{
				Consistency: cons, Resource: res, Permission: pos[1], SubjectType: pos[2], Cursor: cursor, Context: cctx,
			}))
			if err != nil {
				return c.fail(err)
			}
			ids, next = resp.Msg.GetSubjectIds(), resp.Msg.GetNextCursor()
			if cursor == "" && resp.Msg.GetEveryoneElse() {
				fmt.Fprintf(stderr, "every %s the store doesn't mention also has %s\n", pos[2], pos[1])
			}
		}
		for _, id := range ids {
			fmt.Fprintln(stdout, id)
		}
		if next == "" {
			return 0
		}
		cursor = next
	}
}

func cmdSchemaRemote(ctx context.Context, verb string, args []string, stdout, stderr io.Writer) int {
	c := newClient("schema "+verb, stdout, stderr)
	force := c.fs.Bool("force", false, "write even if relationships would be orphaned")
	dryRun := c.fs.Bool("dry-run", false, "report what the write would do")
	pos, ok := c.parse(args)
	if !ok || (verb == "read") != (len(pos) == 0) || len(pos) > 1 {
		fmt.Fprint(stderr, clientUsage)
		return 2
	}
	if verb == "read" {
		resp, err := c.schema.ReadSchema(ctx, connect.NewRequest(&tuplv1.ReadSchemaRequest{Consistency: c.cons()}))
		if err != nil {
			return c.fail(err)
		}
		fmt.Fprint(stdout, resp.Msg.GetSchema())
		if !strings.HasSuffix(resp.Msg.GetSchema(), "\n") {
			fmt.Fprintln(stdout)
		}
		return 0
	}
	text, err := os.ReadFile(pos[0])
	if err != nil {
		return c.fail(err)
	}
	if verb == "diff" {
		resp, err := c.schema.DiffSchema(ctx, connect.NewRequest(&tuplv1.DiffSchemaRequest{Schema: string(text)}))
		if err != nil {
			return c.fail(err)
		}
		for _, ch := range resp.Msg.GetChanges() {
			fmt.Fprintln(stdout, ch)
		}
		writeOrphans(stdout, resp.Msg.GetOrphans())
		return 0
	}
	resp, err := c.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: string(text), Force: *force, DryRun: *dryRun}))
	if err != nil {
		return c.fail(err)
	}
	for _, w := range resp.Msg.GetWarnings() {
		fmt.Fprintln(stderr, "warning:", w)
	}
	writeOrphans(stdout, resp.Msg.GetOrphans())
	if *dryRun {
		fmt.Fprintln(stdout, "dry run: nothing written")
	} else {
		fmt.Fprintf(stdout, "written at %s\n", resp.Msg.GetWrittenAt())
	}
	return 0
}

func writeOrphans(w io.Writer, os []*tuplv1.Orphans) {
	for _, o := range os {
		fmt.Fprintf(w, "orphaned: %s (%d)\n", o.GetReason(), o.GetCount())
		for _, r := range o.GetSample() {
			fmt.Fprintf(w, "  %s\n", relString(r))
		}
	}
}

// importBatch is how many relationships one import request carries, and
// afterBatch, if set, is called after each: tests use them to stop an
// import partway.
var (
	importBatch = 1000
	afterBatch  func(batches int) error
)

func cmdRel(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, clientUsage)
		return 2
	}
	verb := args[0]
	c := newClient("rel "+verb, stdout, stderr)
	create := c.fs.Bool("create", false, "fail if a relationship exists")
	where := c.fs.String("where", "", "delete by filter: type[:id][#relation]")
	subject := c.fs.String("subject", "", "filter on the subject: type[:id][#relation]")
	limit := c.fs.Int("limit", 0, "delete at most this many")
	partial := c.fs.Bool("allow-partial", false, "with --limit, delete the first ones when more match")
	dryRun := c.fs.Bool("dry-run", false, "delete: count what would be deleted; import: plan it and write nothing")
	legacyFile := c.fs.String("legacy", "", "import: a listing of all the access the old system allows")
	allowWidening := c.fs.Bool("allow-widening", false, "import: write even when access widens beyond --legacy")
	asJSON := c.fs.Bool("json", false, "import: the plan as JSON")
	workers := c.fs.Int("j", 0, "import: subjects compared at once")
	quiet := c.fs.Bool("quiet", false, "import: no progress lines")
	pos, ok := c.parse(args[1:])
	if !ok {
		return 2
	}
	switch verb {
	case "write", "delete":
		if verb == "delete" && *where != "" {
			f, err := filterPB(*where, *subject)
			if err != nil {
				return c.fail(err)
			}
			resp, err := c.rels.DeleteRelationships(ctx, connect.NewRequest(&tuplv1.DeleteRelationshipsRequest{
				Filter: f, Limit: int32(*limit), AllowPartial: *partial, DryRun: *dryRun,
			}))
			if err != nil {
				return c.fail(err)
			}
			fmt.Fprintf(stdout, "deleted %d (at %s)\n", resp.Msg.GetCount(), resp.Msg.GetDeletedAt())
			if resp.Msg.GetMore() {
				fmt.Fprintln(stdout, "more match; run it again")
			}
			return 0
		}
		rels, err := lines(pos, stdin)
		if err != nil {
			return c.fail(err)
		}
		if len(rels) == 0 {
			fmt.Fprint(stderr, clientUsage)
			return 2
		}
		op := tuplv1.Update_OP_TOUCH
		switch {
		case verb == "delete":
			op = tuplv1.Update_OP_DELETE
		case *create:
			op = tuplv1.Update_OP_CREATE
		}
		req := &tuplv1.WriteRelationshipsRequest{}
		for _, s := range rels {
			r, err := relPB(s)
			if err != nil {
				return c.fail(err)
			}
			req.Updates = append(req.Updates, &tuplv1.Update{Op: op, Relationship: r})
		}
		resp, err := c.rels.WriteRelationships(ctx, connect.NewRequest(req))
		if err != nil {
			return c.fail(err)
		}
		fmt.Fprintf(stdout, "written at %s\n", resp.Msg.GetWrittenAt())
		return 0
	case "read":
		if len(pos) != 1 && *subject == "" {
			fmt.Fprint(stderr, clientUsage)
			return 2
		}
		w := ""
		if len(pos) == 1 {
			w = pos[0]
		}
		f, err := filterPB(w, *subject)
		if err != nil {
			return c.fail(err)
		}
		cons, cursor := c.cons(), ""
		for {
			resp, err := c.rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{Consistency: cons, Filter: f, Cursor: cursor}))
			if err != nil {
				return c.fail(err)
			}
			for _, r := range resp.Msg.GetRelationships() {
				fmt.Fprintln(stdout, relString(r))
			}
			if cursor = resp.Msg.GetNextCursor(); cursor == "" {
				return 0
			}
		}
	case "import":
		if len(pos) != 1 {
			fmt.Fprint(stderr, clientUsage)
			return 2
		}
		in := stdin
		if pos[0] != "-" {
			f, err := os.Open(pos[0])
			if err != nil {
				return c.fail(err)
			}
			defer func() { _ = f.Close() }()
			in = f
		}
		rels, err := readLines(in)
		if err != nil {
			return c.fail(err)
		}
		if *allowWidening && *legacyFile == "" {
			fmt.Fprintln(stderr, "tupl: --allow-widening needs --legacy")
			return 2
		}
		var plan *migrate.ImportPlan
		if *dryRun || *legacyFile != "" {
			name := pos[0]
			if name == "-" {
				name = "stdin"
			}
			if plan, err = c.planImport(ctx, name, rels, *legacyFile, *workers, *quiet); err != nil {
				return c.fail(err)
			}
			write := plan.WriteText
			if *asJSON {
				write = plan.WriteJSON
			}
			if err := write(stdout); err != nil {
				return c.fail(err)
			}
			switch {
			case *dryRun && plan.Widening() > 0:
				return 1
			case *dryRun:
				return 0
			case plan.Widening() > 0 && !*allowWidening:
				fmt.Fprintf(stderr, "tupl: refused: after this import, %d accesses would widen beyond %s; nothing was written. Fix the translation, or pass --allow-widening to import anyway.\n",
					plan.Widening(), *legacyFile)
				return 1
			}
		}
		ordered, err := c.importOrder(ctx, rels)
		if err != nil {
			return c.fail(err)
		}
		total := 0
		for start, n := 0, 1; start < len(ordered); start, n = start+importBatch, n+1 {
			req := &tuplv1.ImportRelationshipsRequest{}
			for _, s := range ordered[start:min(start+importBatch, len(ordered))] {
				r, err := relPB(s)
				if err != nil {
					return c.fail(err)
				}
				req.Relationships = append(req.Relationships, r)
			}
			resp, err := c.rels.ImportRelationships(ctx, connect.NewRequest(req))
			if err == nil && afterBatch != nil {
				err = afterBatch(n)
			}
			if err != nil {
				return c.fail(fmt.Errorf("after %d imported: %w", total, err))
			}
			total += int(resp.Msg.GetCount())
		}
		fmt.Fprintf(stdout, "imported %d\n", total)
		if plan != nil && plan.Widening() > 0 {
			fmt.Fprintf(stdout, "imported with %d accesses widening beyond %s, as --allow-widening allows\n", plan.Widening(), *legacyFile)
		}
		return 0
	case "export":
		stream, err := c.rels.ExportRelationships(ctx, connect.NewRequest(&tuplv1.ExportRelationshipsRequest{Consistency: c.cons()}))
		if err != nil {
			return c.fail(err)
		}
		for stream.Receive() {
			for _, r := range stream.Msg().GetRelationships() {
				fmt.Fprintln(stdout, relString(r))
			}
		}
		if err := stream.Err(); err != nil {
			return c.fail(err)
		}
		return 0
	}
	fmt.Fprint(stderr, clientUsage)
	return 2
}

// planImport plans an import of rels on a snapshot of the server, judged
// against the listing in legacy if it is set.
func (c *client) planImport(ctx context.Context, name string, lines []string, legacy string, workers int, quiet bool) (*migrate.ImportPlan, error) {
	rels := make([]tuple.Relationship, 0, len(lines))
	for i, s := range lines {
		r, err := tuple.Parse(s)
		if err != nil {
			return nil, fmt.Errorf("%s: relationship %d: %w", name, i+1, err)
		}
		rels = append(rels, r)
	}
	before, err := migrate.FromServer(ctx, c.server, zclient.New(c.server, c.key))
	if err != nil {
		return nil, err
	}
	var listing *migrate.Source
	if legacy != "" {
		f, err := os.Open(legacy)
		if err != nil {
			return nil, err
		}
		defer func() { _ = f.Close() }()
		if listing, err = migrate.FromListing(legacy, f); err != nil {
			return nil, err
		}
	}
	o := migrate.CompareOptions{Workers: workers}
	if !quiet {
		o.Progress = c.stderr
	}
	return migrate.PlanImport(ctx, before, name, rels, listing, o)
}

// importOrder puts first the relationships that can take access away (see
// migrate.ImportOrder), so that a run stopped partway never leaves access
// the finished import wouldn't give, once they are written.
func (c *client) importOrder(ctx context.Context, lines []string) ([]string, error) {
	resp, err := c.schema.ReadSchema(ctx, connect.NewRequest(&tuplv1.ReadSchemaRequest{Consistency: c.cons()}))
	if err != nil {
		return nil, fmt.Errorf("reading the schema to order the import: %w", err)
	}
	s, err := schema.Load(resp.Msg.GetSchema())
	if err != nil {
		return nil, err
	}
	rels := make([]tuple.Relationship, len(lines))
	for i, line := range lines {
		if rels[i], err = tuple.Parse(line); err != nil {
			return nil, fmt.Errorf("relationship %d: %w", i+1, err)
		}
	}
	ordered, _ := migrate.ImportOrder(s, rels)
	out := make([]string, len(ordered))
	for i, r := range ordered {
		out[i] = r.Full()
	}
	return out, nil
}

// contextArg reads --context: a JSON object, or nothing.
func contextArg(text string) (*structpb.Struct, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil || m == nil {
		return nil, fmt.Errorf("--context must be a JSON object, such as '{\"user_ip\": \"10.0.0.1\"}'")
	}
	return caveatpb.Context(m)
}
