// Package tuple defines objects, subjects and relationships and their
// canonical string form, type:id#relation@type:id[#relation], which is also a
// relationship's key. docs/schema.md gives the naming and id rules.
package tuple

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Wildcard is the subject id that stands for every subject of a type.
const Wildcard = "*"

// Ellipsis is accepted as a subject relation and means no relation.
const Ellipsis = "..."

const (
	maxNameLen = 64
	maxTypeLen = 128
	maxIDLen   = 1024
)

// Object is a typed object, such as document:readme.
type Object struct {
	Type string
	ID   string
}

func (o Object) String() string { return o.Type + ":" + o.ID }

// Subject is a typed subject: an object (user:alice), every object of a type
// (user:*), or the subjects that hold a relation on an object (team:eng#member).
type Subject struct {
	Type     string
	ID       string
	Relation string
}

func (s Subject) String() string {
	if s.Relation == "" {
		return s.Type + ":" + s.ID
	}
	return s.Type + ":" + s.ID + "#" + s.Relation
}

// IsWildcard reports whether s is type:*.
func (s Subject) IsWildcard() bool { return s.ID == Wildcard && s.Relation == "" }

// Object returns the object part of s.
func (s Subject) Object() Object { return Object{Type: s.Type, ID: s.ID} }

// Relationship says that Subject has Relation on Resource, until Expiration
// when it has one.
type Relationship struct {
	Resource Object
	Relation string
	Subject  Subject
	// Expiration, when set, is when the relationship stops counting. It
	// isn't part of the key: a relationship has one expiration at a time.
	Expiration Expiration
	// Caveat, when set, is the condition the relationship holds under. It
	// isn't part of the key either.
	Caveat Caveat
}

// Caveat names a schema caveat and the context stored with it: a JSON
// object in canonical form (see CanonicalContext), or empty for none. It is
// strings, not a map, so that relationships compare with ==.
type Caveat struct {
	Name    string
	Context string
}

// IsZero reports whether no caveat is set.
func (c Caveat) IsZero() bool { return c.Name == "" && c.Context == "" }

// MaxContextBytes bounds a caveat's context, stored or sent with a request.
const MaxContextBytes = 4096

