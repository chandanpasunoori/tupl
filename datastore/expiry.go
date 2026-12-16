package datastore

import (
	"context"
	"iter"
	"sync"
	"time"

	"github.com/chandanpasunoori/tupl/tuple"
)

// Unexpired reads a snapshot as it stands at one moment: relationships that
// have expired by then are left out, as if they weren't stored. It also
// records the earliest expiration still to come among every relationship it
// reads, so that what is computed from them can be kept until then and no
// longer. It is safe for concurrent use.
type Unexpired struct {
	r   Reader
	now time.Time

	mu     sync.Mutex
	next   tuple.Expiration
	caveat bool
}

// TouchedCaveat reports whether any relationship read so far had a caveat:
// what was computed from them may then depend on a request's context.
func (u *Unexpired) TouchedCaveat() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.caveat
}

// Live returns r read at now.
func Live(r Reader, now time.Time) *Unexpired {
	if u, ok := r.(*Unexpired); ok {
		r = u.r
	}
	return &Unexpired{r: r, now: now}
}

// Reader returns the reader u reads from, which leaves nothing out.
func (u *Unexpired) Reader() Reader { return u.r }

// Revision returns the snapshot's revision.
func (u *Unexpired) Revision() Revision { return u.r.Revision() }

// Schema returns the schema in effect at the snapshot.
func (u *Unexpired) Schema(ctx context.Context) (StoredSchema, error) { return u.r.Schema(ctx) }

// Now returns the moment the snapshot is read at.
func (u *Unexpired) Now() time.Time { return u.now }

// Next returns the earliest expiration after now among the relationships
// read so far, or zero if none of them expires.
func (u *Unexpired) Next() tuple.Expiration {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.next
}

func (u *Unexpired) note(e tuple.Expiration) {
	if e == 0 {
		return
	}
	u.mu.Lock()
	if u.next == 0 || e < u.next {
		u.next = e
	}
	u.mu.Unlock()
}

// QueryEach returns, for each filter in fs, the relationships that match it
// and haven't expired at now, in key order, read in one round trip when the
// store can. Like Query, it notes each one it returns.
func (u *Unexpired) QueryEach(ctx context.Context, fs []Filter) ([][]tuple.Relationship, error) {
	all, err := QueryEach(ctx, u.r, fs)
	if err != nil {
		return nil, err
	}
	for i, rels := range all {
		live := make([]tuple.Relationship, 0, len(rels))
		for _, r := range rels {
			if r.Expiration.Expired(u.now) {
				continue
			}
			u.noteRel(r)
			live = append(live, r)
		}
		all[i] = live
	}
	return all, nil
}

// noteRel records r's expiration, and whether it has a caveat.
func (u *Unexpired) noteRel(r tuple.Relationship) {
	u.note(r.Expiration)
	if r.Caveat.Name != "" {
		u.mu.Lock()
		u.caveat = true
		u.mu.Unlock()
	}
}

// Query yields the relationships that match f and haven't expired at now, in
// key order. A page's limit counts only those, so a page with expired
// relationships in it reads on past them.
func (u *Unexpired) Query(ctx context.Context, f Filter, p Page) iter.Seq2[tuple.Relationship, error] {
	return func(yield func(tuple.Relationship, error) bool) {
		after, left := p.After, p.Limit
		for {
			asked, read, last := left, 0, ""
			for r, err := range u.r.Query(ctx, f, Page{After: after, Limit: asked}) {
				if err != nil {
					yield(tuple.Relationship{}, err)
					return
				}
				read++
				last = r.String()
				if r.Expiration.Expired(u.now) {
					continue
				}
				u.noteRel(r)
				if !yield(r, nil) {
					return
				}
				if p.Limit > 0 {
					left--
				}
			}
			// Without a limit the store has yielded everything. With one,
			// stop when the page is full or the store ran out; otherwise
			// expired relationships took places, so read on after them.
			if p.Limit <= 0 || left == 0 || read < asked {
				return
			}
			after = last
		}
	}
}
