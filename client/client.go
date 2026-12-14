// Package client talks to a zbar server. A *Client implements zbar.API, the
// same interface as the embedded *zbar.Engine:
//
//	c := client.New("http://localhost:8080", os.Getenv("ZBAR_KEY"))
//	tok, err := c.Grant(ctx, zbar.User("alice").As("editor").On("document", "readme"))
//	ok, err := c.Using(zbar.AtLeast(tok)).Check(ctx, zbar.User("alice").Can("edit").On("document", "readme"))
//
// A check is allowed only when the server answers RESULT_HAS_PERMISSION;
// any other answer, an unknown one included, is a denial.
//
// Every request has a timeout (10s by default, for each page of an
// iterator), and the server is told the remaining time so it stops work when
// the caller gives up. Reads (checks, reads, lookups, expand, schema reads)
// are retried on unavailable and aborted. Writes are retried only when
// nothing was written: the server answered aborted because the schema
// changed, or the connection was never made. An unavailable after a write was sent is an unknown outcome,
// and is returned: a retry could undo a revoke made in between. At most 3
// attempts, with jittered backoff, never past the caller's deadline.
//
// The key never appears in the client's printed form or in its errors.
package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"math/rand/v2"
	"net"
	"net/http"
	neturl "net/url"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
	zbarv1 "github.com/chandanpasunoori/zbar/gen/zbar/v1"
	"github.com/chandanpasunoori/zbar/gen/zbar/v1/zbarv1connect"
)

// Version is the client's version, sent in its User-Agent.
const Version = "0.0.0"

const userAgent = "zbar-go/" + Version

// Client is a connection to a zbar server. It is safe for concurrent use.
type Client struct {
	server   string
	auth     func(http.Header) // holds the key: fmt can't see into a closure
	timeout  time.Duration
	pageSize int
	cons     zbar.Consistency
	http     connect.HTTPClient
	backoff  time.Duration // the first retry's maximum wait
	// bad is why url is unusable, returned by every call: New has no error.
	bad error

	perms   zbarv1connect.PermissionsServiceClient
	rels    zbarv1connect.RelationshipsServiceClient
	schemas zbarv1connect.SchemaServiceClient
}

var _ zbar.API = (*Client)(nil)

// Option configures a Client.
type Option func(*Client)

// WithTimeout sets the timeout of each request. Default 10s.
func WithTimeout(d time.Duration) Option { return func(c *Client) { c.timeout = d } }

// WithPageSize sets how many results each page of Read and the lookups
// asks for. Default: the server's maximum.
func WithPageSize(n int) Option { return func(c *Client) { c.pageSize = n } }

// WithHTTPClient sets the HTTP client requests go through.
func WithHTTPClient(h connect.HTTPClient) Option { return func(c *Client) { c.http = h } }

// New returns a client of the server at url, authenticating with key.
func New(url, key string, opts ...Option) *Client {
	c := &Client{server: url, timeout: 10 * time.Second, http: &http.Client{}, backoff: 100 * time.Millisecond}
	c.auth = func(h http.Header) {
		if key != "" {
			h.Set("Authorization", "Bearer "+key)
		}
	}
	for _, o := range opts {
		o(c)
	}
	// A bad URL or key is the caller's mistake, not a server that's down:
	// every call fails with invalid_argument, and none is retried. A path
	// prefix is fine; a query or a fragment would end up before the path,
	// and a user or password would stand in for the key.
	if u, err := neturl.Parse(url); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.ContainsAny(url, "?#") || hasCredentials(url) {
		c.bad = &zbar.Error{Code: zbar.CodeInvalidArgument, Message: urlMessage, Reason: "invalid"}
		c.server = "[a bad URL]"
	} else if badKey(key) {
		c.bad = &zbar.Error{Code: zbar.CodeInvalidArgument, Message: keyMessage, Reason: "invalid"}
	}
	headers := connect.WithInterceptors(connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("User-Agent", userAgent)
			c.auth(req.Header())
			return next(ctx, req)
		}
	}))
	c.perms = zbarv1connect.NewPermissionsServiceClient(c.http, url, headers)
	c.rels = zbarv1connect.NewRelationshipsServiceClient(c.http, url, headers)
	c.schemas = zbarv1connect.NewSchemaServiceClient(c.http, url, headers)
	return c
}

