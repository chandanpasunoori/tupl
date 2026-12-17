package server

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/schema"
	"github.com/chandanpasunoori/tupl/tuple"
)

func limitErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errLimit, fmt.Sprintf(format, args...))
}

// needScope refuses a call whose key lacks scope, for options that reveal
// more than the procedure's own scope allows.
func needScope(ctx context.Context, scope Scope, what string) error {
	if k := keyOf(ctx); k != nil && k.Scope < scope {
		return connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("key %q has scope %s; %s needs %s", k.Name, k.Scope, what, scope))
	}
	return nil
}

type permissions struct{ s *Server }

func (p *permissions) Check(ctx context.Context, req *connect.Request[tuplv1.CheckRequest]) (*connect.Response[tuplv1.CheckResponse], error) {
	s, m := p.s, req.Msg
	if m.GetExplain() {
		// An explanation shows stored relationships, not just yes or no.
		if err := needScope(ctx, ScopeRead, "explain"); err != nil {
			return nil, err
		}
	}
	start := time.Now()
	rev, err := s.resolve(ctx, m.GetConsistency())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	cctx, err := contextIn(m.GetContext())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	er := eval.Request{Resource: objectIn(m.GetResource()), Permission: m.GetPermission(), Subject: subjectIn(m.GetSubject()), Context: cctx}
	d, exp, cached, err := s.check(ctx, rev, er, m.GetExplain())
	allowed := d.Result == eval.Allowed
	s.observe(ctx, start, rev, er, allowed, cached, err, m.LegacyAllowed)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.CheckResponse{
		Result: decisionOut(d), Allowed: allowed, CheckedAt: s.tokens.encode(rev), Explanation: explanationOut(exp), MissingContext: d.Missing,
	}), nil
}

// check answers one request at rev, from the cache when it can. The cache
// keeps only answers that read no caveat: those hold whatever the request's
// context, so its key leaves the context out.
func (s *Server) check(ctx context.Context, rev datastore.Revision, er eval.Request, explain bool) (d eval.Decision, exp *eval.Explanation, cached bool, err error) {
	if !explain {
		if d, ok := s.cached(rev, er, tupl.NowOf(ctx)); ok {
			return d, nil, true, nil
		}
	}
	return s.evaluate(ctx, rev, er, explain, nil)
}

// cached answers er from the check cache, if it holds it.
func (s *Server) cached(rev datastore.Revision, er eval.Request, now time.Time) (eval.Decision, bool) {
	a, ok := s.cache.get(rev, er.String(), now)
	if !ok {
		s.metrics.cacheRequests.WithLabelValues("miss").Inc()
		return eval.Decision{Result: eval.Denied}, false
	}
	s.metrics.cacheRequests.WithLabelValues("hit").Inc()
	if a {
		return eval.Decision{Result: eval.Allowed}, true
	}
	return eval.Decision{Result: eval.Denied}, true
}

// evaluate answers er with an evaluator of its own, reading first from pre
// when a batch prefetched, and keeps the answer in the check cache when it
// may.
func (s *Server) evaluate(ctx context.Context, rev datastore.Revision, er eval.Request, explain bool, pre *eval.Prefetched) (d eval.Decision, exp *eval.Explanation, cached bool, err error) {
	key, now := er.String(), tupl.NowOf(ctx)
	snap, err := s.engine.At(ctx, rev)
	if err != nil {
		return eval.Decision{Result: eval.Denied}, nil, false, err
	}
	ev := snap.EvaluatorUsing(now, pre)
	if explain {
		d, exp, err = ev.ExplainDecision(ctx, er)
	} else {
		d, err = ev.Decide(ctx, er)
	}
	if err != nil {
		return eval.Decision{Result: eval.Denied}, nil, false, err
	}
	if !explain && !ev.TouchedCaveat() {
		s.cache.put(rev, key, d.Result == eval.Allowed, now, ev.Until())
	}
	return d, exp, false, nil
}

