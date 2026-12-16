package migrate

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// Directions of a difference. Replay compares another system's records
// (the legacy side) with tupl; Compare compares source A with source B.
const (
	TuplAllows = "tupl_allows" // replay: tupl allows what the records deny
	TuplDenies = "tupl_denies" // replay: tupl denies what the records allow
	OnlyA      = "only_a"      // compare: A allows, B denies
	OnlyB      = "only_b"      // compare: B allows, A denies
	Failed     = "error"       // tupl couldn't answer
)

// Report is what Replay or Compare found.
type Report struct {
	Kind string `json:"kind"` // replay or compare
	A    string `json:"a"`
	B    string `json:"b"`
	// Now is the moment expirations were judged at.
	Now time.Time `json:"now"`
	// Total counts records replayed, or for Compare the accesses either
	// side allows. Agree and Differ split them, and Errors counts those
	// tupl couldn't answer.
	Total  int `json:"total"`
	Agree  int `json:"agree"`
	Differ int `json:"differ"`
	Errors int `json:"errors"`
	// AllowedA and AllowedB count each side's accesses, for Compare.
	AllowedA int `json:"allowed_a,omitempty"`
	AllowedB int `json:"allowed_b,omitempty"`
	// Subjects counts the subjects Compare enumerated.
	Subjects int `json:"subjects,omitempty"`
	// OnlyInA and OnlyInB are the type#permission pairs only one side
	// has, which Compare doesn't compare.
	OnlyInA    []string    `json:"only_in_a,omitempty"`
	OnlyInB    []string    `json:"only_in_b,omitempty"`
	Groups     []*Group    `json:"groups"`
	Control    Control     `json:"control"`
	CrossCheck *CrossCheck `json:"cross_check,omitempty"`
}

// Group is the differences that share a direction, a resource type, a
// permission and a cause.
type Group struct {
	Direction    string `json:"direction"`
	ResourceType string `json:"resource_type"`
	Permission   string `json:"permission"`
	// Cause is the allowing side's reason, as eval.Evaluator.Cause words
	// it, or for an error its kind. Denial is the denying side's, when it
	// is a snapshot: in Compare, or in Replay when tupl denies.
	Cause    string    `json:"cause"`
	Denial   string    `json:"denial,omitempty"`
	Count    int       `json:"count"`
	Examples []Example `json:"examples"`
}

// Example is one difference of a group.
type Example struct {
	Line     int    `json:"line,omitempty"`
	Subject  string `json:"subject"`
	Resource string `json:"resource"`
}

// Control is the run that proves the comparison can fail: the same
// comparison against a side with every permission stripped, which must
// differ exactly where the other side allows.
type Control struct {
	Expected int `json:"expected"`
	Found    int `json:"found"`
}

// CrossCheck is a sample of replayed records checked on the server the
// snapshot came from, at the snapshot's revision, which must agree.
type CrossCheck struct {
	Revision string `json:"revision"`
	Sampled  int    `json:"sampled"`
	Agreed   int    `json:"agreed"`
}

// groups collects differences into groups.
type groups struct {
	examples int
	byKey    map[[5]string]*Group
	order    []*Group
}

func newGroups(examples int) *groups {
	return &groups{examples: examples, byKey: map[[5]string]*Group{}}
}

func (g *groups) add(direction, typ, perm, cause, denial string, ex Example) {
	g.merge(&Group{Direction: direction, ResourceType: typ, Permission: perm, Cause: cause, Denial: denial, Count: 1, Examples: []Example{ex}})
}

// merge adds a group's count, and as many of its examples as there's room
// for, to the group with its key.
func (g *groups) merge(from *Group) {
	k := [5]string{from.Direction, from.ResourceType, from.Permission, from.Cause, from.Denial}
	gr := g.byKey[k]
	if gr == nil {
		gr = &Group{Direction: from.Direction, ResourceType: from.ResourceType, Permission: from.Permission, Cause: from.Cause, Denial: from.Denial, Examples: []Example{}}
		g.byKey[k] = gr
		g.order = append(g.order, gr)
	}
	gr.Count += from.Count
	for _, ex := range from.Examples {
		if len(gr.Examples) == g.examples {
			break
		}
		gr.Examples = append(gr.Examples, ex)
	}
}

