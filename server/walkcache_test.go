package server

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/zbar/datastore/memory"
	zbarv1 "github.com/chandanpasunoori/zbar/gen/zbar/v1"
)

// The pages of a lookup after the first take the walk from the cache, and
// the cache's counts are in /metrics; turned off, there are none.
func TestWalkCacheMetrics(t *testing.T) {
	metricsOf := func(h *harness) string {
		admin := httptest.NewServer(h.srv.AdminHandler())
		defer admin.Close()
		resp, err := http.Get(admin.URL + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return string(b)
	}
	lookup := func(h *harness) []string {
		var ids []string
		cursor := ""
		for {
			resp, err := h.as(ScopeRead).perms.LookupResources(context.Background(), connect.NewRequest(&zbarv1.LookupResourcesRequest{
				ResourceType: "document", Permission: "view", Subject: sub("user:ann"), Limit: 3, Cursor: cursor,
			}))
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, resp.Msg.GetResourceIds()...)
			if cursor = resp.Msg.GetNextCursor(); cursor == "" {
				return ids
			}
		}
	}
	var rels []string
	for i := range 10 {
		rels = append(rels, fmt.Sprintf("document:d%d#viewer@user:ann", i))
	}
	on := start(t, memory.New(), nil)
	on.setup(rels...)
	off := start(t, memory.New(), func(c *Config) { c.WalkCacheBytes = -1 })
	off.setup(rels...)
	if a, b := lookup(on), lookup(off); len(a) != 10 || strings.Join(a, ",") != strings.Join(b, ",") {
		t.Fatalf("with the cache %v, without %v", a, b)
	}
	m := metricsOf(on)
	for _, want := range []string{`zbar_walk_cache_requests_total{outcome="hit"} 3`, `zbar_walk_cache_requests_total{outcome="miss"} 1`, "zbar_walk_cache_evictions_total 0"} {
		if !strings.Contains(m, want) {
			t.Errorf("no %q in /metrics", want)
		}
	}
	if !strings.Contains(m, "zbar_walk_cache_bytes ") || strings.Contains(m, "zbar_walk_cache_bytes 0\n") {
		t.Errorf("the cache's bytes aren't counted")
	}
	if strings.Contains(metricsOf(off), "zbar_walk_cache") {
		t.Error("walk cache metrics with the cache off")
	}
}