// observe records a check in the metrics and the decision log. When the
// check carried another system's decision, legacy, the two are compared: a
// disagreement is always logged, up to MismatchLogPerSecond, and the rest
// are sampled as usual. A line's explanation is computed only once the line
// is admitted.
func (s *Server) observe(ctx context.Context, start time.Time, rev datastore.Revision, er eval.Request, allowed, cached bool, err error, legacy *bool) {
	s.metrics.checkSeconds.Observe(time.Since(start).Seconds())
	switch {
	case err != nil:
		s.metrics.checks.WithLabelValues("error").Inc()
	case allowed:
		s.metrics.checks.WithLabelValues("allowed").Inc()
	default:
		s.metrics.checks.WithLabelValues("denied").Inc()
	}
	var outcome tupl.Outcome
	if legacy != nil {
		outcome = tupl.CompareOutcome(allowed, err, *legacy)
		// A failed check's names may not be in the schema, and would make
		// the labels unbounded.
		typ, perm := er.Resource.Type, er.Permission
		if err != nil {
			typ, perm = "", ""
		}
		s.metrics.compared.WithLabelValues(string(outcome), typ, perm).Inc()
	}
	mismatch := outcome == tupl.TuplAllows || outcome == tupl.TuplDenies
	if mismatch {
		if !s.dlog.on() || !s.mismatches.allow() {
			s.metrics.mismatchesUnlogged.Inc()
			return
		}
	} else if !s.dlog.wants(allowed, err) {
		return
	}
	d := Decision{
		Time: start.UTC(), RequestID: requestID(ctx), Key: keyFrom(ctx),
		Resource: er.Resource.String(), Permission: er.Permission, Subject: er.Subject.String(),
		Allowed: allowed, LegacyAllowed: legacy, Outcome: string(outcome),
		Revision: s.tokens.encode(rev), Cached: cached, Micros: time.Since(start).Microseconds(),
	}
	if err != nil {
		d.Error = s.toConnect(ctx, err).Error()
	} else {
		d.Cause, d.Explanation = s.explainForLog(ctx, rev, er, mismatch)
	}
	s.dlog.write(d)
}

// explainForLog explains a logged check at its revision, and gives its
// cause when asked.
func (s *Server) explainForLog(ctx context.Context, rev datastore.Revision, er eval.Request, withCause bool) (cause, explanation string) {
	s.logExplains.Add(1)
	snap, err := s.engine.At(ctx, rev)
	if err != nil {
		return "", ""
	}
	ev := snap.EvaluatorAt(tupl.NowOf(ctx))
	var exp *eval.Explanation
	if withCause {
		_, cause, exp, err = ev.Cause(ctx, er)
	} else {
		_, exp, err = ev.Explain(ctx, er)
	}
	if err != nil || exp == nil {
		return "", ""
	}
	return cause, exp.String()
}

func (p *permissions) BulkCheck(ctx context.Context, req *connect.Request[tuplv1.BulkCheckRequest]) (*connect.Response[tuplv1.BulkCheckResponse], error) {
	s, m := p.s, req.Msg
	if n, limit := len(m.GetItems()), s.cfg.Limits.MaxBulkCheckItems; n > limit {
		return nil, s.toConnect(ctx, limitErr("bulk check has %d items; the limit is %d", n, limit))
	}
	rev, err := s.resolve(ctx, m.GetConsistency())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	resp := &tuplv1.BulkCheckResponse{CheckedAt: s.tokens.encode(rev)}
	// The items the check cache doesn't answer are prefetched together, so
	// their checks, each with an evaluator of its own, read little from the
	// store.
	type item struct {
		er      eval.Request
		err     error
		d       eval.Decision
		cached  bool
		elapsed time.Duration
	}
	now := tupl.NowOf(ctx)
	items := make([]item, len(m.GetItems()))
	var misses []eval.Request
	for i, it := range m.GetItems() {
		start := time.Now()
		cctx, err := contextIn(it.GetContext())
		x := &items[i]
		x.er = eval.Request{Resource: objectIn(it.GetResource()), Permission: it.GetPermission(), Subject: subjectIn(it.GetSubject()), Context: cctx}
		x.err = err
		if err == nil {
			if x.d, x.cached = s.cached(rev, x.er, now); !x.cached {
				misses = append(misses, x.er)
			}
		}
		x.elapsed = time.Since(start)
	}
	var pre *eval.Prefetched
	var share time.Duration
	if len(misses) > 1 {
		if snap, err := s.engine.At(ctx, rev); err == nil {
			// Each check it serves is timed with an equal share of it.
			began := time.Now()
			pre = snap.Prefetch(ctx, now, misses)
			share = time.Since(began) / time.Duration(len(misses))
		}
	}
	for i, it := range m.GetItems() {
		x := &items[i]
		start := time.Now().Add(-x.elapsed)
		er, d, cached, err := x.er, x.d, x.cached, x.err
		if err == nil && !cached {
			start = start.Add(-share)
			d, _, _, err = s.evaluate(ctx, rev, er, false, pre)
		}
		allowed := d.Result == eval.Allowed && err == nil
		s.observe(ctx, start, rev, er, allowed, cached, err, it.LegacyAllowed)
		r := &tuplv1.BulkCheckResult{Result: resultOut(allowed), Allowed: allowed}
		if err == nil {
			r.Result, r.MissingContext = decisionOut(d), d.Missing
		}
		if err != nil {
			var ce *connect.Error
			if !errors.As(s.toConnect(ctx, err), &ce) {
				return nil, s.toConnect(ctx, err)
			}
			// A failing store fails the whole request; a bad item fails
			// only itself.
			if ce.Code() == connect.CodeUnavailable || ce.Code() == connect.CodeCanceled || ce.Code() == connect.CodeDeadlineExceeded {
				return nil, ce
			}
			r.Error = &tuplv1.ItemError{Code: ce.Code().String(), Message: ce.Message(), Reason: ce.Meta().Get(tupl.ReasonHeader)}
		}
		resp.Results = append(resp.Results, r)
	}
	return connect.NewResponse(resp), nil
}

