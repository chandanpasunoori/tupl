// Package server serves the tupl API over gRPC, gRPC-Web and plain
// HTTP/JSON from one set of handlers, with health, readiness and metrics on a
// separate admin listener.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore"
	"github.com/chandanpasunoori/tupl/eval"
	"github.com/chandanpasunoori/tupl/gen/tupl/v1/tuplv1connect"
	"github.com/chandanpasunoori/tupl/internal/playground"
)

// Limits bound what one request may ask for. Zero fields take the defaults.
type Limits struct {
	// MaxBodyBytes limits a request message. Default 4 MiB.
	MaxBodyBytes int
	// MaxReplyBytes limits a reply message, a backstop behind the limits on
	// what a reply can hold. Default 64 MiB.
	MaxReplyBytes int
	// MaxSchemaBytes limits the schema text of WriteSchema, ValidateSchema
	// and DiffSchema. Real schemas are kilobytes. Default 1 MiB.
	MaxSchemaBytes int
	// MaxBulkCheckItems limits a BulkCheck. Default 1000.
	MaxBulkCheckItems int
	// MaxPageSize limits a page of ReadRelationships and the lookups.
	// Default 1000.
	MaxPageSize int
	// MaxWriteUpdates limits the updates and conditions of one write.
	// Default 1000.
	MaxWriteUpdates int
	// MaxImportBatch limits one ImportRelationships batch. Default 10000.
	MaxImportBatch int
}

func (l Limits) withDefaults() Limits {
	def := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&l.MaxBodyBytes, 4<<20)
	def(&l.MaxReplyBytes, 64<<20)
	def(&l.MaxSchemaBytes, 1<<20)
	def(&l.MaxBulkCheckItems, 1000)
	def(&l.MaxPageSize, 1000)
	def(&l.MaxWriteUpdates, 1000)
	def(&l.MaxImportBatch, 10000)
	return l
}

// Config configures a Server.
type Config struct {
	Datastore datastore.Datastore
	// Keys are the accepted API keys. With none, every request is refused
	// unless AllowUnauthenticated is set.
	Keys []Key
	// AllowUnauthenticated gives every request admin scope. For local
	// development only.
	AllowUnauthenticated bool
	Limits               Limits
	// MaxStaleness bounds how old a minimize_latency read may be. Default 5s.
	MaxStaleness time.Duration
	// CacheSize is how many check results to keep. Default 100000; negative
	// turns the cache off.
	CacheSize int
	// MaxDepth and MaxWork bound each check; see eval.Options.
	MaxDepth, MaxWork int
	Logger            *slog.Logger
	// Decisions receives sampled decision logs as JSON lines, if set.
	Decisions io.Writer
	// AllowedSampleRate and DeniedSampleRate are the shares of allowed and
	// denied checks written to Decisions. Defaults 0.01 and 0.1.
	AllowedSampleRate, DeniedSampleRate float64
	// MismatchLogPerSecond caps how many disagreements with another
	// system's decision are written to Decisions each second; they aren't
	// sampled. Default 100; negative writes none. Those left out are
	// counted in tupl_mismatches_unlogged_total, and their explanations are
	// never computed.
	MismatchLogPerSecond float64
	// WalkCacheBytes bounds the cache that keeps a lookup's walk between
	// its pages, so that later pages only check (eval.WalkCache). Default
	// 64 MiB; negative turns it off.
	WalkCacheBytes int64
	// ExpirySweepInterval is how often the server deletes, from the store,
	// relationships that expired more than ExpirySweepGrace ago. Reads hide
	// them from their expiration on, so the sweep only frees storage.
	// Default one minute; negative turns it off. Every replica may sweep: a
	// sweep with nothing to delete writes nothing.
	ExpirySweepInterval time.Duration
	// ExpirySweepGrace is how long an expired relationship stays stored, so
	// that a replica whose clock runs fast never deletes one that another,
	// within the grace of it, still counts. Default 30 seconds; negative
	// means none.
	ExpirySweepGrace time.Duration
	// Playground serves the browser playground at /playground/ on the
	// public listener: static files only, which call nothing. New fails
	// with playground.ErrNotBuilt if this tupl was built without it.
	Playground bool
}

