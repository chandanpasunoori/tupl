package schema_test

import (
	"math/rand/v2"
	"testing"

	"github.com/chandanpasunoori/tupl/internal/randgen"
	"github.com/chandanpasunoori/tupl/schema"
)

// Random valid schemas, written with parentheses around every operand,
// format to a fixed point that loads back to the same schema.
func TestFormatRandomSchemas(t *testing.T) {
	for seed := range uint64(2000) {
		c := randgen.New(rand.New(rand.NewPCG(seed, seed)))
		once := schema.Format(c.Schema.File)
		again, err := schema.Load(once)
		if err != nil {
			t.Fatalf("seed %d: formatted schema doesn't load: %v\n%s", seed, err, once)
		}
		if twice := schema.Format(again.File); twice != once {
			t.Fatalf("seed %d: not idempotent\n%s\n%s", seed, once, twice)
		}
		for _, d := range c.Schema.File.Definitions {
			for _, m := range d.Members {
				a, b := schema.FormatMember(m), schema.FormatMember(again.Member(d.Name, m.Name))
				if a != b {
					t.Fatalf("seed %d: %s became %s", seed, a, b)
				}
			}
		}
		if len(c.Schema.Warnings) != len(again.Warnings) {
			t.Fatalf("seed %d: formatting changed the warnings: %v vs %v", seed, c.Schema.Warnings, again.Warnings)
		}
	}
}