func (p *permissions) Expand(ctx context.Context, req *connect.Request[tuplv1.ExpandRequest]) (*connect.Response[tuplv1.ExpandResponse], error) {
	s, m := p.s, req.Msg
	rev, err := s.resolve(ctx, m.GetConsistency())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	snap, err := s.engine.At(ctx, rev)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	tree, err := snap.EvaluatorAt(tupl.NowOf(ctx)).Expand(ctx, objectIn(m.GetResource()), m.GetRelation())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.ExpandResponse{Tree: treeOut(tree), ReadAt: s.tokens.encode(rev)}), nil
}

// page resolves a paged read: the cursor's revision and position, or the
// request's consistency from the start.
func (s *Server) page(ctx context.Context, cursor string, c *tuplv1.Consistency, limit int32) (datastore.Revision, string, int, error) {
	n, err := s.pageSize(limit)
	if err != nil {
		return 0, "", 0, err
	}
	if cursor != "" {
		rev, after, err := s.cursorIn(cursor)
		return rev, after, n, err
	}
	rev, err := s.resolve(ctx, c)
	return rev, "", n, err
}

func (p *permissions) LookupResources(ctx context.Context, req *connect.Request[tuplv1.LookupResourcesRequest]) (*connect.Response[tuplv1.LookupResourcesResponse], error) {
	s, m := p.s, req.Msg
	rev, after, limit, err := s.page(ctx, m.GetCursor(), m.GetConsistency(), m.GetLimit())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	snap, err := s.engine.At(ctx, rev)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	cctx, err := contextIn(m.GetContext())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	ids, next, err := snap.EvaluatorFor(tupl.NowOf(ctx), cctx).LookupResources(ctx, m.GetResourceType(), m.GetPermission(), subjectIn(m.GetSubject()), after, limit)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	resp := &tuplv1.LookupResourcesResponse{ResourceIds: ids, ReadAt: s.tokens.encode(rev)}
	if next != "" {
		resp.NextCursor = s.cursorOut(rev, next)
	}
	return connect.NewResponse(resp), nil
}

func (p *permissions) LookupSubjects(ctx context.Context, req *connect.Request[tuplv1.LookupSubjectsRequest]) (*connect.Response[tuplv1.LookupSubjectsResponse], error) {
	s, m := p.s, req.Msg
	rev, after, limit, err := s.page(ctx, m.GetCursor(), m.GetConsistency(), m.GetLimit())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	snap, err := s.engine.At(ctx, rev)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	cctx, err := contextIn(m.GetContext())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	ev := snap.EvaluatorFor(tupl.NowOf(ctx), cctx)
	res := objectIn(m.GetResource())
	ids, next, err := ev.LookupSubjects(ctx, res, m.GetPermission(), m.GetSubjectType(), after, limit)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	everyone, err := ev.EveryoneElse(ctx, res, m.GetPermission(), m.GetSubjectType())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	resp := &tuplv1.LookupSubjectsResponse{SubjectIds: ids, ReadAt: s.tokens.encode(rev), EveryoneElse: everyone}
	if next != "" {
		resp.NextCursor = s.cursorOut(rev, next)
	}
	return connect.NewResponse(resp), nil
}

