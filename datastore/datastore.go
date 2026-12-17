// Package datastore defines how tupl stores relationships and schemas. Every
// backend passes datastore/conformance unchanged; docs/datastore.md has the
// contract.
package datastore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"strings"
	"time"

	"github.com/chandanpasunoori/tupl/tuple"
)

// Revision identifies a committed state of the store. Revision 0 is the empty
// store before any write.
type Revision uint64

// Datastore stores relationships and schema versions.
type Datastore interface {
	// Head returns the latest committed revision.
	Head(ctx context.Context) (Revision, error)
	// At returns a reader pinned to rev. A revision newer than the head or
	// older than the store's history fails each read with
	// ErrRevisionUnavailable.
	At(rev Revision) Reader
	// Write applies a set of updates atomically. With no updates it only
	// checks the conditions and returns the head.
	Write(ctx context.Context, req WriteRequest) (Revision, error)
	// Delete removes the relationships that match a filter.
	Delete(ctx context.Context, req DeleteRequest) (DeleteResult, error)
	// DeleteExpired removes, in one revision, up to limit live
	// relationships whose expiration has passed by before, the earliest
	// first. It reads its candidates before it writes, and deletes each one
	// only if it is still live and still expired by before then, so a Touch
	// that extended an expiration in between is never undone. With nothing
	// to delete it writes nothing and returns the head.
	DeleteExpired(ctx context.Context, before time.Time, limit int) (SweepResult, error)
	// WriteSchema stores a new schema version.
	WriteSchema(ctx context.Context, req SchemaWrite) (Revision, error)
	// Watch yields every change with a revision after after, in order, and
	// then waits for more until ctx is done. It ends with an error: ctx's,
	// ErrRevisionUnavailable when after is older than the history or newer
	// than the head, or ErrClosed.
	Watch(ctx context.Context, after Revision) iter.Seq2[Change, error]
	// ID identifies the stored data. It is made once, when the store is
	// created, and every handle on the same storage returns the same one.
	ID(ctx context.Context) (string, error)
	Close() error
}

// Reader reads the store at one revision.
type Reader interface {
	Revision() Revision
	// Query yields the relationships that match f, in key order, starting
	// after p.After and stopping after p.Limit results when it is positive.
	Query(ctx context.Context, f Filter, p Page) iter.Seq2[tuple.Relationship, error]
	// Schema returns the schema in effect at this revision. Its Revision is 0
	// when no schema has been written.
	Schema(ctx context.Context) (StoredSchema, error)
}

// BatchReader is a Reader that reads for several filters in one round trip.
// A store that answers each query over the network implements it; the
// package function QueryEach reads one filter at a time from a store that
// doesn't.
type BatchReader interface {
	Reader
	// QueryEach returns, for each filter in fs, every relationship that
	// matches it, in key order. A relationship that matches more than one
	// filter is in each of their lists.
	QueryEach(ctx context.Context, fs []Filter) ([][]tuple.Relationship, error)
}

// QueryEach returns, for each filter in fs, every relationship r holds
// that matches it, in key order: in one round trip when r is a BatchReader.
func QueryEach(ctx context.Context, r Reader, fs []Filter) ([][]tuple.Relationship, error) {
	if b, ok := r.(BatchReader); ok && len(fs) > 1 {
		return b.QueryEach(ctx, fs)
	}
	return QueryOneByOne(ctx, r, fs)
}

// QueryOneByOne answers QueryEach with one Query per filter. A BatchReader
// falls back on it when a batch is too big for one round trip.
func QueryOneByOne(ctx context.Context, r Reader, fs []Filter) ([][]tuple.Relationship, error) {
	out := make([][]tuple.Relationship, len(fs))
	for i, f := range fs {
		for rel, err := range r.Query(ctx, f, Page{}) {
			if err != nil {
				return nil, err
			}
			out[i] = append(out[i], rel)
		}
	}
	return out, nil
}

