package server

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl/datastore/memory"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
)

// comparedCounts returns tupl_compared_checks_total by "outcome type
// permission", every series of it.
func comparedCounts(t *testing.T, s *Server) map[string]float64 {
	t.Helper()
	fams, err := s.metrics.registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]float64{}
	for _, f := range fams {
		if f.GetName() != "tupl_compared_checks_total" {
			continue
		}
		for _, m := range f.GetMetric() {
			l := map[string]string{}
			for _, p := range m.GetLabel() {
				l[p.GetName()] = p.GetValue()
			}
			out[l["outcome"]+" "+l["resource_type"]+" "+l["permission"]] = m.GetCounter().GetValue()
		}
	}
	return out
}

// unlogged returns tupl_mismatches_unlogged_total, or -1 if it isn't there.
func unlogged(s *Server) float64 {
	fams, _ := s.metrics.registry.Gather()
	for _, f := range fams {
		if f.GetName() == "tupl_mismatches_unlogged_total" {
			return f.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return -1
}

func decisionsOf(t *testing.T, h *harness) []Decision {
	t.Helper()
	var out []Decision
	for line := range strings.Lines(h.decisions.String()) {
		var d Decision
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// compare sends a check of document:d carrying legacy, nil for none.
func (h *harness) compare(perm, subject string, legacy *bool) error {
	r := checkReq("document:d", perm, subject)
	r.LegacyAllowed = legacy
	_, err := h.as(ScopeCheck).perms.Check(context.Background(), connect.NewRequest(r))
	return err
}

var yes, no = new(true), new(false)

// Checks that carry another system's decision are compared with it: every
// outcome is counted by type and permission, and every disagreement is
// logged with its cause and explanation, though nothing else is sampled.
func TestCompareWithLegacy(t *testing.T) {
	h := start(t, memory.New(), nil)
	h.srv.dlog.sample = func() float64 { return 1 } // above every rate: sample nothing
	h.setup("document:d#owner@user:olga", "document:d#viewer@team:t#member", "team:t#member@user:tim",
		"document:d#viewer@user:bob", "document:d#banned@user:bob")
	for _, c := range []struct {
		perm, subject string
		legacy        *bool
	}{
		{"edit", "user:olga", yes}, // agree
		{"edit", "user:zed", no},   // agree
		{"view", "user:tim", no},   // tupl allows, through the team
		{"view", "user:bob", yes},  // tupl denies: bob is banned
		{"view", "user:zed", yes},  // tupl denies: no relationship names zed
		{"view", "user:olga", nil}, // not compared
	} {
		if err := h.compare(c.perm, c.subject, c.legacy); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.compare("nope", "user:olga", yes); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("an unknown permission: %v", err)
	}
	items := []*tuplv1.BulkCheckItem{
		{Resource: obj("document", "d"), Permission: "edit", Subject: sub("user:olga"), LegacyAllowed: no}, // tupl allows
		{Resource: obj("document", "d"), Permission: "edit", Subject: sub("user:tim"), LegacyAllowed: no},  // agree
		{Resource: obj("document", "d"), Permission: "edit", Subject: sub("user:tim")},                     // not compared
	}
	if _, err := h.as(ScopeCheck).perms.BulkCheck(context.Background(), connect.NewRequest(&tuplv1.BulkCheckRequest{Items: items})); err != nil {
		t.Fatal(err)
	}

	want := map[string]float64{
		"agree document edit":       3,
		"tupl_allows document view": 1,
		"tupl_allows document edit": 1,
		"tupl_denies document view": 2,
		// A failed check's names stay out of the labels.
		"error  ": 1,
	}
	if got := comparedCounts(t, h.srv); !maps.Equal(got, want) {
		t.Fatalf("tupl_compared_checks_total:\n got %v\nwant %v", got, want)
	}
	if n := unlogged(h.srv); n != 0 {
		t.Fatalf("%v mismatches unlogged, want 0", n)
	}

	var got []string
	for _, d := range decisionsOf(t, h) {
		legacy := "-"
		if d.LegacyAllowed != nil {
			legacy = fmt.Sprint(*d.LegacyAllowed)
		}
		got = append(got, fmt.Sprintf("%s %s %s tupl=%v legacy=%s cause=%q explained=%v error=%v",
			d.Subject, d.Permission, d.Outcome, d.Allowed, legacy, d.Cause, d.Explanation != "", d.Error != ""))
	}
	wantLines := []string{
		`user:tim view tupl_allows tupl=true legacy=false cause="via document#viewer@team#member > team#member@user" explained=true error=false`,
		`user:bob view tupl_denies tupl=false legacy=true cause="excluded document#banned" explained=true error=false`,
		`user:zed view tupl_denies tupl=false legacy=true cause="unknown_subject" explained=true error=false`,
		`user:olga nope error tupl=false legacy=true cause="" explained=false error=true`,
		`user:olga edit tupl_allows tupl=true legacy=false cause="via document#owner@user" explained=true error=false`,
	}
	if strings.Join(got, "\n") != strings.Join(wantLines, "\n") {
		t.Fatalf("decision log:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(wantLines, "\n"))
	}
	if n := h.srv.logExplains.Load(); n != 4 {
		t.Fatalf("%d explanations computed for the log, want 4, one for each disagreement", n)
	}
}

// Past MismatchLogPerSecond, a disagreement is counted, not logged, and its
// explanation is never computed.
func TestMismatchLogCap(t *testing.T) {
	h := start(t, memory.New(), func(c *Config) { c.MismatchLogPerSecond = 2 })
	h.srv.dlog.sample = func() float64 { return 1 }
	clock := time.Unix(1_000_000, 0)
	l := h.srv.mismatches
	l.mu.Lock()
	l.now = func() time.Time { return clock }
	l.last, l.tokens = clock, 2
	l.mu.Unlock()
	tick := func(d time.Duration) {
		l.mu.Lock()
		clock = clock.Add(d)
		l.mu.Unlock()
	}
	h.setup("document:d#owner@user:olga")
	expect := func(n int, lines int, dropped float64) {
		t.Helper()
		for range n {
			if err := h.compare("edit", "user:olga", no); err != nil {
				t.Fatal(err)
			}
		}
		if got := len(decisionsOf(t, h)); got != lines {
			t.Fatalf("%d lines logged, want %d", got, lines)
		}
		if got := unlogged(h.srv); got != dropped {
			t.Fatalf("%v unlogged, want %v", got, dropped)
		}
		if got := h.srv.logExplains.Load(); got != int64(lines) {
			t.Fatalf("%d explanations computed for %d lines", got, lines)
		}
	}
	expect(5, 2, 3) // a burst of a second's worth
	tick(time.Second)
	expect(3, 4, 4) // a second refills two
	tick(250 * time.Millisecond)
	expect(1, 4, 5) // a quarter second is half a line
	tick(250 * time.Millisecond)
	expect(1, 5, 5)
	tick(-time.Hour)
	expect(1, 5, 6) // a clock stepping back adds nothing,
	tick(time.Second)
	expect(1, 6, 6) // and takes nothing away
	tick(10 * time.Second)
	expect(5, 8, 9) // a long quiet spell still refills only a second's worth
}

// With no decision log, or a negative rate, disagreements are only counted.
func TestMismatchesUnlogged(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"no log":        func(c *Config) { c.Decisions = nil },
		"negative rate": func(c *Config) { c.MismatchLogPerSecond = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			h := start(t, memory.New(), edit)
			h.setup("document:d#owner@user:olga")
			if err := h.compare("edit", "user:olga", no); err != nil {
				t.Fatal(err)
			}
			if got := unlogged(h.srv); got != 1 {
				t.Fatalf("%v unlogged, want 1", got)
			}
			if h.decisions.String() != "" || h.srv.logExplains.Load() != 0 {
				t.Fatalf("logged %q, with %d explanations", h.decisions.String(), h.srv.logExplains.Load())
			}
		})
	}
}

// A rate under one a second still admits whole lines.
func TestLimiterSlowRate(t *testing.T) {
	clock := time.Unix(0, 0)
	l := newLimiter(0.5)
	l.now, l.last = func() time.Time { return clock }, clock
	if !l.allow() || l.allow() {
		t.Fatal("a burst of one, then none")
	}
	clock = clock.Add(time.Second)
	if l.allow() {
		t.Fatal("half a token admitted a line")
	}
	clock = clock.Add(time.Second)
	if !l.allow() {
		t.Fatal("two seconds at 0.5 a second didn't admit a line")
	}
}