type relationships struct{ s *Server }

func (h *relationships) WriteRelationships(ctx context.Context, req *connect.Request[tuplv1.WriteRelationshipsRequest]) (*connect.Response[tuplv1.WriteRelationshipsResponse], error) {
	s, m := h.s, req.Msg
	n := len(m.GetUpdates()) + len(m.GetPreconditions()) + len(m.GetPostconditions())
	if limit := s.cfg.Limits.MaxWriteUpdates; n > limit {
		return nil, s.toConnect(ctx, limitErr("write has %d updates and conditions; the limit is %d", n, limit))
	}
	var ops []tupl.WriteOp
	for i, u := range m.GetUpdates() {
		if err := expiresAtIn(u.GetRelationship()); err != nil {
			return nil, s.toConnect(ctx, fmt.Errorf("update %d: %w", i, err))
		}
		r := relIn(u.GetRelationship())
		switch u.GetOp() {
		case tuplv1.Update_OP_TOUCH:
			ops = append(ops, tupl.Touch(r))
		case tuplv1.Update_OP_CREATE:
			ops = append(ops, tupl.Create(r))
		case tuplv1.Update_OP_DELETE:
			ops = append(ops, tupl.Delete(r))
		default:
			return nil, s.toConnect(ctx, datastore.Invalid("update %d: set op to OP_TOUCH, OP_CREATE or OP_DELETE", i))
		}
	}
	pre, err := conditionsIn(m.GetPreconditions(), false)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	post, err := conditionsIn(m.GetPostconditions(), true)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	tok, err := s.engine.Write(ctx, append(append(ops, pre...), post...)...)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.WriteRelationshipsResponse{WrittenAt: string(tok)}), nil
}

func (h *relationships) DeleteRelationships(ctx context.Context, req *connect.Request[tuplv1.DeleteRelationshipsRequest]) (*connect.Response[tuplv1.DeleteRelationshipsResponse], error) {
	s, m := h.s, req.Msg
	pre, err := preconditionsIn(m.GetPreconditions())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	post, err := preconditionsIn(m.GetPostconditions())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	res, err := s.engine.DeleteMatching(ctx, datastore.DeleteRequest{
		Filter: filterIn(m.GetFilter()), Limit: int(m.GetLimit()), AllowPartial: m.GetAllowPartial(), DryRun: m.GetDryRun(),
		Preconditions: pre, Postconditions: post,
	})
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.DeleteRelationshipsResponse{
		DeletedAt: s.tokens.encode(res.Revision), Count: int32(res.Count), More: res.More,
	}), nil
}

// A read cursor pins the revision and the last key returned, so every page
// reads the same snapshot.
func (s *Server) cursorOut(rev datastore.Revision, after string) string {
	return s.tokens.encode(rev) + "." + base64.RawURLEncoding.EncodeToString([]byte(after))
}

func (s *Server) cursorIn(c string) (datastore.Revision, string, error) {
	tok, key, ok := strings.Cut(c, ".")
	b, err := base64.RawURLEncoding.DecodeString(key)
	if !ok || err != nil {
		return 0, "", datastore.Invalid("malformed cursor")
	}
	rev, err := s.tokens.decode(tok)
	return rev, string(b), err
}

func (s *Server) pageSize(n int32) (int, error) {
	switch max := s.cfg.Limits.MaxPageSize; {
	case n < 0:
		return 0, datastore.Invalid("negative limit")
	case n == 0:
		return max, nil
	case int(n) > max:
		return 0, limitErr("limit %d is over the maximum page size %d", n, max)
	}
	return int(n), nil
}

