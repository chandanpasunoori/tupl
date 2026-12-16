package server

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"time"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
)

// RequestIDHeader carries the id that ties a response to the server's logs.
const RequestIDHeader = tupl.RequestIDHeader

type requestIDKey struct{}

func (s *Server) withRequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := rand.Text()[:16]
		w.Header().Set(RequestIDHeader, id)
		// The request's moment, for every expiration it judges: one request,
		// one now, taken when it arrives.
		ctx := tupl.WithNow(context.WithValue(r.Context(), requestIDKey{}, id), time.Now())
		next.ServeHTTP(w, r.WithContext(ctx))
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
	if reason := tupl.ReasonOf(err); reason != "" {
		var code connect.Code
		if uerr := code.UnmarshalText([]byte(tupl.CodeOf(err))); uerr != nil {
			return connect.NewError(connect.CodeInternal, uerr)
		}
		ce := connect.NewError(code, err)
		if errors.Is(err, datastore.ErrRevisionUnavailable) {
			ce = connect.NewError(code, errors.New("the requested revision is outside the store's history; read at a newer one"))
		}
		// Several errors share a code; the reason tells clients which.
		ce.Meta().Set(tupl.ReasonHeader, reason)
		return ce
	}
	s.metrics.datastoreErrors.Inc()
	s.log.ErrorContext(ctx, "request failed", "request_id", requestID(ctx), "error", err)
	return connect.NewError(connect.CodeUnavailable,
		errors.New("the datastore is unavailable; the request id in the "+RequestIDHeader+" header identifies it in the server log"))
}
