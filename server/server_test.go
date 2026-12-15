package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/datastore/sqlite"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/gen/tupl/v1/tuplv1connect"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

const testSchema = `definition user {}
definition team { relation member: user | team#member }
definition document {
	relation owner: user
	relation viewer: user | team#member
	relation banned: user
	permission edit = owner
	permission view = (viewer + edit) - banned
}`

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	t         *testing.T
	srv       *Server
	url       string
	keys      map[Scope]string
	logs      *syncBuffer
	decisions *syncBuffer
}

func start(t *testing.T, ds datastore.Datastore, edit func(*Config)) *harness {
	t.Helper()
	h := &harness{t: t, keys: map[Scope]string{}, logs: &syncBuffer{}, decisions: &syncBuffer{}}
	cfg := Config{Datastore: ds, Logger: slog.New(slog.NewJSONHandler(h.logs, nil)), Decisions: h.decisions}
	for _, sc := range []Scope{ScopeCheck, ScopeRead, ScopeWrite, ScopeAdmin} {
		secret, line := NewKey(sc.String()+"-key", sc)
		k, err := ParseKey(line)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Keys = append(cfg.Keys, k)
		h.keys[sc] = secret
	}
	if edit != nil {
		edit(&cfg)
	}
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(srv.Handler())
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	ts.Config.Protocols = &p
	ts.Start()
	ctx, cancel := context.WithCancel(context.Background())
	go srv.Run(ctx)
	t.Cleanup(func() {
		cancel()
		ts.Close()
	})
	h.srv, h.url = srv, ts.URL
	return h
}

// bearer adds an API key to every call, unary and streaming.
type bearer string

func (b bearer) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		req.Header().Set("Authorization", "Bearer "+string(b))
		return next(ctx, req)
	}
}

func (b bearer) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		conn.RequestHeader().Set("Authorization", "Bearer "+string(b))
		return conn
	}
}

func (b bearer) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

type clients struct {
	perms  tuplv1connect.PermissionsServiceClient
	rels   tuplv1connect.RelationshipsServiceClient
	schema tuplv1connect.SchemaServiceClient
	watch  tuplv1connect.WatchServiceClient
}

func (h *harness) as(scope Scope) clients {
	opt := connect.WithInterceptors(bearer(h.keys[scope]))
	c := http.DefaultClient
	return clients{
		perms:  tuplv1connect.NewPermissionsServiceClient(c, h.url, opt),
		rels:   tuplv1connect.NewRelationshipsServiceClient(c, h.url, opt),
		schema: tuplv1connect.NewSchemaServiceClient(c, h.url, opt),
		watch:  tuplv1connect.NewWatchServiceClient(c, h.url, opt),
	}
}

func obj(typ, id string) *tuplv1.ObjectRef { return &tuplv1.ObjectRef{Type: typ, Id: id} }

func sub(s string) *tuplv1.SubjectRef {
	x, err := tuple.ParseSubject(s)
	if err != nil {
		panic(err)
	}
	return &tuplv1.SubjectRef{Type: x.Type, Id: x.ID, Relation: x.Relation}
}

func rel(s string) *tuplv1.Relationship { return relOut(tuple.MustParse(s)) }

func touches(rels ...string) []*tuplv1.Update {
	var out []*tuplv1.Update
	for _, r := range rels {
		out = append(out, &tuplv1.Update{Op: tuplv1.Update_OP_TOUCH, Relationship: rel(r)})
	}
	return out
}

func checkReq(resource, perm, subject string) *tuplv1.CheckRequest {
	t, id, _ := strings.Cut(resource, ":")
	return &tuplv1.CheckRequest{Resource: obj(t, id), Permission: perm, Subject: sub(subject)}
}

func wantCode(t *testing.T, err error, code connect.Code, msg string) {
	t.Helper()
	if connect.CodeOf(err) != code || !strings.Contains(err.Error(), msg) {
		t.Fatalf("got %v, want %v containing %q", err, code, msg)
	}
}

// wantReason checks the Tupl-Error-Reason an error reply carries.
func wantReason(t *testing.T, err error, reason string) {
	t.Helper()
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok || ce.Meta().Get(tupl.ReasonHeader) != reason {
		t.Fatalf("%v: want reason %q", err, reason)
	}
}

func (h *harness) setup(rels ...string) string {
	h.t.Helper()
	ctx := context.Background()
	admin := h.as(ScopeAdmin)
	if _, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: testSchema})); err != nil {
		h.t.Fatal(err)
	}
	resp, err := admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches(rels...)}))
	if err != nil {
		h.t.Fatal(err)
	}
	// A read that names no consistency may read at the revision the change
	// feed last saw, which can be from before these writes. Wait for the
	// feed, so the tests' plain reads see what was set up.
	rev, err := h.srv.tokens.decode(resp.Msg.GetWrittenAt())
	if err != nil {
		h.t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); !h.srv.feed.seenAtLeast(rev); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			h.t.Fatalf("the change feed didn't reach revision %d", rev)
		}
	}
	return resp.Msg.GetWrittenAt()
}

func fresh(tok string) *tuplv1.Consistency {
	return &tuplv1.Consistency{Requirement: &tuplv1.Consistency_AtLeastAsFresh{AtLeastAsFresh: tok}}
}