func (h *relationships) ReadRelationships(ctx context.Context, req *connect.Request[tuplv1.ReadRelationshipsRequest]) (*connect.Response[tuplv1.ReadRelationshipsResponse], error) {
	s, m := h.s, req.Msg
	rev, after, limit, err := s.page(ctx, m.GetCursor(), m.GetConsistency(), m.GetLimit())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	resp := &tuplv1.ReadRelationshipsResponse{ReadAt: s.tokens.encode(rev)}
	var last string
	for r, err := range datastore.Live(s.cfg.Datastore.At(rev), tupl.NowOf(ctx)).Query(ctx, filterIn(m.GetFilter()), datastore.Page{After: after, Limit: limit + 1}) {
		if err != nil {
			return nil, s.toConnect(ctx, err)
		}
		if len(resp.Relationships) == limit {
			resp.NextCursor = s.cursorOut(rev, last)
			break
		}
		resp.Relationships = append(resp.Relationships, relOut(r))
		last = r.String()
	}
	return connect.NewResponse(resp), nil
}

func (h *relationships) ImportRelationships(ctx context.Context, req *connect.Request[tuplv1.ImportRelationshipsRequest]) (*connect.Response[tuplv1.ImportRelationshipsResponse], error) {
	s, m := h.s, req.Msg
	if n, limit := len(m.GetRelationships()), s.cfg.Limits.MaxImportBatch; n > limit {
		return nil, s.toConnect(ctx, limitErr("import batch has %d relationships; the limit is %d", n, limit))
	}
	rels := make([]tuple.Relationship, len(m.GetRelationships()))
	for i, r := range m.GetRelationships() {
		if err := expiresAtIn(r); err != nil {
			return nil, s.toConnect(ctx, fmt.Errorf("relationship %d: %w", i, err))
		}
		rels[i] = relIn(r)
	}
	tok, err := s.engine.Write(ctx, tupl.Touch(rels...))
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.ImportRelationshipsResponse{WrittenAt: string(tok), Count: int32(len(rels))}), nil
}

func (h *relationships) ExportRelationships(ctx context.Context, req *connect.Request[tuplv1.ExportRelationshipsRequest], stream *connect.ServerStream[tuplv1.ExportRelationshipsResponse]) error {
	s := h.s
	rev, err := s.resolve(ctx, req.Msg.GetConsistency())
	if err != nil {
		return s.toConnect(ctx, err)
	}
	token := s.tokens.encode(rev)
	batch := &tuplv1.ExportRelationshipsResponse{ReadAt: token}
	for r, err := range datastore.Live(s.cfg.Datastore.At(rev), tupl.NowOf(ctx)).Query(ctx, datastore.Filter{All: true}, datastore.Page{}) {
		if err != nil {
			return s.toConnect(ctx, err)
		}
		batch.Relationships = append(batch.Relationships, relOut(r))
		if len(batch.Relationships) == s.cfg.Limits.MaxPageSize {
			if err := stream.Send(batch); err != nil {
				return err
			}
			batch = &tuplv1.ExportRelationshipsResponse{ReadAt: token}
		}
	}
	if len(batch.Relationships) > 0 {
		return stream.Send(batch)
	}
	return nil
}

type schemas struct{ s *Server }

func (h *schemas) ReadSchema(ctx context.Context, req *connect.Request[tuplv1.ReadSchemaRequest]) (*connect.Response[tuplv1.ReadSchemaResponse], error) {
	s := h.s
	rev, err := s.resolve(ctx, req.Msg.GetConsistency())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	stored, err := s.cfg.Datastore.At(rev).Schema(ctx)
	if err == nil && stored.Revision == 0 {
		err = tupl.ErrNoSchema
	}
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.ReadSchemaResponse{Schema: stored.Text, ReadAt: s.tokens.encode(rev)}), nil
}

// schemaSize refuses a schema over the size limit before it's read: the
// lexer makes a token for every few bytes, so the limit bounds the memory
// one schema request can take.
func (s *Server) schemaSize(text string) error {
	if n, limit := len(text), s.cfg.Limits.MaxSchemaBytes; n > limit {
		return limitErr("schema has %d bytes; the limit is %d", n, limit)
	}
	return nil
}

