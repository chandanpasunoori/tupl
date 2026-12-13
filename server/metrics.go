package server

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

type metrics struct {
	registry        *prometheus.Registry
	checks          *prometheus.CounterVec
	checkSeconds    prometheus.Histogram
	cacheRequests   *prometheus.CounterVec
	datastoreErrors prometheus.Counter
	feedResets      prometheus.Counter
	feedRevision    prometheus.Gauge
}

func newMetrics() *metrics {
	m := &metrics{
		registry: prometheus.NewRegistry(),
		checks: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "zbar_checks_total", Help: "Checks answered, by result: allowed, denied or error.",
		}, []string{"result"}),
		checkSeconds: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "zbar_check_duration_seconds", Help: "Time to answer one check.",
			Buckets: prometheus.ExponentialBuckets(0.0001, 2, 16),
		}),
		cacheRequests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "zbar_check_cache_requests_total", Help: "Check cache lookups, by outcome: hit or miss.",
		}, []string{"outcome"}),
		datastoreErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "zbar_datastore_errors_total", Help: "Requests that failed because the datastore did.",
		}),
		feedResets: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "zbar_feed_resets_total", Help: "Times the change feed broke and the cache was flushed.",
		}),
		feedRevision: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "zbar_feed_revision", Help: "The newest revision the change feed has delivered.",
		}),
	}
	m.registry.MustRegister(m.checks, m.checkSeconds, m.cacheRequests, m.datastoreErrors, m.feedResets, m.feedRevision,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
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
