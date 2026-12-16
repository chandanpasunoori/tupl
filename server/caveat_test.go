package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"connectrpc.com/connect"
	dto "github.com/prometheus/client_model/go"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/chandanpasunoori/tupl/datastore/memory"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
)

const caveatAPISchema = `caveat on_net(user_ip ipaddress, cidr string) {
	user_ip.in_cidr(cidr)
}

definition user {}

definition document {
	relation viewer: user | user with on_net
	relation owner: user
	permission view = viewer + owner
}`

func TestCaveatsThroughTheAPI(t *testing.T) {
	ctx := context.Background()
	h := start(t, memory.New(), nil)
	admin := h.as(ScopeAdmin)
	if _, err := admin.schema.WriteSchema(ctx, connect.NewRequest(&tuplv1.WriteSchemaRequest{Schema: caveatAPISchema})); err != nil {
		t.Fatal(err)
	}
	write := func(rels ...string) error {
		_, err := admin.rels.WriteRelationships(ctx, connect.NewRequest(&tuplv1.WriteRelationshipsRequest{Updates: touches(rels...)}))
		return err
	}
	if err := write(`document:d#viewer@user:bob[on_net:{"cidr":"10.0.0.0/8"}]`, `document:d#owner@user:ann`); err != nil {
		t.Fatal(err)
	}

	// Refused writes: a caveat the relation doesn't list, one the schema
	// lacks, a stored context of the wrong type, and a plain relationship
	// where only the caveated form is listed is fine (viewer lists both).
	for _, c := range []struct{ rel, want string }{
		{`document:d#owner@user:x[on_net]`, "doesn't allow user with on_net (it allows user)"},
		{`document:d#viewer@user:x[nope]`, "doesn't allow user with nope"},
		{`document:d#viewer@user:x[on_net:{"cidr":7}]`, "cidr"},
		{`document:d#viewer@user:x[on_net:{"stray":1}]`, "stray"},
	} {
		if err := write(c.rel); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), c.want) {
			t.Errorf("write %s: %v, want invalid_argument containing %q", c.rel, err, c.want)
		}
	}

	// Read returns the caveat with its stored context.
	resp, err := h.as(ScopeRead).rels.ReadRelationships(ctx, connect.NewRequest(&tuplv1.ReadRelationshipsRequest{
		Filter: &tuplv1.RelationshipFilter{ResourceType: "document", Relation: "viewer"}}))
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.Msg.GetRelationships(); len(got) != 1 || got[0].GetCaveat().GetName() != "on_net" ||
		got[0].GetCaveat().GetContext().GetFields()["cidr"].GetStringValue() != "10.0.0.0/8" {
		t.Fatalf("read: %v, want bob's viewer with on_net and its cidr", got)
	}

	checker := h.as(ScopeCheck).perms
	check := func(who string, cctx map[string]any) *tuplv1.CheckResponse {
		t.Helper()
		req := checkReq("document:d", "view", who)
		if cctx != nil {
			s, err := structpb.NewStruct(cctx)
			if err != nil {
				t.Fatal(err)
			}
			req.Context = s
		}
		resp, err := checker.Check(ctx, connect.NewRequest(req))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg
	}
	in, out := map[string]any{"user_ip": "10.1.2.3"}, map[string]any{"user_ip": "192.168.0.1"}
	// The same request with two contexts gets two answers, each time: a
	// cached answer would repeat the first.
	for range 2 {
		if r := check("user:bob", in); r.GetResult() != tuplv1.Result_RESULT_HAS_PERMISSION || !r.GetAllowed() {
			t.Fatalf("bob inside the network: %v", r)
		}
		if r := check("user:bob", out); r.GetResult() != tuplv1.Result_RESULT_NO_PERMISSION || r.GetAllowed() {
			t.Fatalf("bob outside it: %v", r)
		}
	}
	r := check("user:bob", nil)
	if r.GetResult() != tuplv1.Result_RESULT_CONDITIONAL || r.GetAllowed() || !slices.Equal(r.GetMissingContext(), []string{"user_ip"}) {
		t.Fatalf("bob with no context: %v, want conditional on user_ip and not allowed", r)
	}
	// ann's answer reads no caveat, so it is cached whatever the context.
	hits := func() float64 {
		var m dto.Metric
		if err := h.srv.metrics.cacheRequests.WithLabelValues("hit").Write(&m); err != nil {
			t.Fatal(err)
		}
		return m.GetCounter().GetValue()
	}
	start := hits()
	check("user:ann", in)
	check("user:ann", out)
	if got := hits() - start; got != 1 {
		t.Errorf("ann's two checks, through no caveat, with two contexts: %v cache hits, want 1", got)
	}
	// And bob's, through a caveat, never hit it.
	start = hits()
	check("user:bob", in)
	check("user:bob", in)
	if got := hits() - start; got != 0 {
		t.Errorf("bob's checks through a caveat: %v cache hits, want 0", got)
	}

	// BulkCheck: each item its own context.
	item := func(cctx map[string]any) *tuplv1.BulkCheckItem {
		s, _ := structpb.NewStruct(cctx)
		return &tuplv1.BulkCheckItem{Resource: obj("document", "d"), Permission: "view", Subject: sub("user:bob"), Context: s}
	}
	bresp, err := checker.BulkCheck(ctx, connect.NewRequest(&tuplv1.BulkCheckRequest{Items: []*tuplv1.BulkCheckItem{item(in), item(out), item(map[string]any{})}}))
	if err != nil {
		t.Fatal(err)
	}
	got := bresp.Msg.GetResults()
	if got[0].GetResult() != tuplv1.Result_RESULT_HAS_PERMISSION || got[1].GetResult() != tuplv1.Result_RESULT_NO_PERMISSION ||
		got[2].GetResult() != tuplv1.Result_RESULT_CONDITIONAL || !slices.Equal(got[2].GetMissingContext(), []string{"user_ip"}) {
		t.Fatalf("bulk: %v", got)
	}

	// Lookups list what is definitely allowed under their context.
	lookup := func(cctx map[string]any) []string {
		s, _ := structpb.NewStruct(cctx)
		resp, err := h.as(ScopeRead).perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{
			ResourceType: "document", Permission: "view", Subject: sub("user:bob"), Context: s}))
		if err != nil {
			t.Fatal(err)
		}
		return resp.Msg.GetResourceIds()
	}
	if got := lookup(in); !slices.Equal(got, []string{"d"}) {
		t.Errorf("lookup inside the network: %v", got)
	}
	if got := lookup(nil); len(got) != 0 {
		t.Errorf("lookup with no context: %v, want nothing: conditional isn't allowed", got)
	}
	sresp, err := h.as(ScopeRead).perms.LookupSubjects(ctx, connect.NewRequest(&tuplv1.LookupSubjectsRequest{
		Resource: obj("document", "d"), Permission: "view", SubjectType: "user", Context: func() *structpb.Struct { s, _ := structpb.NewStruct(out); return s }()}))
	if err != nil {
		t.Fatal(err)
	}
	if got := sresp.Msg.GetSubjectIds(); !slices.Equal(got, []string{"ann"}) {
		t.Errorf("subjects outside the network: %v, want only ann", got)
	}

	// A schema change that strands one form of a subject, the caveated
	// readers, reports them without a filter: any filter for them would
	// select the plain ones too.
	diff, err := h.as(ScopeRead).schema.DiffSchema(ctx, connect.NewRequest(&tuplv1.DiffSchemaRequest{
		Schema: strings.Replace(caveatAPISchema, "relation viewer: user | user with on_net", "relation viewer: user", 1)}))
	if err != nil {
		t.Fatal(err)
	}
	if o := diff.Msg.GetOrphans(); len(o) != 1 || o[0].GetCount() != 1 || o[0].GetFilter() != nil {
		t.Fatalf("orphans of dropping the caveated form: %v, want bob's alone, with no filter", o)
	}

	// A context over 4 KiB is refused, for checks and lookups alike.
	big, _ := structpb.NewStruct(map[string]any{"user_ip": "10.0.0.1", "pad": strings.Repeat("x", 5000)})
	req := checkReq("document:d", "view", "user:bob")
	req.Context = big
	_, err = checker.Check(ctx, connect.NewRequest(req))
	wantCode(t, err, connect.CodeInvalidArgument, "the limit is 4096")
	// nobody has no candidates to check, so only the server's own cap
	// stands between this context and the evaluator.
	_, err = h.as(ScopeRead).perms.LookupResources(ctx, connect.NewRequest(&tuplv1.LookupResourcesRequest{
		ResourceType: "document", Permission: "view", Subject: sub("user:nobody"), Context: big}))
	wantCode(t, err, connect.CodeInvalidArgument, "the limit is 4096")
}
