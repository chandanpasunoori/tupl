//go:build nocel

package playground

import (
	"testing"

	"github.com/chandanpasunoori/tupl/schema"
)

// celLinked: this build leaves CEL out, as the page's first engine does.
const celLinked = false

// Built without CEL, as the page's first engine is, a schema with a caveat
// doesn't load, and says it needs CEL: the page then loads the engine that
// has it.
func TestNeedsCEL(t *testing.T) {
	var p Session
	s := Samples()[len(Samples())-1]
	l := p.Load(s.Schema, s.Relationships)
	if len(l.Schema) == 0 || l.Schema[0].Code != schema.CodeNeedsCEL {
		t.Fatalf("schema problems %+v, want one coded %s", l.Schema, schema.CodeNeedsCEL)
	}
	if c := p.Check(s.Resource, s.Permission, s.Subject); c.Error == "" {
		t.Fatalf("a check with no engine: %+v", c)
	}
	// A schema without a caveat loads as ever.
	if l := p.Load(Samples()[0].Schema, Samples()[0].Relationships); len(l.Schema) > 0 {
		t.Fatalf("the first sample without CEL: %+v", l.Schema)
	}
}
