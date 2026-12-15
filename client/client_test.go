package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/gen/tupl/v1/tuplv1connect"
)

// fake is a server whose answers the test sets.
type fake struct {
	tuplv1connect.UnimplementedPermissionsServiceHandler
	tuplv1connect.UnimplementedRelationshipsServiceHandler
	tuplv1connect.UnimplementedSchemaServiceHandler

	mu      sync.Mutex
	calls   int
	headers []http.Header
	paths   []string
	// fail is the error of the first fails calls, nil for every call when
	// fails is negative.
	fail   *connect.Error
	fails  int
	result tuplv1.Result
	delay  time.Duration
	// short drops this many results from a bulk check's reply.
	short int
	// pages answers a lookup sent cursor with its ids and next cursor.
	pages func(cursor string) ([]string, string)
	// legacy is the legacy_allowed of each check received, "-" when unset.
	legacy []string
}

func (f *fake) sawLegacy(v *bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := "-"
	if v != nil {
		s = fmt.Sprint(*v)
	}
	f.legacy = append(f.legacy, s)
}

func (f *fake) called(h http.Header) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.headers = append(f.headers, h.Clone())
	if f.fail != nil && (f.fails < 0 || f.calls <= f.fails) {
		return f.fail
	}
	return nil
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fake) Check(ctx context.Context, req *connect.Request[tuplv1.CheckRequest]) (*connect.Response[tuplv1.CheckResponse], error) {
	if err := f.called(req.Header()); err != nil {
		return nil, err
	}
	f.sawLegacy(req.Msg.LegacyAllowed)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(f.delay):
	}
	return connect.NewResponse(&tuplv1.CheckResponse{Result: f.result, Allowed: true}), nil
}

func (f *fake) BulkCheck(_ context.Context, req *connect.Request[tuplv1.BulkCheckRequest]) (*connect.Response[tuplv1.BulkCheckResponse], error) {
	if err := f.called(req.Header()); err != nil {
		return nil, err
	}
	resp := &tuplv1.BulkCheckResponse{}
	for _, it := range req.Msg.GetItems() {
		f.sawLegacy(it.LegacyAllowed)
		resp.Results = append(resp.Results, &tuplv1.BulkCheckResult{Result: f.result, Allowed: true})
	}
	resp.Results = resp.Results[:len(resp.Results)-f.short]
	return connect.NewResponse(resp), nil
}

func (f *fake) WriteRelationships(_ context.Context, req *connect.Request[tuplv1.WriteRelationshipsRequest]) (*connect.Response[tuplv1.WriteRelationshipsResponse], error) {
	if err := f.called(req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&tuplv1.WriteRelationshipsResponse{WrittenAt: "tok"}), nil
}

func (f *fake) ReadRelationships(_ context.Context, req *connect.Request[tuplv1.ReadRelationshipsRequest]) (*connect.Response[tuplv1.ReadRelationshipsResponse], error) {
	if err := f.called(req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&tuplv1.ReadRelationshipsResponse{}), nil
}

func (f *fake) LookupResources(_ context.Context, req *connect.Request[tuplv1.LookupResourcesRequest]) (*connect.Response[tuplv1.LookupResourcesResponse], error) {
	if err := f.called(req.Header()); err != nil {
		return nil, err
	}
	ids, next := f.pages(req.Msg.GetCursor())
	return connect.NewResponse(&tuplv1.LookupResourcesResponse{ResourceIds: ids, NextCursor: next}), nil
}

func (f *fake) WriteSchema(_ context.Context, req *connect.Request[tuplv1.WriteSchemaRequest]) (*connect.Response[tuplv1.WriteSchemaResponse], error) {
	if err := f.called(req.Header()); err != nil {
		return nil, err
	}
	return connect.NewResponse(&tuplv1.WriteSchemaResponse{WrittenAt: "tok"}), nil
}

func serve(t *testing.T, f *fake) string {
	mux := http.NewServeMux()
	mux.Handle(tuplv1connect.NewPermissionsServiceHandler(f))
	mux.Handle(tuplv1connect.NewRelationshipsServiceHandler(f))
	mux.Handle(tuplv1connect.NewSchemaServiceHandler(f))
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path)
		f.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