func TestEndToEnd(t *testing.T) {
	h := start(t, memory.New(), nil)
	ctx := context.Background()
	tok := h.setup("document:readme#owner@user:olga", "document:readme#viewer@team:eng#member",
		"team:eng#member@user:alice", "team:eng#member@user:mallory", "document:readme#banned@user:mallory")
	checker := h.as(ScopeCheck)
	for _, c := range []struct {
		subject string
		want    bool
	}{{"user:alice", true}, {"user:olga", true}, {"user:mallory", false}, {"user:zed", false}} {
		req := checkReq("document:readme", "view", c.subject)
		req.Consistency = fresh(tok)
		resp, err := checker.perms.Check(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		want := tuplv1.Result_RESULT_NO_PERMISSION
		if c.want {
			want = tuplv1.Result_RESULT_HAS_PERMISSION
		}
		if resp.Msg.GetAllowed() != c.want || resp.Msg.GetResult() != want || resp.Msg.GetCheckedAt() == "" {
			t.Errorf("%s: %+v", c.subject, resp.Msg)
		}
	}

	reader := h.as(ScopeRead)
	req := checkReq("document:readme", "view", "user:alice")
	req.Explain = true
	resp, err := reader.perms.Check(ctx, connect.NewRequest(req))
	if err != nil || !resp.Msg.GetAllowed() || resp.Msg.GetExplanation().GetKind() != "permission" {
		t.Fatalf("explain: %v %v", resp, err)
	}

	bulk, err := checker.perms.BulkCheck(ctx, connect.NewRequest(&tuplv1.BulkCheckRequest{Items: []*tuplv1.BulkCheckItem{
		{Resource: obj("document", "readme"), Permission: "edit", Subject: sub("user:olga")},
		{Resource: obj("document", "readme"), Permission: "nope", Subject: sub("user:olga")},
		{Resource: obj("document", "readme"), Permission: "edit", Subject: sub("user:alice")},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	r := bulk.Msg.GetResults()
	if len(r) != 3 || !r[0].GetAllowed() || r[1].GetAllowed() || r[1].GetError().GetCode() != "invalid_argument" || r[2].GetAllowed() || bulk.Msg.GetCheckedAt() == "" {
		t.Fatalf("bulk: %+v", bulk.Msg)
	}

	exp, err := reader.perms.Expand(ctx, connect.NewRequest(&tuplv1.ExpandRequest{Resource: obj("document", "readme"), Relation: "viewer"}))
	if err != nil || len(exp.Msg.GetTree().GetSubjects()) != 1 || exp.Msg.GetTree().GetSubjects()[0].GetRelation() != "member" || exp.Msg.GetReadAt() == "" {
		t.Fatalf("expand: %v %v", exp, err)
	}

	sch, err := reader.schema.ReadSchema(ctx, connect.NewRequest(&tuplv1.ReadSchemaRequest{}))
	if err != nil || sch.Msg.GetSchema() != testSchema || sch.Msg.GetReadAt() == "" {
		t.Fatalf("read schema: %v %v", sch, err)
	}

	// Every response that read or wrote names its revision.
	admin := h.as(ScopeAdmin)
	read, err := reader.rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{Filter: &tuplv1.RelationshipFilter{All: true}}))
	if err != nil || read.Msg.GetReadAt() == "" || len(read.Msg.GetRelationships()) != 5 {
		t.Fatalf("read: %v %v", read, err)
	}
	imp, err := admin.rels.ImportRelationships(ctx, connect.NewRequest(&tuplv1.ImportRelationshipsRequest{Relationships: []*tuplv1.Relationship{rel("document:new#owner@user:olga")}}))
	if err != nil || imp.Msg.GetWrittenAt() == "" || imp.Msg.GetCount() != 1 {
		t.Fatalf("import: %v %v", imp, err)
	}
	del, err := admin.rels.DeleteRelationships(ctx, connect.NewRequest(&tuplv1.DeleteRelationshipsRequest{Filter: &tuplv1.RelationshipFilter{ResourceType: "document", ResourceId: "new"}}))
	if err != nil || del.Msg.GetDeletedAt() == "" || del.Msg.GetCount() != 1 {
		t.Fatalf("delete: %v %v", del, err)
	}
	if del.Msg.GetDeletedAt() == imp.Msg.GetWrittenAt() {
		t.Fatal("the delete reports the import's revision")
	}

	lr, err := reader.perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{
		ResourceType: "document", Permission: "view", Subject: sub("user:alice"), Limit: 1, Consistency: fresh(tok),
	}))
	if err != nil || !slices.Equal(lr.Msg.GetResourceIds(), []string{"readme"}) || lr.Msg.GetReadAt() == "" {
		t.Fatalf("lookup resources: %v %v", lr, err)
	}
	if lr.Msg.GetNextCursor() != "" {
		more, err := reader.perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{
			ResourceType: "document", Permission: "view", Subject: sub("user:alice"), Limit: 1, Cursor: lr.Msg.GetNextCursor(),
		}))
		if err != nil || len(more.Msg.GetResourceIds()) != 0 || more.Msg.GetNextCursor() != "" {
			t.Fatalf("lookup resources, page 2: %v %v", more, err)
		}
	}
	ls, err := reader.perms.LookupSubjects(ctx, connect.NewRequest(&tuplv1.LookupSubjectsRequest{
		Resource: obj("document", "readme"), Permission: "view", SubjectType: "user", Consistency: fresh(tok),
	}))
	if err != nil || !slices.Equal(ls.Msg.GetSubjectIds(), []string{"alice", "olga"}) || ls.Msg.GetEveryoneElse() {
		t.Fatalf("lookup subjects: %v %v", ls, err)
	}
	_, err = reader.perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{ResourceType: "document", Permission: "view", Subject: sub("user:alice"), Limit: 5000}))
	wantCode(t, err, connect.CodeResourceExhausted, "maximum page size")
}