// CanonicalContext returns a JSON object in canonical form: compact, with
// its keys sorted and its numbers as written. It refuses anything else, and
// anything over MaxContextBytes either way.
func CanonicalContext(text string) (string, error) {
	if len(text) > MaxContextBytes {
		return "", fmt.Errorf("the caveat context has %d bytes; the limit is %d", len(text), MaxContextBytes)
	}
	d := json.NewDecoder(strings.NewReader(text))
	d.UseNumber()
	var v map[string]any
	if err := d.Decode(&v); err != nil || v == nil {
		return "", fmt.Errorf("the caveat context must be a JSON object: %s", strings.TrimSpace(text))
	}
	if d.More() {
		return "", fmt.Errorf("the caveat context has text after its JSON object")
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	if len(b) > MaxContextBytes {
		return "", fmt.Errorf("the caveat context has %d bytes; the limit is %d", len(b), MaxContextBytes)
	}
	return string(b), nil
}

// ContextMap decodes the stored context, numbers as json.Number; empty for
// none.
func (c Caveat) ContextMap() (map[string]any, error) {
	m := map[string]any{}
	if c.Context == "" {
		return m, nil
	}
	d := json.NewDecoder(strings.NewReader(c.Context))
	d.UseNumber()
	if err := d.Decode(&m); err != nil {
		return nil, fmt.Errorf("caveat %s: its context: %w", c.Name, err)
	}
	return m, nil
}

// Validate checks the caveat's name and that its context is canonical.
func (c Caveat) Validate() error {
	if c.IsZero() {
		return nil
	}
	if err := ValidateType(c.Name); err != nil {
		return fmt.Errorf("caveat %w", err)
	}
	if c.Name == "expiration" {
		return fmt.Errorf("a caveat can't be named expiration")
	}
	if c.Context != "" {
		canon, err := CanonicalContext(c.Context)
		if err != nil {
			return err
		}
		if canon != c.Context {
			return fmt.Errorf("the caveat context isn't in canonical form; use CanonicalContext")
		}
	}
	return nil
}

// String writes the caveat as a relationship's suffix: [name] or
// [name:{context}].
func (c Caveat) String() string {
	if c.IsZero() {
		return ""
	}
	if c.Context == "" {
		return "[" + c.Name + "]"
	}
	return "[" + c.Name + ":" + c.Context + "]"
}

// String returns the canonical form without the expiration, which is also
// the relationship's key.
func (r Relationship) String() string {
	return r.Resource.Type + ":" + r.Resource.ID + "#" + r.Relation + "@" + r.Subject.String()
}

// Full returns the canonical form with the caveat and the expiration, as
// Parse reads it: type:id#relation@subject[name:{context}][expiration:...].
func (r Relationship) Full() string {
	s := r.String() + r.Caveat.String()
	if r.Expiration != 0 {
		s += "[expiration:" + r.Expiration.String() + "]"
	}
	return s
}

// Expiration is when a relationship stops counting, in microseconds since
// the Unix epoch. Zero means never. It is a number, not a time.Time, so that
// relationships compare with == and store alike everywhere.
type Expiration int64

// ExpiresAt returns the expiration at t, to the microsecond.
func ExpiresAt(t time.Time) Expiration { return Expiration(t.UnixMicro()) }

// Time returns the expiration as a time in UTC; the zero time for none.
func (e Expiration) Time() time.Time {
	if e == 0 {
		return time.Time{}
	}
	return time.UnixMicro(int64(e)).UTC()
}

// String returns the expiration in RFC 3339, in UTC, with as many fractional
// digits as it needs.
func (e Expiration) String() string { return e.Time().Format(time.RFC3339Nano) }

// Expired reports whether the expiration has passed at now. Zero never does.
func (e Expiration) Expired(now time.Time) bool { return e != 0 && int64(e) <= now.UnixMicro() }

// The range of expirations: after the epoch, and before the year 10000,
// which RFC 3339 can't write.
const maxExpiration = Expiration(253402300799999999)

// ParseExpiration parses an RFC 3339 time with a zone, to the microsecond.
func ParseExpiration(s string) (Expiration, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0, fmt.Errorf("invalid expiration %q: want an RFC 3339 time such as 2026-12-31T00:00:00Z", s)
	}
	if t.Nanosecond()%1000 != 0 {
		return 0, fmt.Errorf("invalid expiration %q: at most 6 fractional digits", s)
	}
	e := ExpiresAt(t)
	if err := e.Validate(); err != nil {
		return 0, err
	}
	return e, nil
}

// Validate checks that the expiration is unset or within the range RFC 3339
// can write, after the epoch.
func (e Expiration) Validate() error {
	if e < 0 || e > maxExpiration {
		return fmt.Errorf("expiration %d is out of range: it must be after 1970 and before the year 10000", int64(e))
	}
	return nil
}

// Validate checks every part of r against the naming and id rules.
func (r Relationship) Validate() error {
	if err := ValidateType(r.Resource.Type); err != nil {
		return fmt.Errorf("resource %w", err)
	}
	if err := ValidateID(r.Resource.ID); err != nil {
		return fmt.Errorf("resource %w", err)
	}
	if err := ValidateRelation(r.Relation); err != nil {
		return err
	}
	if err := r.Expiration.Validate(); err != nil {
		return err
	}
	if err := r.Caveat.Validate(); err != nil {
		return err
	}
	return r.Subject.Validate()
}