const testKey = "tupl_THISKEYMUSTNEVERBEPRINTED"

func newTest(url string, opts ...Option) *Client {
	c := New(url, testKey, opts...)
	c.backoff = time.Millisecond
	return c
}

var aliceEdits = tupl.User("alice").Can("edit").On("document", "readme")

// Only RESULT_HAS_PERMISSION allows, whatever the allowed field says.
func TestDenyUnlessExplicit(t *testing.T) {
	ctx := t.Context()
	for _, r := range []tuplv1.Result{tuplv1.Result_RESULT_UNSPECIFIED, tuplv1.Result_RESULT_CONDITIONAL, tuplv1.Result(7), tuplv1.Result_RESULT_NO_PERMISSION} {
		f := &fake{result: r}
		c := newTest(serve(t, f))
		if ok, err := c.Check(ctx, aliceEdits); ok || err != nil {
			t.Errorf("Check with %v and allowed=true: %v, %v; want denied", r, ok, err)
		}
		if ok, _, err := c.Explain(ctx, aliceEdits); ok || err != nil {
			t.Errorf("Explain with %v and allowed=true: %v, %v; want denied", r, ok, err)
		}
		if oks, err := c.CheckAll(ctx, aliceEdits, aliceEdits); err != nil || oks[0] || oks[1] {
			t.Errorf("CheckAll with %v and allowed=true: %v, %v; want denied", r, oks, err)
		}
	}
	c := newTest(serve(t, &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}))
	if ok, err := c.Check(ctx, aliceEdits); !ok || err != nil {
		t.Errorf("Check with RESULT_HAS_PERMISSION: %v, %v; want allowed", ok, err)
	}
}

// The key appears in no printed form of the client or of its errors.
func TestKeyNeverPrinted(t *testing.T) {
	ctx := t.Context()
	f := &fake{fail: connect.NewError(connect.CodeUnauthenticated, errors.New("no such key")), fails: -1}
	c := newTest(serve(t, f))
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := "http://" + l.Addr().String()
	_ = l.Close()
	slow := newTest(serve(t, &fake{delay: time.Second, result: tuplv1.Result_RESULT_HAS_PERMISSION}), WithTimeout(20*time.Millisecond))

	var printed []string
	// A struct holding a client in an unexported field prints it raw,
	// without calling its Format.
	holder := struct{ c Client }{*c}
	for _, v := range []any{c, *c, c.Using(tupl.Full()), New(down, testKey), holder, &holder} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x"} {
			printed = append(printed, fmt.Sprintf(verb, v))
		}
	}
	var errs []error
	_, err = c.Check(ctx, aliceEdits)
	errs = append(errs, err)
	_, err = c.Write(ctx, tupl.Create(tupl.User("a").As("owner").On("document", "x")))
	errs = append(errs, err)
	_, err = New(down, testKey).Check(ctx, aliceEdits)
	errs = append(errs, err)
	_, err = slow.Check(ctx, aliceEdits)
	errs = append(errs, err)
	for _, err := range errs {
		if err == nil {
			t.Fatal("a call that should fail succeeded")
		}
		printed = append(printed, err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err))
	}
	for _, p := range printed {
		if strings.Contains(p, testKey) || strings.Contains(p, "THISKEY") {
			t.Errorf("the key is printed: %s", p)
		}
	}
	// It is sent, though.
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.headers[0].Get("Authorization"); got != "Bearer "+testKey {
		t.Errorf("Authorization header %q", got)
	}
}

// refusing fails the first n requests as a refused connection would, before
// anything reaches the server.
type refusing struct {
	mu   sync.Mutex
	n    int
	next http.RoundTripper
}

func (r *refusing) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	refuse := r.n > 0
	r.n--
	r.mu.Unlock()
	if refuse {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	return r.next.RoundTrip(req)
}