// The same server answers a plain HTTP/1.1 JSON POST and a grpc-go client
// over plaintext HTTP/2.
func TestJSONAndGRPC(t *testing.T) {
	h := start(t, memory.New(), nil)
	h.setup("document:readme#owner@user:olga")

	body := `{"resource":{"type":"document","id":"readme"},"permission":"edit","subject":{"type":"user","id":"olga"},"consistency":{"fullyConsistent":true}}`
	req, err := http.NewRequest(http.MethodPost, h.url+"/tupl.v1.PermissionsService/Check", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.keys[ScopeCheck])
	resp, err := (&http.Client{Transport: &http.Transport{}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK || resp.ProtoMajor != 1 || out["result"] != "RESULT_HAS_PERMISSION" || out["allowed"] != true || out["checkedAt"] == "" {
		t.Fatalf("JSON: %s %v", resp.Status, out)
	}
	if resp.Header.Get(RequestIDHeader) == "" {
		t.Fatal("no request id header")
	}

	conn, err := grpc.NewClient(strings.TrimPrefix(h.url, "http://"), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+h.keys[ScopeCheck])
	var got tuplv1.CheckResponse
	if err := conn.Invoke(ctx, tuplv1connect.PermissionsServiceCheckProcedure, checkReq("document:readme", "edit", "user:olga"), &got); err != nil {
		t.Fatal(err)
	}
	if !got.GetAllowed() || got.GetResult() != tuplv1.Result_RESULT_HAS_PERMISSION {
		t.Fatalf("gRPC: %+v", &got)
	}
	err = conn.Invoke(metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer nope"),
		tuplv1connect.PermissionsServiceCheckProcedure, checkReq("document:readme", "edit", "user:olga"), &got)
	if err == nil || !strings.Contains(err.Error(), "Unauthenticated") {
		t.Fatalf("gRPC with a bad key: %v", err)
	}
}

func TestScopes(t *testing.T) {
	h := start(t, memory.New(), nil)
	h.setup("document:readme#owner@user:olga")
	ctx := context.Background()
	calls := []struct {
		name string
		need Scope
		call func(c clients) error
	}{
		{"check", ScopeCheck, func(c clients) error {
			_, err := c.perms.Check(ctx, connect.NewRequest(checkReq("document:readme", "edit", "user:olga")))
			return err
		}},
		{"check with explain", ScopeRead, func(c clients) error {
			r := checkReq("document:readme", "edit", "user:olga")
			r.Explain = true
			_, err := c.perms.Check(ctx, connect.NewRequest(r))
			return err
		}},
		{"expand", ScopeRead, func(c clients) error {
			_, err := c.perms.Expand(ctx, connect.NewRequest(&tuplv1.ExpandRequest{Resource: obj("document", "readme"), Relation: "owner"}))
			return err
		}},
		{"lookup resources", ScopeRead, func(c clients) error {
			_, err := c.perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{ResourceType: "document", Permission: "edit", Subject: sub("user:olga")}))
			return err
		}},
		{"lookup subjects", ScopeRead, func(c clients) error {
			_, err := c.perms.LookupSubjects(ctx, connect.NewRequest(&tuplv1.LookupSubjectsRequest{Resource: obj("document", "readme"), Permission: "edit", SubjectType: "user"}))
			return err
		}},
		{"read", ScopeRead, func(c clients) error {
			_, err := c.rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{Filter: &tuplv1.RelationshipFilter{ResourceType: "document"}}))
			return err
		}},
		{"write", ScopeWrite, func(c clients) error {
			_, err := c.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:x#owner@user:a")}))
			return err
		}},
		{"delete by filter", ScopeAdmin, func(c clients) error {
			_, err := c.rels.DeleteRelationships(ctx, connect.NewRequest(&tuplv1.DeleteRelationshipsRequest{Filter: &tuplv1.RelationshipFilter{ResourceType: "document", ResourceId: "none"}}))
			return err
		}},
		{"import", ScopeAdmin, func(c clients) error {
			_, err := c.rels.ImportRelationships(ctx, connect.NewRequest(&tuplv1.ImportRelationshipsRequest{Relationships: []*tuplv1.Relationship{rel("document:y#owner@user:a")}}))
			return err
		}},
		{"write schema", ScopeAdmin, func(c clients) error {
			_, err := c.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: testSchema}))
			return err
		}},
	}
	for _, c := range calls {
		for _, have := range []Scope{ScopeCheck, ScopeRead, ScopeWrite, ScopeAdmin} {
			err := c.call(h.as(have))
			if have >= c.need && err != nil {
				t.Errorf("%s with a %s key: %v", c.name, have, err)
			}
			if have < c.need && connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("%s with a %s key: got %v, want permission_denied", c.name, have, err)
			}
		}
	}
	anon := clients{perms: tuplv1connect.NewPermissionsServiceClient(http.DefaultClient, h.url)}
	_, err := anon.perms.Check(ctx, connect.NewRequest(checkReq("document:readme", "edit", "user:olga")))
	wantCode(t, err, connect.CodeUnauthenticated, "missing API key")
	wrong := clients{perms: tuplv1connect.NewPermissionsServiceClient(http.DefaultClient, h.url, connect.WithInterceptors(bearer("tupl_wrong")))}
	_, err = wrong.perms.Check(ctx, connect.NewRequest(checkReq("document:readme", "edit", "user:olga")))
	wantCode(t, err, connect.CodeUnauthenticated, "unknown API key")
	for scope, secret := range h.keys {
		if strings.Contains(h.logs.String(), secret) || strings.Contains(h.decisions.String(), secret) {
			t.Fatalf("the %s key appears in a log", scope)
		}
	}
}

