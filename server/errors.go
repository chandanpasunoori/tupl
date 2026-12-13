package server

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"example.com/zbar"
	"example.com/zbar/datastore"
	"example.com/zbar/eval"
)

// RequestIDHeader carries the id that ties a response to the server's logs.
const RequestIDHeader = "Zbar-Request-Id"

type requestIDKey struct{}

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := rand.Text()[:16]
		w.Header().Set(RequestIDHeader, id)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	})
}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// errLimit marks a request over one of the server's limits.
var errLimit = errors.New("over a limit")

// toConnect turns an error into what the client sees. Errors about the
// request keep their message. Anything else, such as a datastore failure, is
// logged with the request id and returned as unavailable, without internals.
func (s *Server) toConnect(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce
	}
	code := connect.CodeUnknown
	switch {
	// These two can wrap driver errors that name sockets and users, so
	// their message is fixed.
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("the request was canceled"))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the request's deadline passed"))
	case errors.Is(err, errLimit):
		code = connect.CodeResourceExhausted
	case errors.Is(err, errBadToken), errors.Is(err, datastore.ErrInvalid):
		code = connect.CodeInvalidArgument
	case errors.Is(err, datastore.ErrAlreadyExists):
		code = connect.CodeAlreadyExists
	case errors.Is(err, datastore.ErrSchemaChanged):
		code = connect.CodeAborted
	case errors.Is(err, datastore.ErrPrecondition), errors.Is(err, datastore.ErrTooMany),
		errors.Is(err, zbar.ErrNoSchema), errors.Is(err, zbar.ErrOrphans),
		errors.Is(err, eval.ErrCycle), errors.Is(err, errFutureToken):
		code = connect.CodeFailedPrecondition
	case errors.Is(err, datastore.ErrRevisionUnavailable):
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("the requested revision is outside the store's history; read at a newer one"))
	case errors.Is(err, eval.ErrMaxDepth), errors.Is(err, eval.ErrMaxWork):
		code = connect.CodeResourceExhausted
	}
	if code != connect.CodeUnknown {
		return connect.NewError(code, err)
	}
	s.metrics.datastoreErrors.Inc()
	s.log.ErrorContext(ctx, "request failed", "request_id", requestID(ctx), "error", err)
	return connect.NewError(connect.CodeUnavailable,
		errors.New("the datastore is unavailable; the request id in the "+RequestIDHeader+" header identifies it in the server log"))
}
