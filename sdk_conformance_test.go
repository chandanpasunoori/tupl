package tupl_test

import (
	"testing"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/datastore/memory"
	"github.com/chandanpasunoori/tupl/sdk/conformance"
)

// The SDK conformance cases, run against the embedded engine. The client
// package runs the same files against a server.
func TestSDKConformance(t *testing.T) {
	conformance.Run(t, conformance.Target{Name: "embedded", Open: func(t *testing.T, c conformance.Case) conformance.Opened {
		ds := memory.New()
		t.Cleanup(func() { _ = ds.Close() })
		limits := tupl.WithLimits(c.Limits["max-depth"], c.Limits["max-work"])
		// The engine has no keys and no metrics: cases that depend on
		// them say so in their skip lists.
		return conformance.Opened{API: func(_ string, n int) tupl.API { return tupl.New(ds, tupl.WithPageSize(n), limits) }}
	}})
}
