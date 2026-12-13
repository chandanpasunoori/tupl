// Package tuple defines objects, subjects and relationships and their
// canonical string form, type:id#relation@type:id[#relation], which is also a
// relationship's key. docs/schema.md gives the naming and id rules.
package tuple

import (
	"fmt"
	"strings"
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

// Relationship says that Subject has Relation on Resource.
type Relationship struct {
	Resource Object
	Relation string
	Subject  Subject
}

// String returns the canonical form, which is also the relationship's key.
func (r Relationship) String() string {
	return r.Resource.Type + ":" + r.Resource.ID + "#" + r.Relation + "@" + r.Subject.String()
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

// Parse parses a relationship in canonical form. A subject relation of ...
// means no relation.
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
	if strings.ContainsRune(subj, '[') {
		return fail("caveats and expiration are not supported yet")
	}
	sub, err := ParseSubject(subj)
	if err != nil {
		return fail("%v", err)
	}
	r := Relationship{Resource: Object{Type: resType, ID: resID}, Relation: rel, Subject: sub}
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