// inOrder returns the groups in the order they were first added.
func (g *groups) inOrder() []*Group { return g.order }

// count totals the differences of a report in one direction.
func count(r *Report, direction string) int {
	if r == nil {
		return 0
	}
	n := 0
	for _, g := range r.Groups {
		if g.Direction == direction {
			n += g.Count
		}
	}
	return n
}

// directionOrder puts the differences that widen access first.
var directionOrder = map[string]int{TuplAllows: 0, OnlyB: 0, OnlyA: 1, TuplDenies: 1, Failed: 2}

// sorted returns the groups by direction, then largest first.
func (g *groups) sorted() []*Group {
	out := make([]*Group, 0, len(g.byKey))
	for _, gr := range g.byKey {
		out = append(out, gr)
	}
	slices.SortFunc(out, func(a, b *Group) int {
		return cmp.Or(
			cmp.Compare(directionOrder[a.Direction], directionOrder[b.Direction]),
			cmp.Compare(b.Count, a.Count),
			cmp.Compare(a.ResourceType, b.ResourceType),
			cmp.Compare(a.Permission, b.Permission),
			cmp.Compare(a.Cause, b.Cause),
			cmp.Compare(a.Denial, b.Denial),
		)
	})
	return out
}

// WriteJSON writes the report as one JSON object.
func (r *Report) WriteJSON(w io.Writer) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(r)
}

// WriteText writes the report for a person to read.
func (r *Report) WriteText(w io.Writer) error {
	var b strings.Builder
	if r.Kind == "replay" {
		fmt.Fprintf(&b, "replayed %d records of %s against %s: %d agree, %d differ, %d errors\n",
			r.Total, r.A, r.B, r.Agree, r.Differ, r.Errors)
	} else {
		fmt.Fprintf(&b, "compared %s (A) with %s (B) over %d subjects: A allows %d, B allows %d; %d agree, %d differ, %d errors\n",
			r.A, r.B, r.Subjects, r.AllowedA, r.AllowedB, r.Agree, r.Differ, r.Errors)
	}
	fmt.Fprintf(&b, "expirations judged at %s\n", r.Now.Format(time.RFC3339Nano))
	if r.Kind != "replay" {
		if len(r.OnlyInA) > 0 {
			fmt.Fprintf(&b, "only A has, not compared: %s\n", strings.Join(r.OnlyInA, " "))
		}
		if len(r.OnlyInB) > 0 {
			fmt.Fprintf(&b, "only B has, not compared: %s\n", strings.Join(r.OnlyInB, " "))
		}
	}
	writeGroups(&b, r.Groups, map[string]string{
		TuplAllows: "tupl allows, the records deny",
		TuplDenies: "tupl denies, the records allow",
		OnlyA:      "A allows, B denies",
		OnlyB:      "B allows, A denies",
		Failed:     "tupl couldn't answer",
	})
	fmt.Fprintf(&b, "control, every permission stripped: %d differences, as there must be %d\n", r.Control.Found, r.Control.Expected)
	if c := r.CrossCheck; c != nil {
		fmt.Fprintf(&b, "cross-check on the server at %s: %d of %d sampled records agree\n", c.Revision, c.Agreed, c.Sampled)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// writeGroups writes groups under a heading for each direction, from
// titles, with each direction's total; a direction without a title is left
// out.
func writeGroups(b *strings.Builder, groups []*Group, titles map[string]string) {
	last := ""
	for _, g := range groups {
		title, ok := titles[g.Direction]
		if !ok {
			continue
		}
		if g.Direction != last {
			n := 0
			for _, h := range groups {
				if h.Direction == g.Direction {
					n += h.Count
				}
			}
			fmt.Fprintf(b, "%s: %d\n", title, n)
			last = g.Direction
		}
		cause := g.Cause
		if g.Denial != "" {
			cause += "; denied: " + g.Denial
		}
		fmt.Fprintf(b, "  %6d  %s %s  %s\n", g.Count, g.ResourceType, g.Permission, cause)
		for _, ex := range g.Examples {
			at := ""
			if ex.Line > 0 {
				at = fmt.Sprintf("line %d: ", ex.Line)
			}
			fmt.Fprintf(b, "          e.g. %s%s %s\n", at, ex.Subject, ex.Resource)
		}
	}
}