func TestRetries(t *testing.T) {
	ctx := t.Context()
	unavailable := connect.NewError(connect.CodeUnavailable, errors.New("down"))
	aborted := connect.NewError(connect.CodeAborted, errors.New("schema changed"))
	aborted.Meta().Set(tupl.ReasonHeader, "schema_changed")
	rel := tupl.User("a").As("owner").On("document", "x")
	owners := tupl.Match("document", "x", "owner")
	type call func(*Client) error
	reads := map[string]call{
		"check":     func(c *Client) error { _, err := c.Check(ctx, aliceEdits); return err },
		"check_all": func(c *Client) error { _, err := c.CheckAll(ctx, aliceEdits); return err },
	}
	writes := map[string]call{
		"touch":  func(c *Client) error { _, err := c.Grant(ctx, rel); return err },
		"delete": func(c *Client) error { _, err := c.Revoke(ctx, rel); return err },
		"create": func(c *Client) error { _, err := c.Write(ctx, tupl.Create(rel)); return err },
		"require": func(c *Client) error {
			_, err := c.Write(ctx, tupl.Touch(rel), tupl.Require(owners))
			return err
		},
		"forbid": func(c *Client) error {
			_, err := c.Write(ctx, tupl.Touch(rel), tupl.Forbid(owners))
			return err
		},
		"ensure": func(c *Client) error {
			_, err := c.Write(ctx, tupl.Delete(rel), tupl.Ensure(owners))
			return err
		},
		"schema": func(c *Client) error { _, err := c.WriteSchema(ctx, "definition user {}"); return err },
	}
	type outcome struct {
		fail     *connect.Error
		fails    int // server failures; -1 for all
		refuse   int // connections refused first
		received int // requests the server got, and for writes applied
		ok       bool
	}
	run := func(t *testing.T, c call, o outcome) {
		f := &fake{fail: o.fail, fails: o.fails, result: tuplv1.Result_RESULT_HAS_PERMISSION}
		url := serve(t, f)
		cl := newTest(url, WithHTTPClient(&http.Client{Transport: &refusing{n: o.refuse, next: http.DefaultTransport}}))
		err := c(cl)
		if (err == nil) != o.ok || f.count() != o.received {
			t.Fatalf("the server got %d requests, error %v; want %d, ok %v", f.count(), err, o.received, o.ok)
		}
	}
	for name, c := range reads {
		t.Run(name+" recovers from unavailable", func(t *testing.T) { run(t, c, outcome{fail: unavailable, fails: 2, received: 3, ok: true}) })
		t.Run(name+" gives up after 3", func(t *testing.T) { run(t, c, outcome{fail: unavailable, fails: -1, received: 3}) })
		t.Run(name+" retries aborted", func(t *testing.T) { run(t, c, outcome{fail: aborted, fails: 1, received: 2, ok: true}) })
		t.Run(name+" retries a refused connection", func(t *testing.T) { run(t, c, outcome{refuse: 2, received: 1, ok: true}) })
		t.Run(name+" doesn't retry permission denied", func(t *testing.T) {
			run(t, c, outcome{fail: connect.NewError(connect.CodePermissionDenied, errors.New("no")), fails: -1, received: 1})
		})
	}
	for name, c := range writes {
		// The server applied the write and the reply was lost: a retry
		// could undo a revoke made in between.
		t.Run(name+" isn't retried after an unknown outcome", func(t *testing.T) { run(t, c, outcome{fail: unavailable, fails: -1, received: 1}) })
		t.Run(name+" is retried when never sent", func(t *testing.T) { run(t, c, outcome{refuse: 2, received: 1, ok: true}) })
		t.Run(name+" is retried after aborted for a schema change", func(t *testing.T) { run(t, c, outcome{fail: aborted, fails: 1, received: 2, ok: true}) })
	}
}

// No retry waits past the caller's deadline. The first wait is uniform up to
// 2s, so about 1 call in 20 sleeps less than the 100ms and tries again with
// almost no time left: then deadline_exceeded is as right as unavailable.
// What matters is the time.
func TestRetryStopsAtDeadline(t *testing.T) {
	f := &fake{fail: connect.NewError(connect.CodeUnavailable, errors.New("down")), fails: -1}
	c := newTest(serve(t, f))
	c.backoff = 2 * time.Second
	// Five calls, as a wait slept anyway shows on most but not all of them.
	for range 5 {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		start := time.Now()
		_, err := c.Check(ctx, aliceEdits)
		cancel()
		if code := tupl.CodeOf(err); (code != tupl.CodeUnavailable && code != tupl.CodeDeadlineExceeded) || time.Since(start) > 200*time.Millisecond {
			t.Fatalf("after %v and %d calls: %v; want unavailable or deadline_exceeded by the 100ms deadline", time.Since(start), f.count(), err)
		}
	}
}