// Validate checks the subject's type, id and relation.
func (s Subject) Validate() error {
	if err := ValidateType(s.Type); err != nil {
		return fmt.Errorf("subject %w", err)
	}
	if s.ID == Wildcard {
		if s.Relation != "" {
			return fmt.Errorf("subject %s:*#%s: a wildcard subject can't have a relation", s.Type, s.Relation)
		}
		return nil
	}
	if err := ValidateID(s.ID); err != nil {
		return fmt.Errorf("subject %w", err)
	}
	if s.Relation != "" {
		if err := ValidateRelation(s.Relation); err != nil {
			return fmt.Errorf("subject %w", err)
		}
	}
	return nil
}

// Validate checks the object's type and id.
func (o Object) Validate() error {
	if err := ValidateType(o.Type); err != nil {
		return err
	}
	return ValidateID(o.ID)
}

// ValidateType checks a type name such as user or acme/user.
func ValidateType(t string) error {
	if t == "" {
		return fmt.Errorf("type is empty")
	}
	if len(t) > maxTypeLen {
		return fmt.Errorf("type %q is longer than %d bytes", t, maxTypeLen)
	}
	for seg := range strings.SplitSeq(t, "/") {
		if !IsName(seg) {
			return fmt.Errorf("type %q is not valid: use lowercase letters, digits and _, starting with a letter, with optional prefix/", t)
		}
	}
	return nil
}

// ValidateRelation checks a relation or permission name.
func ValidateRelation(r string) error {
	if !IsName(r) {
		return fmt.Errorf("relation %q is not valid: use lowercase letters, digits and _, starting with a letter", r)
	}
	return nil
}

// ValidateID checks an object id. The wildcard is not an object id.
func ValidateID(id string) error {
	if id == "" {
		return fmt.Errorf("id is empty")
	}
	if len(id) > maxIDLen {
		return fmt.Errorf("id is longer than %d bytes", maxIDLen)
	}
	for i := 0; i < len(id); i++ {
		if !idChar(id[i]) {
			return fmt.Errorf("id %q has a character that isn't allowed: %q", id, rune(id[i]))
		}
	}
	return nil
}

// IsName reports whether s is a valid name: a lowercase letter followed by
// lowercase letters, digits and underscores, at most 64 bytes.
func IsName(s string) bool {
	if s == "" || len(s) > maxNameLen || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
			return false
		}
	}
	return true
}

func idChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '_', '-', '.', '@', '+', '=', '/', '|', ':', '~', '%':
		return true
	}
	return false
}

// Parse parses a relationship in canonical form, with an expiration when it
// ends in [expiration:<RFC 3339 time>]. A subject relation of ... means no
// relation.
func Parse(s string) (Relationship, error) {
	fail := func(msg string, args ...any) (Relationship, error) {
		return Relationship{}, fmt.Errorf("invalid relationship %q: %s", s, fmt.Sprintf(msg, args...))
	}
	resType, rest, ok := strings.Cut(s, ":")
	if !ok {
		return fail("expected type:id#relation@subject")
	}
	resID, rest, ok := strings.Cut(rest, "#")
	if !ok {
		return fail("missing #relation")
	}
	rel, subj, ok := strings.Cut(rest, "@")
	if !ok {
		return fail("missing @subject")
	}
	var exp Expiration
	var cav Caveat
	if base, suffix, ok := strings.Cut(subj, "["); ok {
		var err error
		if cav, exp, err = parseSuffixes("[" + suffix); err != nil {
			return fail("%v", err)
		}
		subj = base
	}
	sub, err := ParseSubject(subj)
	if err != nil {
		return fail("%v", err)
	}
	r := Relationship{Resource: Object{Type: resType, ID: resID}, Relation: rel, Subject: sub, Expiration: exp, Caveat: cav}
	if err := r.Validate(); err != nil {
		return fail("%v", err)
	}
	return r, nil
}