// Format prints the client without its key, in every verb.
func (c Client) Format(f fmt.State, _ rune) {
	_, _ = fmt.Fprintf(f, "client.Client{server: %q, key: [redacted]}", c.server)
}

// urlMessage never shows the URL, which may hold a password.
const urlMessage = "the URL must be http:// or https:// with a host, and no user, password, query or fragment"

// hasCredentials reports whether the URL has a user or a password: an @
// between :// and the path.
func hasCredentials(url string) bool {
	_, rest, _ := strings.Cut(url, "://")
	authority, _, _ := strings.Cut(rest, "/")
	return strings.Contains(authority, "@")
}

// keyMessage never shows the key, nor where in it the bad character was.
const keyMessage = "the key must be visible ASCII, with no space or control character; a key read from a file may end in a newline"

// badKey reports whether key holds anything but visible ASCII (0x21-0x7E),
// the only characters the server puts in a key. A control character would
// inject a header where a header could carry it.
func badKey(key string) bool {
	return strings.ContainsFunc(key, func(r rune) bool { return r < 0x21 || r > 0x7e })
}

// Using returns a view of the client whose reads have consistency c.
func (c *Client) Using(cons zbar.Consistency) zbar.API {
	v := *c
	v.cons = cons
	return &v
}

const attempts = 3

// call is the kind of a request, for retries.
type call int

const (
	read  call = iota // retried on unavailable and aborted
	write             // retried only when nothing was written
)

// retryable reports whether a failed request may be sent again.
func retryable(k call, err error, e *zbar.Error) bool {
	switch {
	case e.Code == zbar.CodeAborted:
		// A read can always be sent again. A write only when the server
		// says why it aborted: the schema changed, so it committed nothing.
		// An aborted from anywhere else says nothing about what was written.
		return k == read || e.Reason == "schema_changed"
	case e.Code != zbar.CodeUnavailable:
		return false
	case k == read:
		return true
	}
	// A write that never reached the server, and only that, wrote nothing.
	op, ok := errors.AsType[*net.OpError](err)
	return ok && op.Op == "dial"
}

// do runs one request under the client's timeout, retrying it when the
// error and the kind of request allow.
func (c *Client) do(ctx context.Context, kind call, send func(context.Context) error) error {
	if c.bad != nil {
		return c.bad
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	for attempt := 1; ; attempt++ {
		err := send(ctx)
		if err == nil {
			return nil
		}
		e := toError(err)
		if attempt == attempts || !retryable(kind, err, e) {
			return e
		}
		// Full jitter: a random wait up to base*2^(attempt-1), capped at 2s.
		// The caller's deadline ends the wait.
		wait := time.Duration(rand.Int64N(int64(min(c.backoff<<(attempt-1), 2*time.Second)) + 1))
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return e
		case <-t.C:
		}
	}
}

// toError turns what connect returns into a *zbar.Error.
func toError(err error) *zbar.Error {
	ce, ok := errors.AsType[*connect.Error](err)
	if !ok {
		return &zbar.Error{Code: zbar.CodeUnknown, Message: err.Error()}
	}
	code := zbar.Code(ce.Code().String())
	// A reply cut off partway is the network failing, as a reset connection
	// is: unavailable, so a read is retried and a write isn't.
	if code == zbar.CodeUnknown && errors.Is(err, io.ErrUnexpectedEOF) {
		code = zbar.CodeUnavailable
	}
	return &zbar.Error{
		Code: code, Message: ce.Message(),
		Reason: ce.Meta().Get(zbar.ReasonHeader), RequestID: ce.Meta().Get(zbar.RequestIDHeader),
	}
}

// allowed is the deny-unless-explicit rule: only RESULT_HAS_PERMISSION
// allows. The message's allowed field is never read.
func allowed(r zbarv1.Result) bool { return r == zbarv1.Result_RESULT_HAS_PERMISSION }