// Split sorts rels, which are in key order, into one list per filter in
// fs: each relationship goes to every filter it matches. A relationship is
// tried only against the filters that name its resource and relation, those
// that name its subject's type and id, and those that name neither.
func Split(fs []Filter, rels []tuple.Relationship) [][]tuple.Relationship {
	type res struct{ typ, id, rel string }
	type sub struct{ typ, id string }
	out := make([][]tuple.Relationship, len(fs))
	byRes := map[res][]int{}
	bySub := map[sub][]int{}
	var open []int
	for i, f := range fs {
		switch {
		case f.ResourceType != "" && f.ResourceID != "" && f.Relation != "":
			k := res{f.ResourceType, f.ResourceID, f.Relation}
			byRes[k] = append(byRes[k], i)
		case f.Subject != nil && f.Subject.ID != "":
			k := sub{f.Subject.Type, f.Subject.ID}
			bySub[k] = append(bySub[k], i)
		default:
			open = append(open, i)
		}
	}
	for _, r := range rels {
		for _, list := range [][]int{byRes[res{r.Resource.Type, r.Resource.ID, r.Relation}], bySub[sub{r.Subject.Type, r.Subject.ID}], open} {
			for _, i := range list {
				if fs[i].Matches(r) {
					out[i] = append(out[i], r)
				}
			}
		}
	}
	return out
}

// ValidateEach reports the first malformed filter in fs.
func ValidateEach(fs []Filter) error {
	for _, f := range fs {
		if err := f.Validate(); err != nil {
			return err
		}
	}
	return nil
}

// Page bounds a query. After is a relationship key; Limit 0 means no limit.
type Page struct {
	After string
	Limit int
}

// StoredSchema is a schema version and the revision that wrote it.
type StoredSchema struct {
	Text     string
	Revision Revision
}

// Op is a write operation.
type Op int

const (
	// Touch creates the relationship or leaves it in place.
	Touch Op = iota
	// Create creates the relationship and fails if it exists.
	Create
	// Delete removes the relationship if it exists.
	Delete
)

func (o Op) String() string {
	switch o {
	case Touch:
		return "touch"
	case Create:
		return "create"
	case Delete:
		return "delete"
	}
	return fmt.Sprintf("op(%d)", int(o))
}

// Update is one operation on one relationship.
type Update struct {
	Op  Op
	Rel tuple.Relationship
}

// Must says whether a condition's filter has to match.
type Must int

const (
	// Match requires at least one relationship to match.
	Match Must = iota
	// NoMatch requires that no relationship matches.
	NoMatch
)

// Precondition is a filter that must or must not match.
type Precondition struct {
	Filter Filter
	Must   Must
}

func (p Precondition) String() string {
	if p.Must == NoMatch {
		return "no relationship may match " + p.Filter.String()
	}
	return "a relationship must match " + p.Filter.String()
}

// WriteRequest is an atomic write. Preconditions are checked against the state
// before the write, Postconditions against the state the write produces; if
// any fails, nothing is written.
type WriteRequest struct {
	Updates        []Update
	Preconditions  []Precondition
	Postconditions []Precondition
	// IfSchema, when non-zero, makes the write fail with ErrSchemaChanged
	// unless the current schema was written at this revision.
	IfSchema Revision
	// Now is the moment the write happens at: a stored relationship that
	// has expired by then counts as absent, for Create, Touch and the
	// conditions. Zero means the time the write starts.
	Now time.Time
}

// At returns req.Now, or the current time when it is zero.
func (req WriteRequest) At() time.Time { return orNow(req.Now) }

func orNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now()
	}
	return t
}

// DeleteRequest deletes the relationships that match Filter, in key order.
// With Limit > 0 and more matches than Limit, it fails with ErrTooMany and
// deletes nothing, unless AllowPartial is set; then it deletes the first Limit
// and reports More. DryRun returns the same result and errors but writes
// nothing.
type DeleteRequest struct {
	Filter         Filter
	Limit          int
	AllowPartial   bool
	DryRun         bool
	Preconditions  []Precondition
	Postconditions []Precondition
	// Now is as in WriteRequest: relationships expired by then neither
	// match nor count.
	Now time.Time
}

// At returns req.Now, or the current time when it is zero.
func (req DeleteRequest) At() time.Time { return orNow(req.Now) }