// Every RPC has an explicit scope, and a procedure missing from the table
// needs admin.
func TestEveryProcedureHasAScope(t *testing.T) {
	for _, f := range []protoreflect.FileDescriptor{
		tuplv1.File_tupl_v1_permissions_proto, tuplv1.File_tupl_v1_relationships_proto,
		tuplv1.File_tupl_v1_schema_proto, tuplv1.File_tupl_v1_watch_proto,
	} {
		for i := range f.Services().Len() {
			svc := f.Services().Get(i)
			for j := range svc.Methods().Len() {
				proc := "/" + string(svc.FullName()) + "/" + string(svc.Methods().Get(j).Name())
				if _, ok := procedureScopes[proc]; !ok {
					t.Errorf("%s has no scope", proc)
				}
			}
		}
	}
	h := start(t, memory.New(), nil)
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+h.keys[ScopeWrite])
	_, err := h.srv.authorize(context.Background(), "/tupl.v1.NewService/Thing", hdr)
	wantCode(t, err, connect.CodePermissionDenied, "needs admin")
	hdr.Set("Authorization", "Bearer "+h.keys[ScopeAdmin])
	if _, err := h.srv.authorize(context.Background(), "/tupl.v1.NewService/Thing", hdr); err != nil {
		t.Fatal(err)
	}
}

func TestRefusesToStartWithoutKeys(t *testing.T) {
	if _, err := New(context.Background(), Config{Datastore: memory.New()}); err == nil {
		t.Fatal("started with no keys")
	}
	if _, err := New(context.Background(), Config{Datastore: memory.New(), AllowUnauthenticated: true}); err != nil {
		t.Fatal(err)
	}
}

// brokenStore answers schema reads but fails relationship queries with an
// error that must never reach a client.
type brokenStore struct{ *memory.Store }

const secretDetail = "pq: relation tupl_internal_7731 does not exist at 10.1.2.3"

func (b brokenStore) At(rev datastore.Revision) datastore.Reader {
	return brokenReader{b.Store.At(rev)}
}

type brokenReader struct{ datastore.Reader }

func (brokenReader) Query(context.Context, datastore.Filter, datastore.Page) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) {
		yield(tuple.Relationship{}, errors.New(secretDetail))
	}
}

func TestErrorsHideInternals(t *testing.T) {
	store := memory.New()
	h := start(t, brokenStore{store}, nil)
	h.setup()
	body := `{"resource":{"type":"document","id":"readme"},"permission":"view","subject":{"type":"user","id":"alice"}}`
	req, err := http.NewRequest(http.MethodPost, h.url+"/tupl.v1.PermissionsService/Check", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+h.keys[ScopeCheck])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	id := resp.Header.Get(RequestIDHeader)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(raw), `"code":"unavailable"`) {
		t.Fatalf("got %s %s", resp.Status, raw)
	}
	for _, leak := range []string{"tupl_internal_7731", "10.1.2.3", "pq:"} {
		if strings.Contains(string(raw), leak) {
			t.Fatalf("response leaks %q: %s", leak, raw)
		}
	}
	if id == "" || !strings.Contains(h.logs.String(), id) || !strings.Contains(h.logs.String(), "tupl_internal_7731") {
		t.Fatalf("the log must have the request id %q and the real error:\n%s", id, h.logs.String())
	}
	// In a bulk check, a failing store fails the whole request rather than
	// turning into per-item errors.
	item := &tuplv1.BulkCheckItem{Resource: obj("document", "readme"), Permission: "view", Subject: sub("user:alice")}
	_, err = h.as(ScopeCheck).perms.BulkCheck(context.Background(), connect.NewRequest(&tuplv1.BulkCheckRequest{Items: []*tuplv1.BulkCheckItem{item}}))
	wantCode(t, err, connect.CodeUnavailable, "the datastore is unavailable")
	if strings.Contains(err.Error(), "tupl_internal_7731") {
		t.Fatal("bulk check leaks the store error")
	}
}

// Cancellations and deadlines can wrap driver errors that name sockets and
// users; their messages are fixed.
func TestContextErrorsHideInternals(t *testing.T) {
	h := start(t, memory.New(), nil)
	for _, c := range []struct {
		err  error
		code connect.Code
	}{
		{fmt.Errorf("dial unix /var/run/secret.sock user=alice: %w", context.DeadlineExceeded), connect.CodeDeadlineExceeded},
		{fmt.Errorf("query as user=alice on /var/run/secret.sock: %w", context.Canceled), connect.CodeCanceled},
	} {
		err := h.srv.toConnect(context.Background(), c.err)
		if connect.CodeOf(err) != c.code || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "alice") {
			t.Errorf("got %v", err)
		}
	}
}