func (c *Client) checkPB(r zbar.CheckRequest, explain bool) *zbarv1.CheckRequest {
	return &zbarv1.CheckRequest{
		Consistency: consistencyPB(c.cons), Resource: objectPB(r.Resource), Permission: r.Permission,
		Subject: subjectPB(r.Subject), Explain: explain, LegacyAllowed: r.Legacy,
	}
}

// Check reports whether the request is allowed. On any error it returns
// false.
func (c *Client) Check(ctx context.Context, r zbar.CheckRequest) (bool, error) {
	var resp *connect.Response[zbarv1.CheckResponse]
	err := c.do(ctx, read, func(ctx context.Context) (err error) {
		resp, err = c.perms.Check(ctx, connect.NewRequest(c.checkPB(r, false)))
		return err
	})
	if err != nil {
		return false, err
	}
	return allowed(resp.Msg.GetResult()), nil
}

// Explain answers a request and says why.
func (c *Client) Explain(ctx context.Context, r zbar.CheckRequest) (bool, *zbar.Explanation, error) {
	var resp *connect.Response[zbarv1.CheckResponse]
	err := c.do(ctx, read, func(ctx context.Context) (err error) {
		resp, err = c.perms.Check(ctx, connect.NewRequest(c.checkPB(r, true)))
		return err
	})
	if err != nil {
		return false, nil, err
	}
	return allowed(resp.Msg.GetResult()), explanationIn(resp.Msg.GetExplanation()), nil
}

// CheckAll answers several requests at one revision. It fails if any
// request fails.
func (c *Client) CheckAll(ctx context.Context, cs ...zbar.CheckRequest) ([]bool, error) {
	m := &zbarv1.BulkCheckRequest{Consistency: consistencyPB(c.cons)}
	for _, r := range cs {
		m.Items = append(m.Items, &zbarv1.BulkCheckItem{Resource: objectPB(r.Resource), Permission: r.Permission, Subject: subjectPB(r.Subject), LegacyAllowed: r.Legacy})
	}
	var resp *connect.Response[zbarv1.BulkCheckResponse]
	err := c.do(ctx, read, func(ctx context.Context) (err error) {
		resp, err = c.perms.BulkCheck(ctx, connect.NewRequest(m))
		return err
	})
	if err != nil {
		return nil, err
	}
	results := resp.Msg.GetResults()
	if len(results) != len(cs) {
		return nil, &zbar.Error{Code: zbar.CodeInternal, Message: fmt.Sprintf("the server answered %d of %d checks", len(results), len(cs))}
	}
	out := make([]bool, len(cs))
	for i, r := range results {
		if e := r.GetError(); e != nil {
			return nil, &zbar.Error{Code: zbar.Code(e.GetCode()), Message: fmt.Sprintf("check %d: %s", i, e.GetMessage()), Reason: e.GetReason()}
		}
		out[i] = allowed(r.GetResult())
	}
	return out, nil
}

// Grant writes relationships, leaving existing ones in place.
func (c *Client) Grant(ctx context.Context, rels ...zbar.Relationship) (zbar.Token, error) {
	return c.Write(ctx, zbar.Touch(rels...))
}

// Revoke deletes relationships; missing ones are ignored.
func (c *Client) Revoke(ctx context.Context, rels ...zbar.Relationship) (zbar.Token, error) {
	return c.Write(ctx, zbar.Delete(rels...))
}