func (h *schemas) WriteSchema(ctx context.Context, req *connect.Request[tuplv1.WriteSchemaRequest]) (*connect.Response[tuplv1.WriteSchemaResponse], error) {
	s, m := h.s, req.Msg
	if err := s.schemaSize(m.GetSchema()); err != nil {
		return nil, s.toConnect(ctx, err)
	}
	var opts []tupl.SchemaOption
	if m.GetForce() {
		opts = append(opts, tupl.Force())
	}
	if m.GetDryRun() {
		opts = append(opts, tupl.DryRun())
	}
	res, err := s.engine.WriteSchema(ctx, m.GetSchema(), opts...)
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	resp := &tuplv1.WriteSchemaResponse{Warnings: res.Warnings, Orphans: orphansOut(res.Orphans), WrittenAt: string(res.Token)}
	return connect.NewResponse(resp), nil
}

func problemsOut(err error) []*tuplv1.SchemaProblem {
	var es schema.Errors
	var e *schema.Error
	switch {
	case errors.As(err, &es):
	case errors.As(err, &e):
		es = schema.Errors{e}
	default:
		return []*tuplv1.SchemaProblem{{Message: err.Error()}}
	}
	out := make([]*tuplv1.SchemaProblem, len(es))
	for i, x := range es {
		out[i] = &tuplv1.SchemaProblem{Line: int32(x.Pos.Line), Column: int32(x.Pos.Col), Message: x.Msg}
	}
	return out
}

func (h *schemas) ValidateSchema(ctx context.Context, req *connect.Request[tuplv1.ValidateSchemaRequest]) (*connect.Response[tuplv1.ValidateSchemaResponse], error) {
	if err := h.s.schemaSize(req.Msg.GetSchema()); err != nil {
		return nil, h.s.toConnect(ctx, err)
	}
	resp := &tuplv1.ValidateSchemaResponse{}
	sch, err := schema.Load(req.Msg.GetSchema())
	if err != nil {
		resp.Errors = problemsOut(err)
		return connect.NewResponse(resp), nil
	}
	resp.Warnings = problemsOut(sch.Warnings)
	if len(sch.Warnings) == 0 {
		resp.Warnings = nil
	}
	return connect.NewResponse(resp), nil
}

func (h *schemas) DiffSchema(ctx context.Context, req *connect.Request[tuplv1.DiffSchemaRequest]) (*connect.Response[tuplv1.DiffSchemaResponse], error) {
	s := h.s
	if err := s.schemaSize(req.Msg.GetSchema()); err != nil {
		return nil, s.toConnect(ctx, err)
	}
	next, err := schema.Load(req.Msg.GetSchema())
	if err != nil {
		return nil, s.toConnect(ctx, fmt.Errorf("%w: %w", datastore.ErrInvalid, err))
	}
	cur, _, err := s.engine.Schema(ctx)
	if err != nil && !errors.Is(err, tupl.ErrNoSchema) {
		return nil, s.toConnect(ctx, err)
	}
	res, err := s.engine.WriteSchema(ctx, req.Msg.GetSchema(), tupl.DryRun())
	if err != nil {
		return nil, s.toConnect(ctx, err)
	}
	return connect.NewResponse(&tuplv1.DiffSchemaResponse{Changes: tupl.DiffSchemas(cur, next), Orphans: orphansOut(res.Orphans)}), nil
}

type watcher struct{ s *Server }

func (h *watcher) Watch(ctx context.Context, req *connect.Request[tuplv1.WatchRequest], stream *connect.ServerStream[tuplv1.WatchResponse]) error {
	s := h.s
	var after datastore.Revision
	var err error
	if tok := req.Msg.GetAfter(); tok != "" {
		after, err = s.resolve(ctx, &tuplv1.Consistency{Requirement: &tuplv1.Consistency_AtExactSnapshot{AtExactSnapshot: tok}})
	} else {
		after, err = s.cfg.Datastore.Head(ctx)
	}
	if err != nil {
		return s.toConnect(ctx, err)
	}
	for c, err := range s.cfg.Datastore.Watch(ctx, after) {
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return s.toConnect(ctx, err)
		}
		msg := &tuplv1.WatchResponse{Revision: s.tokens.encode(c.Revision), Created: relsOut(c.Created), Deleted: relsOut(c.Deleted), Schema: c.Schema}
		if err := stream.Send(msg); err != nil {
			return err
		}
	}
	return nil
}
