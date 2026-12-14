package zbar_test

import (
	"testing"

	"example.com/zbar"
	"example.com/zbar/datastore/memory"
	"example.com/zbar/sdk/conformance"
)

// The SDK conformance cases, run against the embedded engine. The client
// package runs the same files against a server.
func TestSDKConformance(t *testing.T) {
	conformance.Run(t, conformance.Target{Name: "embedded", Open: func(t *testing.T, c conformance.Case) func(string, int) zbar.API {
		ds := memory.New()
		t.Cleanup(func() { _ = ds.Close() })
		limits := zbar.WithLimits(c.Limits["max-depth"], c.Limits["max-work"])
		// The engine has no keys: cases that depend on them say so in
		// their skip lists.
		return func(_ string, n int) zbar.API { return zbar.New(ds, zbar.WithPageSize(n), limits) }
	}})
}