// Every request has a timeout, and the server is told how long is left.
func TestTimeout(t *testing.T) {
	f := &fake{delay: 2 * time.Second, result: tuplv1.Result_RESULT_HAS_PERMISSION}
	c := newTest(serve(t, f), WithTimeout(200*time.Millisecond))
	start := time.Now()
	_, err := c.Check(t.Context(), aliceEdits)
	if !errors.Is(err, context.DeadlineExceeded) || tupl.CodeOf(err) != tupl.CodeDeadlineExceeded || time.Since(start) > time.Second {
		t.Fatalf("after %v: %v; want deadline_exceeded at about 200ms", time.Since(start), err)
	}
	if f.count() != 1 {
		t.Fatalf("%d calls; a deadline isn't retried", f.count())
	}
	f.mu.Lock()
	ms, err := strconv.Atoi(f.headers[0].Get("Connect-Timeout-Ms"))
	f.mu.Unlock()
	if err != nil || ms <= 0 || ms > 200 {
		t.Fatalf("Connect-Timeout-Ms %d (%v); want the remaining time, at most 200", ms, err)
	}
}

// Connect-Timeout-Ms is what is left: a caller's deadline sooner than the
// timeout wins.
func TestTimeoutHeaderIsWhatIsLeft(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	c := newTest(serve(t, f))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if _, err := c.Check(ctx, aliceEdits); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ms, err := strconv.Atoi(f.headers[0].Get("Connect-Timeout-Ms"))
	if err != nil || ms <= 1000 || ms > 2000 {
		t.Fatalf("Connect-Timeout-Ms %d (%v) with 2s left; want at most 2000", ms, err)
	}
}