// Write applies updates and conditions atomically and returns the write's
// token.
func (c *Client) Write(ctx context.Context, ops ...zbar.WriteOp) (zbar.Token, error) {
	req := zbar.WriteRequestOf(ops...)
	m := &zbarv1.WriteRelationshipsRequest{Preconditions: conditionsPB(req.Preconditions), Postconditions: conditionsPB(req.Postconditions)}
	for _, u := range req.Updates {
		op := zbarv1.Update_OP_TOUCH
		switch u.Op {
		case datastore.Create:
			op = zbarv1.Update_OP_CREATE
		case datastore.Delete:
			op = zbarv1.Update_OP_DELETE
		}
		m.Updates = append(m.Updates, &zbarv1.Update{Op: op, Relationship: relationshipPB(u.Rel)})
	}
	var resp *connect.Response[zbarv1.WriteRelationshipsResponse]
	err := c.do(ctx, write, func(ctx context.Context) (err error) {
		resp, err = c.rels.WriteRelationships(ctx, connect.NewRequest(m))
		return err
	})
	if err != nil {
		return "", err
	}
	return zbar.Token(resp.Msg.GetWrittenAt()), nil
}

// pages yields the items of a paged call: get fetches the page after a
// cursor and returns its items and the next cursor.
func pages[T any](ctx context.Context, c *Client, get func(ctx context.Context, cursor string) ([]T, string, error)) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		cursor := ""
		for {
			var items []T
			var next string
			err := c.do(ctx, read, func(ctx context.Context) (err error) {
				items, next, err = get(ctx, cursor)
				return err
			})
			if err != nil {
				yield(zero, err)
				return
			}
			for _, it := range items {
				if !yield(it, nil) {
					return
				}
			}
			if next == "" {
				return
			}
			// A server that answers with the cursor it was sent would make
			// this page forever. Ours always moves it: it encodes the last key.
			if next == cursor {
				yield(zero, &zbar.Error{Code: zbar.CodeInternal, Message: repeatedCursor})
				return
			}
			cursor = next
		}
	}
}

const repeatedCursor = "the server answered with the cursor it was sent, so the read would never end"

// Read yields the relationships that match f, in key order.
func (c *Client) Read(ctx context.Context, f zbar.Filter) iter.Seq2[zbar.Relationship, error] {
	return pages(ctx, c, func(ctx context.Context, cursor string) ([]zbar.Relationship, string, error) {
		resp, err := c.rels.ReadRelationships(ctx, connect.NewRequest(&zbarv1.ReadRelationshipsRequest{
			Consistency: consistencyPB(c.cons), Filter: filterPB(f), Limit: int32(c.pageSize), Cursor: cursor,
		}))
		if err != nil {
			return nil, "", err
		}
		out := make([]zbar.Relationship, len(resp.Msg.GetRelationships()))
		for i, r := range resp.Msg.GetRelationships() {
			out[i] = relationshipIn(r)
		}
		return out, resp.Msg.GetNextCursor(), nil
	})
}

// Lookup yields the ids of the resources the request's subject has the
// permission on, in id order.
func (c *Client) Lookup(ctx context.Context, l zbar.LookupRequest) iter.Seq2[string, error] {
	return pages(ctx, c, func(ctx context.Context, cursor string) ([]string, string, error) {
		resp, err := c.perms.LookupResources(ctx, connect.NewRequest(&zbarv1.LookupResourcesRequest{
			Consistency: consistencyPB(c.cons), ResourceType: l.ResourceType, Permission: l.Permission,
			Subject: subjectPB(l.Subject), Limit: int32(c.pageSize), Cursor: cursor,
		}))
		if err != nil {
			return nil, "", err
		}
		return resp.Msg.GetResourceIds(), resp.Msg.GetNextCursor(), nil
	})
}

// LookupSubjects yields the subjects of the request's type that have the
// permission on its resource, in id order. A last subject with id * means
// every other subject of the type has it too.
func (c *Client) LookupSubjects(ctx context.Context, l zbar.SubjectsRequest) iter.Seq2[zbar.Subject, error] {
	return pages(ctx, c, func(ctx context.Context, cursor string) ([]zbar.Subject, string, error) {
		resp, err := c.perms.LookupSubjects(ctx, connect.NewRequest(&zbarv1.LookupSubjectsRequest{
			Consistency: consistencyPB(c.cons), Resource: objectPB(l.Resource), Permission: l.Permission,
			SubjectType: l.SubjectType, Limit: int32(c.pageSize), Cursor: cursor,
		}))
		if err != nil {
			return nil, "", err
		}
		var out []zbar.Subject
		for _, id := range resp.Msg.GetSubjectIds() {
			out = append(out, zbar.Object(l.SubjectType, id))
		}
		next := resp.Msg.GetNextCursor()
		if next == "" && resp.Msg.GetEveryoneElse() {
			out = append(out, zbar.Everyone(l.SubjectType))
		}
		return out, next, nil
	})
}