func TestLimits(t *testing.T) {
	h := start(t, memory.New(), func(c *Config) {
		c.Limits = Limits{MaxBodyBytes: 3000, MaxReplyBytes: 400, MaxSchemaBytes: 2500, MaxBulkCheckItems: 2, MaxPageSize: 3, MaxWriteUpdates: 2, MaxImportBatch: 2}
	})
	h.setup()
	ctx := context.Background()
	admin := h.as(ScopeAdmin)
	item := &tuplv1.BulkCheckItem{Resource: obj("document", "d"), Permission: "view", Subject: sub("user:a")}
	_, err := admin.perms.BulkCheck(ctx, connect.NewRequest(&tuplv1.BulkCheckRequest{Items: []*tuplv1.BulkCheckItem{item, item, item}}))
	wantCode(t, err, connect.CodeResourceExhausted, "bulk check has 3 items; the limit is 2")
	_, err = admin.rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{Filter: &tuplv1.RelationshipFilter{All: true}, Limit: 4}))
	wantCode(t, err, connect.CodeResourceExhausted, "limit 4 is over the maximum page size 3")
	_, err = admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:a#owner@user:a", "document:b#owner@user:a", "document:c#owner@user:a")}))
	wantCode(t, err, connect.CodeResourceExhausted, "write has 3 updates and conditions; the limit is 2")
	_, err = admin.rels.ImportRelationships(ctx, connect.NewRequest(&tuplv1.ImportRelationshipsRequest{Relationships: []*tuplv1.Relationship{rel("document:a#owner@user:a"), rel("document:b#owner@user:a"), rel("document:c#owner@user:a")}}))
	wantCode(t, err, connect.CodeResourceExhausted, "import batch has 3 relationships; the limit is 2")
	_, err = admin.schema.ValidateSchema(ctx, connect.NewRequest(&tuplv1.ValidateSchemaRequest{Schema: strings.Repeat("// padding\n", 400)}))
	wantCode(t, err, connect.CodeResourceExhausted, "larger than configured max")
	// A schema over its own limit, though under the request's, is refused
	// by each call that reads one, before it's read.
	big := testSchema + strings.Repeat("// padding\n", (2600-len(testSchema))/11+1)
	_, err = admin.schema.ValidateSchema(ctx, connect.NewRequest(&tuplv1.ValidateSchemaRequest{Schema: big}))
	wantCode(t, err, connect.CodeResourceExhausted, fmt.Sprintf("schema has %d bytes; the limit is 2500", len(big)))
	_, err = admin.schema.DiffSchema(ctx, connect.NewRequest(&tuplv1.DiffSchemaRequest{Schema: big}))
	wantCode(t, err, connect.CodeResourceExhausted, "the limit is 2500")
	_, err = admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: big, DryRun: true}))
	wantCode(t, err, connect.CodeResourceExhausted, "the limit is 2500")
	if _, err := admin.schema.ValidateSchema(ctx, connect.NewRequest(&tuplv1.ValidateSchemaRequest{Schema: big[:2500]})); err != nil {
		t.Errorf("a schema at the limit: %v", err)
	}
	// A reply over its limit: the explanation of a check through 10
	// permissions that each fail through 2 relations of their own. The
	// limit applies after compression, so the names are hex, which doesn't
	// compress much.
	name := func(i int) string { return fmt.Sprintf("r%x", sha256.Sum256([]byte{byte(i)}))[:41] }
	var b strings.Builder
	b.WriteString("definition user {}\ndefinition doc {\n")
	for i := range 20 {
		fmt.Fprintf(&b, " relation %s: user\n", name(i))
	}
	for i := range 10 {
		fmt.Fprintf(&b, " permission p%d = %s + %s\n", i, name(2*i), name(2*i+1))
	}
	b.WriteString(" permission all = p0")
	for i := 1; i < 10; i++ {
		fmt.Fprintf(&b, " + p%d", i)
	}
	b.WriteString("\n}\n")
	if b.Len() > 3000 {
		t.Fatalf("the schema is %d bytes, over the request limit", b.Len())
	}
	if _, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: b.String(), Force: true})); err != nil {
		t.Fatal(err)
	}
	r := checkReq("doc:d", "all", "user:a")
	r.Explain = true
	_, err = admin.perms.Check(ctx, connect.NewRequest(r))
	wantCode(t, err, connect.CodeResourceExhausted, "exceeds sendMaxBytes 400")
	r.Explain = false
	if _, err := admin.perms.Check(ctx, connect.NewRequest(r)); err != nil {
		t.Errorf("the same check without its explanation fits: %v", err)
	}
}