// ParseObject parses type:id.
func ParseObject(s string) (Object, error) {
	t, id, ok := strings.Cut(s, ":")
	if !ok {
		return Object{}, fmt.Errorf("invalid object %q: expected type:id", s)
	}
	o := Object{Type: t, ID: id}
	if err := o.Validate(); err != nil {
		return Object{}, fmt.Errorf("invalid object %q: %w", s, err)
	}
	return o, nil
}

// ParseSubject parses type:id, type:* or type:id#relation.
func ParseSubject(s string) (Subject, error) {
	t, rest, ok := strings.Cut(s, ":")
	if !ok {
		return Subject{}, fmt.Errorf("invalid subject %q: expected type:id", s)
	}
	id, rel, _ := strings.Cut(rest, "#")
	if rel == Ellipsis {
		rel = ""
	} else if rel == "" && strings.HasSuffix(rest, "#") {
		return Subject{}, fmt.Errorf("invalid subject %q: empty relation after #", s)
	}
	sub := Subject{Type: t, ID: id, Relation: rel}
	if err := sub.Validate(); err != nil {
		return Subject{}, fmt.Errorf("invalid subject %q: %w", s, err)
	}
	return sub, nil
}

// MustParse is Parse for literals in tests and examples; it panics on error.
func MustParse(s string) Relationship {
	r, err := Parse(s)
	if err != nil {
		panic(err)
	}
	return r
}

// parseSuffixes reads what follows a subject: [name], [name:{context}] and
// [expiration:<RFC 3339 time>], each at most once, in either order. The
// context is a JSON object, which may itself hold brackets.
func parseSuffixes(s string) (Caveat, Expiration, error) {
	var cav Caveat
	var exp Expiration
	for s != "" {
		if s[0] != '[' {
			return cav, exp, fmt.Errorf("expected [ after the subject, found %q", s)
		}
		end := strings.IndexAny(s, ":]")
		if end < 0 {
			return cav, exp, fmt.Errorf("unterminated suffix %q", s)
		}
		name := s[1:end]
		var value string
		if s[end] == ':' {
			rest := s[end+1:]
			n := len(rest)
			if name != "expiration" && strings.HasPrefix(rest, "{") {
				n = jsonObjectEnd(rest)
			} else if i := strings.IndexByte(rest, ']'); i >= 0 {
				n = i
			}
			if n < 0 || n >= len(rest) || rest[n] != ']' {
				return cav, exp, fmt.Errorf("unterminated suffix: [%s has no closing ]", name)
			}
			value, s = rest[:n], rest[n+1:]
		} else {
			s = s[end+1:]
		}
		switch name {
		case "expiration":
			if exp != 0 {
				return cav, exp, fmt.Errorf("two expirations")
			}
			e, err := ParseExpiration(value)
			if err != nil {
				return cav, exp, err
			}
			if e == 0 {
				return cav, exp, fmt.Errorf("an expiration at the epoch means none; leave it out")
			}
			exp = e
		default:
			if !cav.IsZero() {
				return cav, exp, fmt.Errorf("two caveats, %s and %s: a relationship has at most one", cav.Name, name)
			}
			if err := ValidateType(name); err != nil {
				return cav, exp, fmt.Errorf("caveat %w", err)
			}
			cav.Name = name
			if value != "" {
				canon, err := CanonicalContext(value)
				if err != nil {
					return cav, exp, err
				}
				cav.Context = canon
			}
		}
	}
	return cav, exp, nil
}

// jsonObjectEnd returns the index just past the JSON object at the start of
// s, skipping braces inside strings, or -1 if it doesn't close.
func jsonObjectEnd(s string) int {
	depth, inString, escaped := 0, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inString && escaped:
			escaped = false
		case inString && c == '\\':
			escaped = true
		case inString && c == '"':
			inString = false
		case inString:
		case c == '"':
			inString = true
		case c == '{':
			depth++
		case c == '}':
			if depth--; depth == 0 {
				return i + 1
			}
		}
	}
	return -1
}