// A timeout past 10 digits of ms works as a long one, with no header: a
// server refuses a longer one, and connect-go leaves it off.
func TestVeryLongTimeout(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	url := serve(t, f)
	for _, d := range []time.Duration{200 * 24 * time.Hour, time.Duration(math.MaxInt64)} {
		if ok, err := newTest(url, WithTimeout(d)).Check(t.Context(), aliceEdits); !ok || err != nil {
			t.Fatalf("%v: %v, %v", d, ok, err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, h := range f.headers {
		if v := h.Get("Connect-Timeout-Ms"); v != "" {
			t.Errorf("call %d sent Connect-Timeout-Ms %s", i, v)
		}
	}
}

// The default timeout is 10s.
func TestDefaultTimeout(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	c := New(serve(t, f), testKey)
	if _, err := c.Check(t.Context(), aliceEdits); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	ms, err := strconv.Atoi(f.headers[0].Get("Connect-Timeout-Ms"))
	if err != nil || ms <= 9000 || ms > 10000 {
		t.Fatalf("Connect-Timeout-Ms %d (%v); want about 10000", ms, err)
	}
}

func TestUserAgent(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	if _, err := newTest(serve(t, f)).Check(t.Context(), aliceEdits); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.headers[0].Get("User-Agent"); got != "tupl-go/"+Version {
		t.Fatalf("User-Agent %q; want tupl-go/%s", got, Version)
	}
}

// A remote error matches the engine's errors through its reason, and the
// context errors through its code.
func TestErrorIs(t *testing.T) {
	ce := connect.NewError(connect.CodeFailedPrecondition, errors.New("no schema"))
	ce.Meta().Set(tupl.ReasonHeader, "no_schema")
	ce.Meta().Set(tupl.RequestIDHeader, "R1")
	f := &fake{fail: ce, fails: -1}
	_, err := newTest(serve(t, f)).Check(t.Context(), aliceEdits)
	if !errors.Is(err, tupl.ErrNoSchema) || errors.Is(err, tupl.ErrOrphans) || tupl.ReasonOf(err) != "no_schema" {
		t.Fatalf("%v: should match ErrNoSchema only", err)
	}
	if !strings.Contains(err.Error(), "R1") {
		t.Fatalf("%v: no request id", err)
	}
	f.mu.Lock()
	f.fail = connect.NewError(connect.CodeCanceled, errors.New("canceled"))
	f.mu.Unlock()
	_, err = newTest(serve(t, f)).Check(t.Context(), aliceEdits)
	if !errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, tupl.ErrNoSchema) {
		t.Fatalf("%v: should match context.Canceled only", err)
	}
}

// A check carries another system's decision only when it was given one.
func TestLegacyDecisionIsSent(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	c := newTest(serve(t, f))
	ctx := t.Context()
	if _, err := c.Check(ctx, aliceEdits.ComparedWith(false)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.Explain(ctx, aliceEdits.ComparedWith(true)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CheckAll(ctx, aliceEdits.ComparedWith(true), aliceEdits); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Check(ctx, aliceEdits); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.legacy, " "); got != "false true true - -" {
		t.Fatalf("legacy decisions sent: %s, want false true true - -", got)
	}
}

// A reply with fewer results than checks is an error, never a short list.
func TestCheckAllCountsResults(t *testing.T) {
	c := newTest(serve(t, &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION, short: 1}))
	oks, err := c.CheckAll(t.Context(), aliceEdits, aliceEdits)
	if err == nil || oks != nil {
		t.Fatalf("2 checks, 1 result: %v, %v; want an error", oks, err)
	}
}

// replies is one canned HTTP reply for every request, counting them.
type replies struct {
	mu      sync.Mutex
	sends   int
	status  int
	headers map[string]string
	body    string
}

func (r *replies) RoundTrip(req *http.Request) (*http.Response, error) {
	_, _ = io.Copy(io.Discard, req.Body)
	r.mu.Lock()
	r.sends++
	r.mu.Unlock()
	h := http.Header{}
	for k, v := range r.headers {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: r.status, Header: h, Body: io.NopCloser(strings.NewReader(r.body)), Request: req}, nil
}

// The replies every SDK must read the same way (sdk/conformance/http-errors.json):
// the code, the reason, and how often a write and a read are sent.
func TestHTTPErrors(t *testing.T) {
	b, err := os.ReadFile("../sdk/conformance/http-errors.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Replies []struct {
			Name       string            `json:"name"`
			Status     int               `json:"status"`
			Headers    map[string]string `json:"headers"`
			Body       string            `json:"body"`
			Code       string            `json:"code"`
			Reason     string            `json:"reason"`
			WriteSends int               `json:"write_sends"`
			ReadSends  int               `json:"read_sends"`
		} `json:"replies"`
	}
	if err := json.Unmarshal(b, &table); err != nil || len(table.Replies) == 0 {
		t.Fatalf("%d replies: %v", len(table.Replies), err)
	}
	for _, r := range table.Replies {
		t.Run(r.Name, func(t *testing.T) {
			for _, c := range []struct {
				what  string
				sends int
				call  func(*Client) error
			}{
				{"a write", r.WriteSends, func(c *Client) error {
					_, err := c.Grant(t.Context(), tupl.User("a").As("owner").On("document", "x"))
					return err
				}},
				{"a read", r.ReadSends, func(c *Client) error { _, err := c.Check(t.Context(), aliceEdits); return err }},
			} {
				rt := &replies{status: r.Status, headers: r.Headers, body: r.Body}
				err := c.call(newTest("http://tupl.test", WithHTTPClient(&http.Client{Transport: rt})))
				if string(tupl.CodeOf(err)) != r.Code || tupl.ReasonOf(err) != r.Reason || rt.sends != c.sends {
					t.Errorf("%s: %d sends, %v (reason %q); want %d sends, code %s, reason %q",
						c.what, rt.sends, err, tupl.ReasonOf(err), c.sends, r.Code, r.Reason)
				}
			}
		})
	}
}

// The replies every SDK must deny (sdk/conformance/deny.json): a check
// returns false or fails, and is never allowed.
func TestSharedDenials(t *testing.T) {
	b, err := os.ReadFile("../sdk/conformance/deny.json")
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Replies []struct {
			Name string `json:"name"`
			Body string `json:"body"`
		} `json:"replies"`
	}
	if err := json.Unmarshal(b, &table); err != nil || len(table.Replies) < 10 {
		t.Fatalf("%d replies: %v", len(table.Replies), err)
	}
	for _, r := range table.Replies {
		rt := &replies{status: 200, headers: map[string]string{"Content-Type": "application/json"}, body: r.Body}
		if ok, err := newTest("http://tupl.test", WithHTTPClient(&http.Client{Transport: rt})).Check(t.Context(), aliceEdits); ok {
			t.Errorf("%s: allowed (%v)", r.Name, err)
		}
	}
}