// SweepResult reports a DeleteExpired. Revision is the head when nothing was
// deleted. Next is the earliest expiration among the live relationships
// still stored, zero when none expires; it is at or before the sweep's
// before when the limit stopped it.
type SweepResult struct {
	Revision Revision
	Count    int
	Next     tuple.Expiration
}

// ValidateSweep checks a DeleteExpired's limit.
func ValidateSweep(limit int) error {
	if limit <= 0 {
		return invalid("a sweep's limit must be positive, not %d", limit)
	}
	return nil
}

// DeleteResult reports a delete. Revision is the head when nothing was
// deleted.
type DeleteResult struct {
	Revision Revision
	Count    int
	More     bool
}

// SchemaWrite stores schema text. IfSchema is the revision of the schema the
// change was computed against, 0 when there is none; the write fails with
// ErrSchemaChanged if another schema was written since. Preconditions are
// checked in the same transaction, typically NoMatch filters for relationships
// the new schema would orphan.
type SchemaWrite struct {
	Text          string
	IfSchema      Revision
	Preconditions []Precondition
	// IfHead, when set, makes the write fail with ErrHeadMoved unless the
	// store's head is still IfHead: nothing was written since a read at it.
	IfHead Revision
}

// Change is what one revision did. Created and Deleted are in key order and
// list only real changes: touching an existing relationship is not one.
type Change struct {
	Revision Revision
	Created  []tuple.Relationship
	Deleted  []tuple.Relationship
	Schema   *string
}

// Filter selects relationships. Empty strings match anything. A filter must
// set All, ResourceType or Subject: an empty filter is an error, so nothing
// reads or deletes everything by accident.
type Filter struct {
	// All matches every relationship. It can't be combined with other fields
	// and isn't accepted by Delete.
	All          bool
	ResourceType string
	ResourceID   string
	Relation     string
	Subject      *SubjectFilter
}

// SubjectFilter selects subjects. Type is required. ID "" matches any id
// including the wildcard, and ID "*" matches only the wildcard. Relation nil
// matches any subject relation; a pointer to "" matches subjects without one.
// NonWildcard excludes the wildcard.
type SubjectFilter struct {
	Type        string
	ID          string
	Relation    *string
	NonWildcard bool
}

// Validate reports a malformed filter.
func (f Filter) Validate() error {
	if f.All {
		if f.ResourceType != "" || f.ResourceID != "" || f.Relation != "" || f.Subject != nil {
			return invalid("a filter with All can't set other fields")
		}
		return nil
	}
	if f.ResourceType == "" && f.Subject == nil {
		return invalid("empty filter: set a resource type, a subject, or All")
	}
	if f.ResourceType != "" {
		if err := tuple.ValidateType(f.ResourceType); err != nil {
			return invalid("filter resource %v", err)
		}
	}
	if f.ResourceID != "" {
		if f.ResourceType == "" {
			return invalid("filter has a resource id without a resource type")
		}
		if err := tuple.ValidateID(f.ResourceID); err != nil {
			return invalid("filter resource %v", err)
		}
	}
	if f.Relation != "" {
		if err := tuple.ValidateRelation(f.Relation); err != nil {
			return invalid("filter %v", err)
		}
	}
	if s := f.Subject; s != nil {
		if err := tuple.ValidateType(s.Type); err != nil {
			return invalid("filter subject %v", err)
		}
		if s.ID == tuple.Wildcard {
			if s.NonWildcard {
				return invalid("filter subject id * contradicts NonWildcard")
			}
			if s.Relation != nil && *s.Relation != "" {
				return invalid("filter subject * can't have a relation")
			}
		} else if s.ID != "" {
			if err := tuple.ValidateID(s.ID); err != nil {
				return invalid("filter subject %v", err)
			}
		}
		if s.Relation != nil && *s.Relation != "" {
			if err := tuple.ValidateRelation(*s.Relation); err != nil {
				return invalid("filter subject %v", err)
			}
		}
	}
	return nil
}

