package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/chandanpasunoori/tupl/tuple"
)

// ImportPlan is what importing relationships would change, judged on a
// snapshot of the store before it.
type ImportPlan struct {
	File   string `json:"file"`
	Before string `json:"before"`
	// Relationships counts those in the file, and New those not stored yet.
	Relationships int `json:"relationships"`
	New           int `json:"new"`
	// Change compares the access after the import (A) with before it (B):
	// OnlyA is what the import gives, OnlyB what it takes away, as a new
	// relationship in an exclusion does.
	Change *Report `json:"change"`
	// Legacy compares the access after the import (A) with a listing of all
	// the access the old system allows (B), for the types and permissions
	// it covers. OnlyA widens access beyond the old system, whether this
	// import or anything before it gave it; OnlyB is access the old system
	// allows that tupl still doesn't give. Nil without a listing.
	Legacy *Report `json:"legacy,omitempty"`
}

// PlanImport plans importing rels into before, a snapshot, and judges the
// result against legacy, a listing, if there is one. Widening is judged on
// the whole state after the import, not on what the import adds, so that
// access widened earlier, by an import let through on purpose or by any
// other write, is never let through again unseen.
func PlanImport(ctx context.Context, before *Source, file string, rels []tuple.Relationship, legacy *Source, o CompareOptions) (*ImportPlan, error) {
	if before.listing != nil {
		return nil, fmt.Errorf("%s is a listing; an import needs the store's schema and relationships", before.Name)
	}
	stored := map[string]bool{}
	for _, r := range before.rels {
		stored[r.String()] = true
	}
	all := append([]tuple.Relationship{}, before.rels...)
	p := &ImportPlan{File: file, Before: before.Name, Relationships: len(rels)}
	for _, r := range rels {
		if !stored[r.String()] {
			stored[r.String()] = true
			all = append(all, r)
			p.New++
		}
	}
	after, err := Snapshot(ctx, "after the import", before.schema.Text(), slicePairs(all))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	o.allowEmpty = true
	if p.Change, err = Compare(ctx, after, before, o); err != nil {
		return nil, err
	}
	if legacy != nil {
		if p.Legacy, err = Compare(ctx, after, legacy, o); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// Widening counts the accesses after the import that the old system's
// listing doesn't allow.
func (p *ImportPlan) Widening() int { return count(p.Legacy, OnlyA) }

// WriteJSON writes the plan as one JSON object.
func (p *ImportPlan) WriteJSON(w io.Writer) error {
	e := json.NewEncoder(w)
	e.SetIndent("", "  ")
	return e.Encode(p)
}

// WriteText writes the plan for a person to read.
func (p *ImportPlan) WriteText(w io.Writer) error {
	var b strings.Builder
	fmt.Fprintf(&b, "import of %s into %s: %d relationships, %d new, %d already stored\n",
		p.File, p.Before, p.Relationships, p.New, p.Relationships-p.New)
	fmt.Fprintf(&b, "access the import gives: %d; takes away: %d; checks tupl couldn't answer: %d\n",
		count(p.Change, OnlyA), count(p.Change, OnlyB), count(p.Change, Failed))
	writeGroups(&b, p.Change.Groups, map[string]string{
		OnlyA:  "gives",
		OnlyB:  "takes away",
		Failed: "tupl couldn't answer",
	})
	if l := p.Legacy; l != nil {
		fmt.Fprintf(&b, "after the import, against %s: %d accesses it doesn't allow (widening); %d it allows that tupl doesn't give; %d checks tupl couldn't answer\n",
			l.B, count(l, OnlyA), count(l, OnlyB), count(l, Failed))
		writeGroups(&b, l.Groups, map[string]string{
			OnlyA:  "widens beyond " + l.B,
			OnlyB:  "allowed by " + l.B + ", not given",
			Failed: "tupl couldn't answer",
		})
	}
	_, err := io.WriteString(w, b.String())
	return err
}
