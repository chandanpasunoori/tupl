package server

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/zbar"
	"github.com/chandanpasunoori/zbar/datastore"
)

// RequestIDHeader carries the id that ties a response to the server's logs.
const RequestIDHeader = zbar.RequestIDHeader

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
	switch {
	// These two can wrap driver errors that name sockets and users, so
	// their message is fixed.
	case errors.Is(err, context.Canceled):
		return connect.NewError(connect.CodeCanceled, errors.New("the request was canceled"))
	case errors.Is(err, context.DeadlineExceeded):
		return connect.NewError(connect.CodeDeadlineExceeded, errors.New("the request's deadline passed"))
	case errors.Is(err, errLimit):
		return connect.NewError(connect.CodeResourceExhausted, err)
	}
	if reason := zbar.ReasonOf(err); reason != "" {
		var code connect.Code
		if uerr := code.UnmarshalText([]byte(zbar.CodeOf(err))); uerr != nil {
			return connect.NewError(connect.CodeInternal, uerr)
		}
		ce := connect.NewError(code, err)
		if errors.Is(err, datastore.ErrRevisionUnavailable) {
			ce = connect.NewError(code, errors.New("the requested revision is outside the store's history; read at a newer one"))
		}
		// Several errors share a code; the reason tells clients which.
		ce.Meta().Set(zbar.ReasonHeader, reason)
		return ce
	}
	s.metrics.datastoreErrors.Inc()
	s.log.ErrorContext(ctx, "request failed", "request_id", requestID(ctx), "error", err)
	return connect.NewError(connect.CodeUnavailable,
		errors.New("the datastore is unavailable; the request id in the "+RequestIDHeader+" header identifies it in the server log"))
}