// Matches reports whether r matches f. It assumes f is valid.
func (f Filter) Matches(r tuple.Relationship) bool {
	if f.All {
		return true
	}
	if f.ResourceType != "" && r.Resource.Type != f.ResourceType ||
		f.ResourceID != "" && r.Resource.ID != f.ResourceID ||
		f.Relation != "" && r.Relation != f.Relation {
		return false
	}
	if s := f.Subject; s != nil {
		if r.Subject.Type != s.Type ||
			s.ID != "" && r.Subject.ID != s.ID ||
			s.Relation != nil && r.Subject.Relation != *s.Relation ||
			s.NonWildcard && r.Subject.ID == tuple.Wildcard {
			return false
		}
	}
	return true
}

func (f Filter) String() string {
	if f.All {
		return "{all}"
	}
	var parts []string
	add := func(k, v string) {
		if v != "" {
			parts = append(parts, k+"="+v)
		}
	}
	add("resource_type", f.ResourceType)
	add("resource_id", f.ResourceID)
	add("relation", f.Relation)
	if s := f.Subject; s != nil {
		add("subject_type", s.Type)
		add("subject_id", s.ID)
		if s.Relation != nil {
			if *s.Relation == "" {
				parts = append(parts, "subject_relation=none")
			} else {
				add("subject_relation", *s.Relation)
			}
		}
		if s.NonWildcard {
			parts = append(parts, "non_wildcard")
		}
	}
	return "{" + strings.Join(parts, " ") + "}"
}

var (
	// ErrInvalid marks a malformed request.
	ErrInvalid = errors.New("invalid request")
	// ErrAlreadyExists is returned by Create for a relationship that exists.
	ErrAlreadyExists = errors.New("relationship already exists")
	// ErrPrecondition is returned when a precondition or postcondition fails.
	// The error is a *ConditionError.
	ErrPrecondition = errors.New("condition failed")
	// ErrSchemaChanged is returned when IfSchema doesn't name the current
	// schema.
	ErrSchemaChanged = errors.New("schema changed")
	// ErrHeadMoved is returned when a schema write's IfHead isn't the head.
	ErrHeadMoved = errors.New("the store changed since it was read")
	// ErrTooMany is returned by Delete when more relationships match than
	// its limit allows.
	ErrTooMany = errors.New("more relationships match than the limit")
	// ErrRevisionUnavailable is returned for a revision newer than the head
	// or older than the store's history.
	ErrRevisionUnavailable = errors.New("revision unavailable")
	// ErrClosed is returned after Close.
	ErrClosed = errors.New("datastore closed")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Invalid returns an ErrInvalid error with a message.
func Invalid(format string, args ...any) error { return invalid(format, args...) }

// ConditionError says which condition failed.
type ConditionError struct {
	// Post is true for a postcondition.
	Post      bool
	Index     int
	Condition Precondition
}

func (e *ConditionError) Error() string {
	kind := "precondition"
	if e.Post {
		kind = "postcondition"
	}
	return fmt.Sprintf("%s %d failed: %s", kind, e.Index, e.Condition)
}

func (e *ConditionError) Unwrap() error { return ErrPrecondition }

// ValidateWrite checks a write request: valid relationships and operations,
// no relationship twice, valid condition filters.
func ValidateWrite(req WriteRequest) error {
	seen := make(map[string]bool, len(req.Updates))
	now := req.At()
	for _, u := range req.Updates {
		if u.Op != Touch && u.Op != Create && u.Op != Delete {
			return invalid("unknown operation %d", int(u.Op))
		}
		if err := u.Rel.Validate(); err != nil {
			return invalid("%s: %v", u.Rel, err)
		}
		k := u.Rel.String()
		if seen[k] {
			return invalid("relationship %s appears more than once in the request", k)
		}
		seen[k] = true
		if u.Op != Delete && u.Rel.Expiration.Expired(now) {
			return invalid("%s: its expiration has already passed", u.Rel.Full())
		}
	}
	return ValidateConditions(req.Preconditions, req.Postconditions)
}

// ValidateConditions checks condition filters.
func ValidateConditions(lists ...[]Precondition) error {
	for _, list := range lists {
		for _, p := range list {
			if p.Must != Match && p.Must != NoMatch {
				return invalid("unknown condition kind %d", int(p.Must))
			}
			if err := p.Filter.Validate(); err != nil {
				return err
			}
		}
	}
	return nil
}
