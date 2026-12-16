// Package migrate holds the tools for moving an application's access
// control to tupl safely: replaying another system's recorded decisions
// against tupl, and comparing two sources of access exhaustively. They run
// on a snapshot in memory, never on a production server's time.
package migrate

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"strings"

	"github.com/chandanpasunoori/tupl"
	"github.com/chandanpasunoori/tupl/tuple"
)

// maxLine is the longest line a record or listing file may have.
const maxLine = 1 << 20

// Record is one decision another system made: whether Subject had
// Permission on Resource.
type Record struct {
	Line    int
	Check   tupl.CheckRequest
	Allowed bool
}

// Access is one subject's permission on one resource: a line of a listing.
type Access struct {
	Line  int
	Check tupl.CheckRequest
}

// ReadRecords yields the records in r, one per line, as it reads them:
//
//	document:readme#view@user:alice allow
//	document:readme#view@user:alice allow {"user_ip": "10.0.0.1"}
//	{"resource": "document:readme", "permission": "view", "subject": "user:alice", "allowed": true}
//	{"resource": "document:readme", "permission": "view", "subject": "user:alice", "allowed": true, "context": {"user_ip": "10.0.0.1"}}
//
// A context, a JSON object, gives caveats' parameters as the old system's
// request had them. tupl's answer counts as allowed only when it is: a
// conditional one, resting on a caveat the context doesn't decide, is not.
//
// Blank lines and lines starting with // are skipped. The first bad line
// ends it with an error that names the line.
func ReadRecords(r io.Reader) iter.Seq2[Record, error] {
	return func(yield func(Record, error) bool) {
		for l, err := range lines(r) {
			if err != nil {
				yield(Record{}, err)
				return
			}
			rec, err := parseRecord(l.text)
			if err != nil {
				yield(Record{}, fmt.Errorf("line %d: %w", l.n, err))
				return
			}
			rec.Line = l.n
			if !yield(rec, nil) {
				return
			}
		}
	}
}

// ReadListing yields the accesses in r, one per line, each in the form of a
// record without its decision. A listing is complete: what it doesn't list,
// for the types and permissions it mentions, is denied.
func ReadListing(r io.Reader) iter.Seq2[Access, error] {
	return func(yield func(Access, error) bool) {
		for l, err := range lines(r) {
			if err != nil {
				yield(Access{}, err)
				return
			}
			c, err := parseAccess(l.text)
			if err != nil {
				yield(Access{}, fmt.Errorf("line %d: %w", l.n, err))
				return
			}
			if !yield(Access{Line: l.n, Check: c}, nil) {
				return
			}
		}
	}
}

type line struct {
	n    int
	text string
}

// lines yields the numbered lines of r that aren't blank or comments.
func lines(r io.Reader) iter.Seq2[line, error] {
	return func(yield func(line, error) bool) {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), maxLine)
		n := 0
		for sc.Scan() {
			n++
			text := strings.TrimSpace(sc.Text())
			if text == "" || strings.HasPrefix(text, "//") {
				continue
			}
			if !yield(line{n, text}, nil) {
				return
			}
		}
		if err := sc.Err(); err != nil {
			yield(line{}, fmt.Errorf("line %d: %w", n+1, err))
		}
	}
}

func parseRecord(line string) (Record, error) {
	if strings.HasPrefix(line, "{") {
		var j struct {
			Resource, Permission, Subject *string
			Allowed                       *bool
			Context                       map[string]any
		}
		if err := strictJSON(line, &j); err != nil {
			return Record{}, err
		}
		if j.Allowed == nil {
			return Record{}, fmt.Errorf(`no "allowed"`)
		}
		c, err := checkOf(j.Resource, j.Permission, j.Subject)
		c.Context = j.Context
		return Record{Check: c, Allowed: *j.Allowed}, err
	}
	check, rest, _ := strings.Cut(line, " ")
	decision, ctxText, _ := strings.Cut(strings.TrimSpace(rest), " ")
	if strings.ContainsAny(check, " \t") || strings.TrimSpace(decision) == "" {
		return Record{}, fmt.Errorf("want resource#permission@subject and allow or deny")
	}
	var allowed bool
	switch decision {
	case "allow":
		allowed = true
	case "deny":
	default:
		return Record{}, fmt.Errorf("the decision is %q; want allow or deny", decision)
	}
	c, err := parseCheck(check)
	if err != nil {
		return Record{}, err
	}
	if ctxText = strings.TrimSpace(ctxText); ctxText != "" {
		d := json.NewDecoder(strings.NewReader(ctxText))
		d.UseNumber()
		if err := d.Decode(&c.Context); err != nil || c.Context == nil || d.More() {
			return Record{}, fmt.Errorf("after the decision, want a context: a JSON object")
		}
	}
	return Record{Check: c, Allowed: allowed}, nil
}

func parseAccess(line string) (tupl.CheckRequest, error) {
	if strings.HasPrefix(line, "{") {
		var j struct{ Resource, Permission, Subject *string }
		if err := strictJSON(line, &j); err != nil {
			return tupl.CheckRequest{}, err
		}
		return checkOf(j.Resource, j.Permission, j.Subject)
	}
	if fields := strings.Fields(line); len(fields) != 1 {
		return tupl.CheckRequest{}, fmt.Errorf("want resource#permission@subject alone, got %d fields", len(fields))
	}
	return parseCheck(line)
}

func strictJSON(line string, v any) error {
	d := json.NewDecoder(bytes.NewReader([]byte(line)))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return fmt.Errorf("bad JSON: %w", err)
	}
	if d.More() {
		return fmt.Errorf("bad JSON: more after the object")
	}
	return nil
}

func checkOf(resource, permission, subject *string) (tupl.CheckRequest, error) {
	if resource == nil || permission == nil || subject == nil {
		return tupl.CheckRequest{}, fmt.Errorf(`want "resource", "permission" and "subject"`)
	}
	return parseCheck(*resource + "#" + *permission + "@" + *subject)
}

// parseCheck reads resource#permission@subject, in the syntax of a
// relationship.
func parseCheck(s string) (tupl.CheckRequest, error) {
	r, err := tuple.Parse(s)
	if err != nil {
		return tupl.CheckRequest{}, err
	}
	if r.Subject.IsWildcard() {
		return tupl.CheckRequest{}, fmt.Errorf("%s: the subject is a wildcard; name one subject", s)
	}
	return tupl.CheckRequest{Resource: r.Resource, Permission: r.Relation, Subject: r.Subject}, nil
}