// The retry rule against real sockets, so a change in how the standard
// library reports connection errors can't flip writes to always or never
// retried.
func TestRetriesOnRealSockets(t *testing.T) {
	ctx := t.Context()
	grant := func(c *Client) error {
		_, err := c.Grant(ctx, tupl.User("a").As("owner").On("document", "x"))
		return err
	}
	check := func(c *Client) error { _, err := c.Check(ctx, aliceEdits); return err }

	t.Run("a closed port: a write is dialled 3 times", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := l.Addr().String()
		_ = l.Close()
		var mu sync.Mutex
		dials := 0
		tr := &http.Transport{DialContext: func(ctx context.Context, network, a string) (net.Conn, error) {
			mu.Lock()
			dials++
			mu.Unlock()
			return (&net.Dialer{}).DialContext(ctx, network, a)
		}}
		err = grant(newTest("http://"+addr, WithHTTPClient(&http.Client{Transport: tr})))
		if tupl.CodeOf(err) != tupl.CodeUnavailable || dials != 3 {
			t.Fatalf("%d dials, %v; want 3 and unavailable", dials, err)
		}
	})

	// serveRaw accepts connections, reads each request, then does what
	// answer says with the connection, and counts the requests.
	serveRaw := func(t *testing.T, answer func(net.Conn)) (string, func() int) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		var mu sync.Mutex
		requests := 0
		go func() {
			for {
				conn, err := l.Accept()
				if err != nil {
					return
				}
				go func() {
					defer func() { _ = conn.Close() }()
					req, err := http.ReadRequest(bufio.NewReader(conn))
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, req.Body)
					mu.Lock()
					requests++
					mu.Unlock()
					answer(conn)
				}()
			}
		}()
		return "http://" + l.Addr().String(), func() int {
			mu.Lock()
			defer mu.Unlock()
			return requests
		}
	}

	t.Run("a server that reads the request and hangs up", func(t *testing.T) {
		url, requests := serveRaw(t, func(net.Conn) {})
		if err := grant(newTest(url)); tupl.CodeOf(err) != tupl.CodeUnavailable || requests() != 1 {
			t.Fatalf("write: %d requests, %v; want 1 and unavailable", requests(), err)
		}
		url, requests = serveRaw(t, func(net.Conn) {})
		if err := check(newTest(url)); tupl.CodeOf(err) != tupl.CodeUnavailable || requests() != 3 {
			t.Fatalf("read: %d requests, %v; want 3 and unavailable", requests(), err)
		}
	})

	// The timeout bounds the whole call, not each read: a reply that keeps
	// coming, a byte at a time, still ends at the deadline.
	drip := func(head, tail string) func(net.Conn) {
		return func(c net.Conn) {
			_, _ = io.WriteString(c, head)
			for i := range len(tail) {
				time.Sleep(200 * time.Millisecond)
				if _, err := io.WriteString(c, tail[i:i+1]); err != nil {
					return
				}
			}
		}
	}
	for name, answer := range map[string]func(net.Conn){
		"the body":    drip("HTTP/1.1 200 OK\r\nContent-Type: application/proto\r\nContent-Length: 20\r\n\r\n", strings.Repeat("\x00", 20)),
		"the headers": drip("HTTP/1.1 200 OK\r\n", "Content-Type: application/proto\r\nContent-Length: 0\r\n\r\n"),
	} {
		t.Run("a reply that drips "+name, func(t *testing.T) {
			url, _ := serveRaw(t, answer)
			start := time.Now()
			_, err := New(url, testKey, WithTimeout(500*time.Millisecond)).Check(ctx, aliceEdits)
			if took := time.Since(start); tupl.CodeOf(err) != tupl.CodeDeadlineExceeded || took > 800*time.Millisecond {
				t.Fatalf("%v after %v; want deadline_exceeded at the 500ms timeout", err, took)
			}
		})
	}

	// A connect slower than the timeout: the call ends at the deadline, and
	// the request isn't sent later, when the caller has been told it failed.
	t.Run("a dial slower than the timeout sends nothing", func(t *testing.T) {
		url, requests := serveRaw(t, func(c net.Conn) {
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: application/proto\r\nContent-Length: 0\r\n\r\n")
		})
		tr := &http.Transport{DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			time.Sleep(800 * time.Millisecond) // and pays no attention to the context
			return net.Dial(network, addr)
		}}
		start := time.Now()
		_, err := New(url, testKey, WithTimeout(500*time.Millisecond), WithHTTPClient(&http.Client{Transport: tr})).Revoke(ctx, tupl.User("a").As("owner").On("document", "x"))
		if took := time.Since(start); tupl.CodeOf(err) != tupl.CodeDeadlineExceeded || took > 800*time.Millisecond {
			t.Fatalf("%v after %v; want deadline_exceeded at the 500ms timeout", err, took)
		}
		time.Sleep(time.Second)
		if n := requests(); n != 0 {
			t.Fatalf("the revoke was sent after its deadline (%d requests)", n)
		}
	})

	t.Run("a reply cut off after its headers", func(t *testing.T) {
		cut := func(c net.Conn) {
			_, _ = io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: application/proto\r\nContent-Length: 100\r\n\r\n\x0a\x05")
		}
		url, requests := serveRaw(t, cut)
		if err := grant(newTest(url)); tupl.CodeOf(err) != tupl.CodeUnavailable || requests() != 1 {
			t.Fatalf("write: %d requests, %v; want 1 and unavailable", requests(), err)
		}
		url, requests = serveRaw(t, cut)
		if err := check(newTest(url)); tupl.CodeOf(err) != tupl.CodeUnavailable || requests() != 3 {
			t.Fatalf("read: %d requests, %v; want 3 and unavailable", requests(), err)
		}
	})
}