// At the server's own limits a schema can't take the process down, and the
// longest expression a schema may hold explains in a small, quick reply.
func TestSchemaAtTheLimits(t *testing.T) {
	h := start(t, memory.New(), nil)
	ctx := context.Background()
	admin := h.as(ScopeAdmin)
	// 2,000,000 nested parentheses fit under the 4 MiB request limit, and
	// once overflowed the parser's stack, which Go can't recover from. The
	// schema size limit refuses them first; with it raised, the lexer does.
	deep := "definition user {}\ndefinition doc {\n relation v: user\n permission p = " +
		strings.Repeat("(", 2_000_000) + "v" + strings.Repeat(")", 2_000_000) + "\n}\n"
	_, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: deep, DryRun: true}))
	wantCode(t, err, connect.CodeResourceExhausted, "the limit is 1048576")
	raised := start(t, memory.New(), func(c *Config) { c.Limits = Limits{MaxBodyBytes: 8 << 20, MaxSchemaBytes: 8 << 20} })
	_, err = raised.as(ScopeAdmin).schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: deep, DryRun: true}))
	wantCode(t, err, connect.CodeInvalidArgument, "nests parentheses more than 32 deep")

	chain := "viewer" + strings.Repeat(" - viewer", schema.MaxExprTerms-1)
	src := "definition user {}\ndefinition doc {\n relation viewer: user\n permission view = " + chain + "\n}\n"
	if _, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: src})); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("doc:d#viewer@user:alice")})); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"user:alice", "user:bob"} {
		r := checkReq("doc:d", "view", who)
		r.Explain = true
		start := time.Now()
		resp, err := admin.perms.Check(ctx, connect.NewRequest(r))
		if err != nil {
			t.Fatal(err)
		}
		if took, size := time.Since(start), proto.Size(resp.Msg); took > time.Second || size > 1<<20 {
			t.Errorf("%s: %v, %d bytes", who, took, size)
		}
	}
	tree, err := admin.perms.Expand(ctx, connect.NewRequest(&tuplv1.ExpandRequest{Resource: obj("doc", "d"), Relation: "view"}))
	if err != nil || proto.Size(tree.Msg) > 1<<20 {
		t.Errorf("expand: %v", err)
	}
}

