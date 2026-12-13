package server

import (
	"encoding/json"
	"io"
	"math/rand/v2"
	"sync"
	"time"
)

// decisions writes sampled check decisions, denials included, as JSON lines.
// A refusal that is never logged can't be monitored.
type decisions struct {
	w               io.Writer
	allowed, denied float64
	mu              sync.Mutex
	sample          func() float64
}

func newDecisions(w io.Writer, allowed, denied float64) *decisions {
	return &decisions{w: w, allowed: allowed, denied: denied, sample: rand.Float64}
}

// Decision is one logged check.
type Decision struct {
	Time        time.Time `json:"time"`
	RequestID   string    `json:"request_id"`
	Key         string    `json:"key"`
	Resource    string    `json:"resource"`
	Permission  string    `json:"permission"`
	Subject     string    `json:"subject"`
	Allowed     bool      `json:"allowed"`
	Error       string    `json:"error,omitempty"`
	Revision    string    `json:"revision"`
	Cached      bool      `json:"cached"`
	Micros      int64     `json:"duration_us"`
	Explanation string    `json:"explanation,omitempty"`
}

// wants reports whether to log a decision, sampling allowed and denied ones
// at their own rates. Errors are always logged.
func (d *decisions) wants(allowed bool, err error) bool {
	if d.w == nil {
		return false
	}
	if err != nil {
		return true
	}
	rate := d.denied
	if allowed {
		rate = d.allowed
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.sample() < rate
}

func (d *decisions) write(e Decision) {
	b, err := json.Marshal(e)
	if err != nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	_, _ = d.w.Write(append(b, '\n'))
}