// Expand returns the tree of a relation or permission on an object.
func (c *Client) Expand(ctx context.Context, typ, id, rel string) (*zbar.Tree, error) {
	var resp *connect.Response[zbarv1.ExpandResponse]
	err := c.do(ctx, read, func(ctx context.Context) (err error) {
		resp, err = c.perms.Expand(ctx, connect.NewRequest(&zbarv1.ExpandRequest{
			Consistency: consistencyPB(c.cons), Resource: &zbarv1.ObjectRef{Type: typ, Id: id}, Relation: rel,
		}))
		return err
	})
	if err != nil {
		return nil, err
	}
	return treeIn(resp.Msg.GetTree()), nil
}

// Export calls fn with every relationship at one revision, the view's, and
// returns that revision's token, or "" when there are no relationships. It
// needs a read key. It isn't retried, and only ctx bounds it, as an export
// of a large store takes a while.
func (c *Client) Export(ctx context.Context, fn func(zbar.Relationship) error) (zbar.Token, error) {
	if c.bad != nil {
		return "", c.bad
	}
	stream, err := c.rels.ExportRelationships(ctx, connect.NewRequest(&zbarv1.ExportRelationshipsRequest{Consistency: consistencyPB(c.cons)}))
	if err != nil {
		return "", toError(err)
	}
	defer func() { _ = stream.Close() }()
	var tok zbar.Token
	for stream.Receive() {
		m := stream.Msg()
		tok = zbar.Token(m.GetReadAt())
		for _, r := range m.GetRelationships() {
			if err := fn(relationshipIn(r)); err != nil {
				return "", err
			}
		}
	}
	if err := stream.Err(); err != nil {
		return "", toError(err)
	}
	return tok, nil
}

// ReadSchema returns the schema's text and the token it was read at.
func (c *Client) ReadSchema(ctx context.Context) (string, zbar.Token, error) {
	var resp *connect.Response[zbarv1.ReadSchemaResponse]
	err := c.do(ctx, read, func(ctx context.Context) (err error) {
		resp, err = c.schemas.ReadSchema(ctx, connect.NewRequest(&zbarv1.ReadSchemaRequest{Consistency: consistencyPB(c.cons)}))
		return err
	})
	if err != nil {
		return "", "", err
	}
	return resp.Msg.GetSchema(), zbar.Token(resp.Msg.GetReadAt()), nil
}

// WriteSchema stores a new schema; see zbar.Engine.WriteSchema. The
// result's Revision is 0: a server reports only the Token.
func (c *Client) WriteSchema(ctx context.Context, text string, opts ...zbar.SchemaOption) (*zbar.SchemaResult, error) {
	o := zbar.SchemaOptionsOf(opts...)
	var resp *connect.Response[zbarv1.WriteSchemaResponse]
	err := c.do(ctx, write, func(ctx context.Context) (err error) {
		resp, err = c.schemas.WriteSchema(ctx, connect.NewRequest(&zbarv1.WriteSchemaRequest{Schema: text, Force: o.Force, DryRun: o.DryRun}))
		return err
	})
	if err != nil {
		return nil, err
	}
	res := &zbar.SchemaResult{Token: zbar.Token(resp.Msg.GetWrittenAt()), Warnings: resp.Msg.GetWarnings()}
	for _, g := range resp.Msg.GetOrphans() {
		o := zbar.Orphans{Reason: g.GetReason(), Filter: filterIn(g.GetFilter()), Count: int(g.GetCount())}
		for _, r := range g.GetSample() {
			o.Sample = append(o.Sample, relationshipIn(r))
		}
		res.Orphans = append(res.Orphans, o)
	}
	return res, nil
}
