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
	Time       time.Time `json:"time"`
	RequestID  string    `json:"request_id"`
	Key        string    `json:"key"`
	Resource   string    `json:"resource"`
	Permission string    `json:"permission"`
	Subject    string    `json:"subject"`
	Allowed    bool      `json:"allowed"`
	// LegacyAllowed is the other system's decision, when the check carried
	// one; Outcome compares the two, and Cause says why zbar decided as it
	// did when they disagree.
	LegacyAllowed *bool  `json:"legacy_allowed,omitempty"`
	Outcome       string `json:"outcome,omitempty"`
	Cause         string `json:"cause,omitempty"`
	Error         string `json:"error,omitempty"`
	Revision      string `json:"revision"`
	Cached        bool   `json:"cached"`
	Micros        int64  `json:"duration_us"`
	Explanation   string `json:"explanation,omitempty"`
}

// on reports whether decisions are logged at all.
func (d *decisions) on() bool { return d.w != nil }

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

// limiter admits up to rate events a second, in bursts of up to a second's
// worth (at least one). A rate of 0 or less admits none.
type limiter struct {
	mu     sync.Mutex
	rate   float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newLimiter(rate float64) *limiter {
	l := &limiter{rate: rate, tokens: max(rate, 1), now: time.Now}
	l.last = l.now()
	return l
}

func (l *limiter) allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rate <= 0 {
		return false
	}
	// A clock that steps back adds nothing.
	t := l.now()
	l.tokens = min(max(l.rate, 1), l.tokens+max(0, t.Sub(l.last).Seconds())*l.rate)
	l.last = t
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}