// playgroundHandler is playground.Handler; tests replace it, so that the
// mounting is tested in a build without the playground too.
var playgroundHandler = playground.Handler

// Server is the tupl API.
type Server struct {
	cfg     Config
	engine  *tupl.Engine
	tokens  tokens
	feed    *feed
	cache   *cache
	metrics *metrics
	log     *slog.Logger
	dlog    *decisions
	// playground serves the playground, if Config.Playground is set.
	playground http.Handler
	// mismatches admits disagreements to the decision log, and
	// logExplains counts the explanations computed for it.
	mismatches  *limiter
	logExplains atomic.Int64
}

// New checks cfg and returns a server. Call Run to keep its view of the
// store current.
func New(ctx context.Context, cfg Config) (*Server, error) {
	if cfg.Datastore == nil {
		return nil, errors.New("server: no datastore")
	}
	if len(cfg.Keys) == 0 && !cfg.AllowUnauthenticated {
		return nil, errors.New("server: no API keys configured (pass AllowUnauthenticated for local development)")
	}
	cfg.Limits = cfg.Limits.withDefaults()
	if cfg.MaxStaleness <= 0 {
		cfg.MaxStaleness = 5 * time.Second
	}
	if cfg.CacheSize == 0 {
		cfg.CacheSize = 100_000
	}
	if cfg.AllowedSampleRate == 0 {
		cfg.AllowedSampleRate = 0.01
	}
	if cfg.DeniedSampleRate == 0 {
		cfg.DeniedSampleRate = 0.1
	}
	if cfg.MismatchLogPerSecond == 0 {
		cfg.MismatchLogPerSecond = 100
	}
	if cfg.WalkCacheBytes == 0 {
		cfg.WalkCacheBytes = 64 << 20
	}
	if cfg.ExpirySweepInterval == 0 {
		cfg.ExpirySweepInterval = time.Minute
	}
	switch {
	case cfg.ExpirySweepGrace == 0:
		cfg.ExpirySweepGrace = 30 * time.Second
	case cfg.ExpirySweepGrace < 0:
		cfg.ExpirySweepGrace = 0
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	id, err := cfg.Datastore.ID(ctx)
	if err != nil {
		return nil, fmt.Errorf("server: datastore id: %w", err)
	}
	opts := []tupl.Option{tupl.WithLimits(cfg.MaxDepth, cfg.MaxWork)}
	var walks *eval.WalkCache
	if cfg.WalkCacheBytes > 0 {
		walks = eval.NewWalkCache(cfg.WalkCacheBytes)
		opts = append(opts, tupl.WithWalkCache(walks))
	}
	s := &Server{
		cfg:     cfg,
		engine:  tupl.New(cfg.Datastore, opts...),
		tokens:  newTokens(id),
		log:     cfg.Logger,
		metrics: newMetrics(walks),
	}
	s.cache = newCache(cfg.CacheSize)
	s.feed = newFeed(cfg.Datastore, cfg.MaxStaleness, s.log, s.metrics, s.cache.flush)
	s.dlog = newDecisions(cfg.Decisions, cfg.AllowedSampleRate, cfg.DeniedSampleRate)
	if cfg.Playground {
		if s.playground, err = playgroundHandler(); err != nil {
			return nil, fmt.Errorf("server: %w", err)
		}
	}
	s.mismatches = newLimiter(cfg.MismatchLogPerSecond)
	return s, nil
}

// Run follows the store's change feed until ctx is done, so minimize_latency
// reads see other instances' writes quickly.
func (s *Server) Run(ctx context.Context) {
	go s.sweep(ctx)
	s.feed.run(ctx)
}

// sweepBatch is how many expired relationships one DeleteExpired removes.
const sweepBatch = 1000

// sweep deletes expired relationships now and then every
// ExpirySweepInterval, until ctx is done.
func (s *Server) sweep(ctx context.Context) {
	if s.cfg.ExpirySweepInterval < 0 {
		return
	}
	t := time.NewTicker(s.cfg.ExpirySweepInterval)
	defer t.Stop()
	for {
		s.sweepAt(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// sweepAt deletes, in batches, the relationships that expired more than the
// grace before now, and records how far behind that leaves the store.
func (s *Server) sweepAt(ctx context.Context, now time.Time) {
	before := now.Add(-s.cfg.ExpirySweepGrace)
	for ctx.Err() == nil {
		res, err := s.cfg.Datastore.DeleteExpired(ctx, before, sweepBatch)
		if err != nil {
			if ctx.Err() == nil {
				s.metrics.datastoreErrors.Inc()
				s.log.Error("expiry sweep failed", "error", err)
			}
			return
		}
		s.metrics.swept.Add(float64(res.Count))
		lag := 0.0
		if res.Next.Expired(before) {
			lag = before.Sub(res.Next.Time()).Seconds()
		}
		s.metrics.sweepLag.Set(lag)
		if res.Count < sweepBatch {
			s.metrics.sweepFinished.Set(float64(now.Unix()))
			return
		}
	}
}

// Handler serves the public API.
func (s *Server) Handler() http.Handler {
	opts := []connect.HandlerOption{
		connect.WithInterceptors(interceptor{s}),
		connect.WithReadMaxBytes(s.cfg.Limits.MaxBodyBytes),
		connect.WithSendMaxBytes(s.cfg.Limits.MaxReplyBytes),
	}
	mux := http.NewServeMux()
	mux.Handle(tuplv1connect.NewPermissionsServiceHandler(&permissions{s}, opts...))
	mux.Handle(tuplv1connect.NewRelationshipsServiceHandler(&relationships{s}, opts...))
	mux.Handle(tuplv1connect.NewSchemaServiceHandler(&schemas{s}, opts...))
	mux.Handle(tuplv1connect.NewWatchServiceHandler(&watcher{s}, opts...))
	if s.playground != nil {
		mux.Handle("/playground/", http.StripPrefix("/playground", s.playground))
		mux.Handle("/playground", http.RedirectHandler("/playground/", http.StatusMovedPermanently))
	}
	return s.withRequestID(mux)
}

// AdminHandler serves /healthz, /readyz and /metrics. Serve it on its own
// listener, never on the public one.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if _, err := s.engine.Head(ctx); err != nil && !errors.Is(err, tupl.ErrNoSchema) {
			s.log.Warn("not ready", "error", err)
			http.Error(w, "datastore unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	mux.Handle("GET /metrics", s.metrics.handler())
	return mux
}

// Serve serves the public API on public, with HTTP/1.1 and unencrypted
// HTTP/2 (for plaintext gRPC), and the admin endpoints on admin, until ctx is
// done.
func (s *Server) Serve(ctx context.Context, public, admin net.Listener) error {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	pub := &http.Server{Handler: s.Handler(), Protocols: &protocols, ReadHeaderTimeout: 10 * time.Second}
	adm := &http.Server{Handler: s.AdminHandler(), ReadHeaderTimeout: 10 * time.Second}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, 2)
	go func() { errs <- pub.Serve(public) }()
	go func() { errs <- adm.Serve(admin) }()
	go s.Run(ctx)
	var err error
	select {
	case <-ctx.Done():
	case err = <-errs:
	}
	shut, done := context.WithTimeout(context.Background(), 10*time.Second)
	defer done()
	return errors.Join(err, pub.Shutdown(shut), adm.Shutdown(shut))
}