func TestConsistency(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	store := memory.New(memory.WithClock(c.Now), memory.WithRetention(time.Minute))
	h := start(t, store, nil)
	ctx := context.Background()
	first := h.setup("document:d#owner@user:a")
	admin := h.as(ScopeAdmin)
	w, err := admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:d#owner@user:b")}))
	if err != nil {
		t.Fatal(err)
	}
	check := func(cons *tuplv1.Consistency, subject string) (*tuplv1.CheckResponse, error) {
		r := checkReq("document:d", "edit", subject)
		r.Consistency = cons
		resp, err := admin.perms.Check(ctx, connect.NewRequest(r))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	// Read your write.
	if r, err := check(fresh(w.Msg.GetWrittenAt()), "user:b"); err != nil || !r.GetAllowed() {
		t.Fatalf("at least as fresh as the write: %v %v", r, err)
	}
	// Exactly at the earlier revision, b wasn't an owner yet.
	exact := &tuplv1.Consistency{Requirement: &tuplv1.Consistency_AtExactSnapshot{AtExactSnapshot: first}}
	if r, err := check(exact, "user:b"); err != nil || r.GetAllowed() || r.GetCheckedAt() != first {
		t.Fatalf("exact snapshot: %v %v", r, err)
	}
	head, _ := store.Head(ctx)
	future := h.srv.tokens.encode(head + 100)
	_, err = check(fresh(future), "user:b")
	wantCode(t, err, connect.CodeFailedPrecondition, "newer than the store's head")
	wantReason(t, err, "future_token")
	other := newTokens("another store").encode(1)
	_, err = check(fresh(other), "user:b")
	wantCode(t, err, connect.CodeInvalidArgument, "from another store")
	wantReason(t, err, "bad_token")
	_, err = check(fresh("garbage"), "user:b")
	wantCode(t, err, connect.CodeInvalidArgument, "invalid revision token")
	c.advance(2 * time.Minute)
	if _, err := admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:e#owner@user:a")})); err != nil {
		t.Fatal(err)
	}
	store.Compact()
	_, err = check(exact, "user:b")
	wantCode(t, err, connect.CodeFailedPrecondition, "outside the store's history")
	wantReason(t, err, "revision_unavailable")
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// failingWatch fails every watch, as a broken change feed does.
type failingWatch struct{ *memory.Store }

func (failingWatch) Watch(context.Context, datastore.Revision) iter.Seq2[datastore.Change, error] {
	return func(yield func(datastore.Change, error) bool) { yield(datastore.Change{}, errors.New("feed broke")) }
}

// When the feed breaks, the server's view may be stale: the cache is flushed.
func TestFeedFlushesOnError(t *testing.T) {
	var mu sync.Mutex
	resets := 0
	f := newFeed(failingWatch{memory.New()}, time.Second, slog.New(slog.DiscardHandler), newMetrics(nil), func() {
		mu.Lock()
		resets++
		mu.Unlock()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	f.run(ctx)
	mu.Lock()
	defer mu.Unlock()
	if resets < 2 {
		t.Fatalf("the cache was flushed %d times; want one per failed watch", resets)
	}
}

// minimize_latency reads at the feed's revision only while the feed was
// confirmed current within max staleness.
func TestFeedStaleness(t *testing.T) {
	store := memory.New()
	ctx := context.Background()
	for i := range 3 {
		if _, err := store.Write(ctx, datastore.WriteRequest{Updates: []datastore.Update{{Op: datastore.Touch, Rel: tuple.MustParse(fmt.Sprintf("doc:%d#viewer@user:a", i))}}}); err != nil {
			t.Fatal(err)
		}
	}
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	f := newFeed(store, 5*time.Second, slog.Default(), newMetrics(nil), func() {})
	f.now = c.Now
	f.advance(1, true)
	if rev, err := f.current(ctx); err != nil || rev != 1 {
		t.Fatalf("a fresh feed: %d %v, want 1", rev, err)
	}
	c.advance(6 * time.Second)
	if rev, err := f.current(ctx); err != nil || rev != 3 {
		t.Fatalf("a stale feed: %d %v, want the head, 3", rev, err)
	}
}

// Two servers on one SQLite file: a revoke through one is honoured by the
// other within a bound, even after the other cached the old answer.
func TestTwoInstances(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	openStore := func() *sqlite.Store {
		s, err := sqlite.Open(path, sqlite.WithPollInterval(20*time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	// Max staleness is far above the bound below, so only the watch feed,
	// not the staleness fallback, can meet it.
	a := start(t, openStore(), func(c *Config) { c.MaxStaleness = 5 * time.Second })
	b := start(t, openStore(), func(c *Config) { c.MaxStaleness = 5 * time.Second })
	a.setup("document:d#viewer@user:alice")
	ctx := context.Background()
	checkB := func() (bool, error) {
		resp, err := b.as(ScopeCheck).perms.Check(ctx, connect.NewRequest(checkReq("document:d", "view", "user:alice")))
		if err != nil {
			return false, err
		}
		return resp.Msg.GetAllowed(), nil
	}
	// B may lag by up to its max staleness, so wait for it to see the grant.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ok, err := checkB()
		if ok && err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("instance B never saw the grant: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ok, err := checkB(); !ok || err != nil {
		t.Fatalf("second check on B (cached): %v %v", ok, err)
	}
	if _, err := a.as(ScopeWrite).rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: []*tuplv1.Update{
		{Op: tuplv1.Update_OP_DELETE, Relationship: rel("document:d#viewer@user:alice")},
	}})); err != nil {
		t.Fatal(err)
	}
	revoked := time.Now()
	for {
		ok, err := checkB()
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if time.Since(revoked) > time.Second {
			t.Fatal("instance B still allows alice 1s after the revoke on A")
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Logf("instance B denied alice %v after the revoke on A", time.Since(revoked).Round(time.Millisecond))

	// With A's token, B reads A's write at once, whatever its feed has seen.
	w, err := a.as(ScopeWrite).rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:d#viewer@user:bob")}))
	if err != nil {
		t.Fatal(err)
	}
	req := checkReq("document:d", "view", "user:bob")
	req.Consistency = fresh(w.Msg.GetWrittenAt())
	resp, err := b.as(ScopeCheck).perms.Check(ctx, connect.NewRequest(req))
	if err != nil || !resp.Msg.GetAllowed() {
		t.Fatalf("B at least as fresh as A's write: %v %v", resp, err)
	}
}

func TestDecisionLog(t *testing.T) {
	h := start(t, memory.New(), func(c *Config) { c.AllowedSampleRate, c.DeniedSampleRate = 1, 1 })
	h.setup("document:d#owner@user:olga")
	ctx := context.Background()
	for _, s := range []string{"user:olga", "user:zed"} {
		if _, err := h.as(ScopeCheck).perms.Check(ctx, connect.NewRequest(checkReq("document:d", "edit", s))); err != nil {
			t.Fatal(err)
		}
	}
	var got []Decision
	for line := range strings.Lines(h.decisions.String()) {
		var d Decision
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatal(err)
		}
		got = append(got, d)
	}
	for _, k := range h.srv.cfg.Keys {
		if strings.Contains(h.decisions.String(), hex.EncodeToString(k.Hash[:])) || strings.Contains(h.decisions.String(), h.keys[k.Scope]) {
			t.Fatal("a decision log line holds a key or its hash")
		}
	}
	if len(got) != 2 || !got[0].Allowed || got[1].Allowed || got[1].Subject != "user:zed" ||
		got[0].Key != "check-key" || got[0].RequestID == "" || got[0].Revision == "" ||
		!strings.Contains(got[0].Explanation, "document:d#owner@user:olga") || !strings.Contains(got[1].Explanation, "no relationship grants user:zed") {
		t.Fatalf("decisions: %+v", got)
	}
}

func TestDecisionSampling(t *testing.T) {
	count := func(allowed bool) int {
		d := newDecisions(io.Discard, 0.25, 0.5)
		n := 0
		d.sample = func() float64 { n++; return float64(n%4) / 4 }
		got := 0
		for range 400 {
			if d.wants(allowed, nil) {
				got++
			}
		}
		return got
	}
	if a, d := count(true), count(false); a != 100 || d != 200 {
		t.Fatalf("sampled %d allowed and %d denied of 400 each, want 100 and 200", a, d)
	}
	if !newDecisions(io.Discard, 0, 0).wants(true, errors.New("x")) {
		t.Fatal("an error must always be logged")
	}
	if newDecisions(nil, 1, 1).wants(true, nil) {
		t.Fatal("no writer, but a decision was wanted")
	}
}

func TestAdmin(t *testing.T) {
	h := start(t, memory.New(), nil)
	admin := httptest.NewServer(h.srv.AdminHandler())
	defer admin.Close()
	get := func(url string) (int, string) {
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, _ := get(admin.URL + "/healthz"); code != 200 {
		t.Fatalf("healthz %d", code)
	}
	if code, _ := get(admin.URL + "/readyz"); code != 200 {
		t.Fatalf("readyz %d", code)
	}
	h.setup("document:d#owner@user:olga")
	if _, err := h.as(ScopeCheck).perms.Check(context.Background(), connect.NewRequest(checkReq("document:d", "edit", "user:olga"))); err != nil {
		t.Fatal(err)
	}
	code, body := get(admin.URL + "/metrics")
	if code != 200 || !strings.Contains(body, `tupl_checks_total{result="allowed"} 1`) || !strings.Contains(body, "tupl_check_cache_requests_total") {
		t.Fatalf("metrics %d:\n%s", code, body)
	}
	for _, p := range []string{"/metrics", "/healthz", "/readyz"} {
		if code, _ := get(h.url + p); code != http.StatusNotFound {
			t.Fatalf("the public listener serves %s (%d)", p, code)
		}
	}
	broken := start(t, brokenHead{memory.New()}, nil)
	ba := httptest.NewServer(broken.srv.AdminHandler())
	defer ba.Close()
	if code, _ := get(ba.URL + "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("readyz with a broken store: %d", code)
	}
}

type brokenHead struct{ *memory.Store }

func (brokenHead) Head(context.Context) (datastore.Revision, error) {
	return 0, errors.New("down")
}

func TestReadExportWatch(t *testing.T) {
	h := start(t, memory.New(), nil)
	var rels []string
	for i := range 5 {
		rels = append(rels, fmt.Sprintf("document:d%d#owner@user:a", i))
	}
	tok := h.setup(rels...)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	reader := h.as(ScopeRead)
	var got []string
	cursor := ""
	for range 10 {
		resp, err := reader.rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{
			Filter: &tuplv1.RelationshipFilter{ResourceType: "document"}, Limit: 2, Cursor: cursor, Consistency: fresh(tok),
		}))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range resp.Msg.GetRelationships() {
			got = append(got, relIn(r).String())
		}
		if cursor == "" {
			// A write between pages doesn't change what the cursor reads.
			if _, err := h.as(ScopeWrite).rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:d0x#owner@user:a")})); err != nil {
				t.Fatal(err)
			}
		}
		if cursor = resp.Msg.GetNextCursor(); cursor == "" {
			break
		}
	}
	if !slices.Equal(got, rels) {
		t.Fatalf("paged read: %v", got)
	}

	stream, err := reader.rels.ExportRelationships(ctx, connect.NewRequest(&tuplv1.ExportRelationshipsRequest{Consistency: &tuplv1.Consistency{Requirement: &tuplv1.Consistency_FullyConsistent{FullyConsistent: true}}}))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for stream.Receive() {
		n += len(stream.Msg().GetRelationships())
	}
	if stream.Err() != nil || n != 6 {
		t.Fatalf("export: %d relationships, %v", n, stream.Err())
	}

	w, err := reader.watch.Watch(ctx, connect.NewRequest(&tuplv1.WatchRequest{After: tok}))
	if err != nil {
		t.Fatal(err)
	}
	if !w.Receive() || len(w.Msg().GetCreated()) != 1 || relIn(w.Msg().GetCreated()[0]).String() != "document:d0x#owner@user:a" {
		t.Fatalf("watch: %v %v", w.Msg(), w.Err())
	}
	_ = w.Close()
}

// A watch from before the history ends with an error frame, which tells a
// caching client to flush.
func TestWatchEndsWithError(t *testing.T) {
	c := &fakeClock{now: time.Unix(1_000_000, 0)}
	store := memory.New(memory.WithClock(c.Now), memory.WithRetention(time.Minute))
	h := start(t, store, nil)
	tok := h.setup("document:d#owner@user:a")
	ctx := context.Background()
	if _, err := h.as(ScopeWrite).rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches("document:e#owner@user:a")})); err != nil {
		t.Fatal(err)
	}
	c.advance(2 * time.Minute)
	store.Compact()
	w, err := h.as(ScopeRead).watch.Watch(ctx, connect.NewRequest(&tuplv1.WatchRequest{After: tok}))
	if err != nil {
		t.Fatal(err)
	}
	for w.Receive() {
		t.Fatalf("unexpected change %v", w.Msg())
	}
	wantCode(t, w.Err(), connect.CodeFailedPrecondition, "outside the store's history")
}