// A paged read ends after an error, so a loop that logs errors and goes on
// doesn't send the same page forever.
func TestPagesEndAfterAnError(t *testing.T) {
	f := &fake{fail: connect.NewError(connect.CodePermissionDenied, errors.New("no")), fails: -1}
	c := newTest(serve(t, f))
	n := 0
	for _, err := range c.Read(t.Context(), tupl.Match("document", "", "")) {
		if err == nil {
			t.Fatal("a read that should fail yielded a relationship")
		}
		if n++; n > 5 {
			break
		}
	}
	if n != 1 || f.count() != 1 {
		t.Fatalf("%d yields and %d requests; want one of each", n, f.count())
	}
}

// A key holding both ends of the range, 0x21 and 0x7E, is sent as it is.
func TestKeyEdges(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	if ok, err := New(serve(t, f), "tupl_!x~").Check(t.Context(), aliceEdits); !ok || err != nil {
		t.Fatalf("%v, %v", ok, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if got := f.headers[0].Get("Authorization"); got != "Bearer tupl_!x~" {
		t.Fatalf("Authorization: %q", got)
	}
}

// A server that answers with the cursor it was sent would page forever: the
// read ends with internal. An empty page with a new cursor goes on.
func TestRepeatedCursorEndsTheRead(t *testing.T) {
	f := &fake{pages: func(cursor string) ([]string, string) {
		switch cursor {
		case "":
			return nil, "a"
		case "a":
			return []string{"x"}, "b"
		default:
			return []string{"y"}, "b"
		}
	}}
	c := newTest(serve(t, f))
	var got []string
	var errs []error
	for id, err := range c.Lookup(t.Context(), tupl.User("alice").Can("view").All("document")) {
		if err != nil {
			errs = append(errs, err)
		} else {
			got = append(got, id)
		}
		if len(got)+len(errs) > 10 {
			break
		}
	}
	if strings.Join(got, ",") != "x,y" || len(errs) != 1 || tupl.CodeOf(errs[0]) != tupl.CodeInternal || f.count() != 3 {
		t.Fatalf("got %v and %v after %d requests; want x, y, then one internal, after 3", got, errs, f.count())
	}
}

// A bad URL is the caller's mistake: every call fails with invalid_argument,
// and none is retried. (New has no error to return.)
func TestBadURLs(t *testing.T) {
	for _, url := range []string{"localhost:8080", "not a url", "ftp://x", "", "http://", "http://127.0.0.1:1?x=1", "http://127.0.0.1:1#a", "http://127.0.0.1:1/p?",
		"http://zuser:zpass-123@127.0.0.1:1", "http://zuser@127.0.0.1:1", "http://@127.0.0.1:1", "HTTPS://zuser:zpass-123@127.0.0.1:1/p?x"} {
		start := time.Now()
		c := New(url, testKey)
		_, err := c.Check(t.Context(), aliceEdits)
		if tupl.CodeOf(err) != tupl.CodeInvalidArgument || tupl.ReasonOf(err) != "invalid" || time.Since(start) > 50*time.Millisecond {
			t.Errorf("%q: %v after %v; want invalid_argument at once", url, err, time.Since(start))
		}
		// A user or password in the URL is shown nowhere.
		for _, p := range []string{err.Error(), fmt.Sprintf("%+v %#v", err, err), fmt.Sprintf("%v %+v %#v", c, c, *c)} {
			if strings.Contains(p, "zuser") || strings.Contains(p, "zpass") {
				t.Errorf("%q: the credentials are printed: %s", url, p)
			}
		}
	}
	// An @ in the path isn't a user.
	if c := New("http://127.0.0.1:1/at@path", testKey); c.bad != nil {
		t.Errorf("an @ in the path: %v", c.bad)
	}
}

// Schemes are case-insensitive, and a path prefix is fine.
func TestURLForms(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	url := serve(t, f)
	for _, u := range []string{strings.Replace(url, "http://", "HTTP://", 1), url + "/"} {
		if ok, err := New(u, testKey).Check(t.Context(), aliceEdits); !ok || err != nil {
			t.Errorf("%s: %v, %v", u, ok, err)
		}
	}
	// A trailing slash is trimmed, not doubled before the path.
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.paths) != 2 || f.paths[1] != "/tupl.v1.PermissionsService/Check" {
		t.Fatalf("paths %q; want /tupl.v1.PermissionsService/Check", f.paths)
	}
}

// A key with a control character, as a key read from a file may end in a
// newline, is refused, and nothing shows any part of it.
func TestBadKeys(t *testing.T) {
	f := &fake{result: tuplv1.Result_RESULT_HAS_PERMISSION}
	url := serve(t, f)
	for _, key := range []string{"sekrit\nkey-456", "sekrit\rkey-456", "sekrit\x00key-456", "sekritkey-456\n", "sekrit\tkey-456", "sekrit key-456", "sekrit€key-456", "sekritékey-456", "sekrit\x7fkey-456"} {
		c := New(url, key)
		_, err := c.Check(t.Context(), aliceEdits)
		if tupl.CodeOf(err) != tupl.CodeInvalidArgument || tupl.ReasonOf(err) != "invalid" {
			t.Fatalf("%q: %v", key, err)
		}
		for _, p := range []string{err.Error(), fmt.Sprintf("%+v %#v", err, err), fmt.Sprintf("%v %+v %#v", c, c, *c)} {
			if strings.Contains(p, "sekrit") || strings.Contains(p, "key-456") {
				t.Errorf("part of the key is printed: %s", p)
			}
		}
	}
	if f.count() != 0 {
		t.Fatalf("%d requests; a bad key sends nothing", f.count())
	}
}
