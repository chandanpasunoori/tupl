package server

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/chandanpasunoori/tupl/eval"
)

type metrics struct {
	registry        *prometheus.Registry
	checks          *prometheus.CounterVec
	checkSeconds    prometheus.Histogram
	cacheRequests   *prometheus.CounterVec
	datastoreErrors prometheus.Counter
	feedResets      prometheus.Counter
	feedRevision    prometheus.Gauge
	// compared counts checks that carried another system's decision, and
	// mismatchesUnlogged the disagreements left out of the decision log.
	compared           *prometheus.CounterVec
	mismatchesUnlogged prometheus.Counter
	// The expiry sweep: relationships it deleted, how far behind it is,
	// and when it last finished.
	swept         prometheus.Counter
	sweepLag      prometheus.Gauge
	sweepFinished prometheus.Gauge
}

func newMetrics(walks *eval.WalkCache) *metrics {
	m := &metrics{
		registry: prometheus.NewRegistry(),
		checks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tupl_checks_total", Help: "Checks answered, by result: allowed, denied or error.",
		}, []string{"result"}),
		checkSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "tupl_check_duration_seconds", Help: "Time to answer one check.",
			Buckets: prometheus.ExponentialBuckets(0.0001, 2, 16),
		}),
		cacheRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tupl_check_cache_requests_total", Help: "Check cache lookups, by outcome: hit or miss.",
		}, []string{"outcome"}),
		datastoreErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tupl_datastore_errors_total", Help: "Requests that failed because the datastore did.",
		}),
		feedResets: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tupl_feed_resets_total", Help: "Times the change feed broke and the cache was flushed.",
		}),
		feedRevision: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tupl_feed_revision", Help: "The newest revision the change feed has delivered.",
		}),
		compared: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "tupl_compared_checks_total",
			Help: "Checks that carried another system's decision, by outcome (agree, tupl_allows, tupl_denies or error), resource type and permission. A failed check has empty type and permission.",
		}, []string{"outcome", "resource_type", "permission"}),
		mismatchesUnlogged: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tupl_mismatches_unlogged_total",
			Help: "Disagreements with another system not written to the decision log: over mismatch_log_per_second, or with no decision log set.",
		}),
		swept: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "tupl_expired_swept_total", Help: "Expired relationships the expiry sweep deleted from the store.",
		}),
		sweepLag: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tupl_expiry_sweep_lag_seconds",
			Help: "After the last sweep, how long the oldest relationship it should have deleted has been due: 0 when it kept up.",
		}),
		sweepFinished: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "tupl_expiry_sweep_last_success_timestamp_seconds", Help: "When the expiry sweep last finished without an error, in Unix seconds.",
		}),
	}
	m.registry.MustRegister(m.checks, m.checkSeconds, m.cacheRequests, m.datastoreErrors, m.feedResets, m.feedRevision,
		m.compared, m.mismatchesUnlogged, m.swept, m.sweepLag, m.sweepFinished,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	if walks != nil {
		stat := func(f func(eval.WalkCacheStats) int64) func() float64 {
			return func() float64 { return float64(f(walks.Stats())) }
		}
		m.registry.MustRegister(
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "tupl_walk_cache_requests_total", Help: "Lookup pages that asked the walk cache, by outcome.", ConstLabels: prometheus.Labels{"outcome": "hit"},
			}, stat(func(s eval.WalkCacheStats) int64 { return s.Hits })),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "tupl_walk_cache_requests_total", Help: "Lookup pages that asked the walk cache, by outcome.", ConstLabels: prometheus.Labels{"outcome": "miss"},
			}, stat(func(s eval.WalkCacheStats) int64 { return s.Misses })),
			prometheus.NewCounterFunc(prometheus.CounterOpts{
				Name: "tupl_walk_cache_evictions_total", Help: "Walks dropped from the walk cache to make room.",
			}, stat(func(s eval.WalkCacheStats) int64 { return s.Evictions })),
			prometheus.NewGaugeFunc(prometheus.GaugeOpts{
				Name: "tupl_walk_cache_bytes", Help: "The walk cache's size, as it counts bytes.",
			}, stat(func(s eval.WalkCacheStats) int64 { return s.Bytes })),
		)
	}
	for _, r := range []string{"allowed", "denied", "error"} {
		m.checks.WithLabelValues(r)
	}
	for _, o := range []string{"hit", "miss"} {
		m.cacheRequests.WithLabelValues(o)
	}
	return m
}

func (m *metrics) handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}