func TestSchemaService(t *testing.T) {
	h := start(t, memory.New(), nil)
	h.setup("document:d#banned@user:x")
	ctx := context.Background()
	admin := h.as(ScopeAdmin)
	v, err := admin.schema.ValidateSchema(ctx, connect.NewRequest(&tuplv1.ValidateSchemaRequest{Schema: "definition doc {\n relation v: usr\n}"}))
	if err != nil || len(v.Msg.GetErrors()) != 1 || v.Msg.GetErrors()[0].GetLine() != 2 || !strings.Contains(v.Msg.GetErrors()[0].GetMessage(), "unknown type") {
		t.Fatalf("validate: %v %v", v, err)
	}
	noBanned := strings.Replace(strings.Replace(testSchema, "\trelation banned: user\n", "", 1), " - banned", "", 1)
	d, err := admin.schema.DiffSchema(ctx, connect.NewRequest(&tuplv1.DiffSchemaRequest{Schema: noBanned}))
	if err != nil || !slices.Contains(d.Msg.GetChanges(), "relation document#banned removed") || len(d.Msg.GetOrphans()) != 1 || d.Msg.GetOrphans()[0].GetCount() != 1 {
		t.Fatalf("diff: %v %v", d, err)
	}
	_, err = admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: noBanned}))
	wantCode(t, err, connect.CodeFailedPrecondition, "relation document#banned removed")
	res, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: noBanned, Force: true}))
	if err != nil || res.Msg.GetWrittenAt() == "" || res.Msg.GetOrphans()[0].GetSample()[0].GetSubject().GetId() != "x" {
		t.Fatalf("forced write: %v %v", res, err)
	}
}
