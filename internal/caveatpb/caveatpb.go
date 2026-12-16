// Package caveatpb converts a relationship's caveat to and from the API, for
// the server, the Go client and the CLI alike: a caveat dropped on the way
// would grant without its condition.
package caveatpb

import (
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/types/known/structpb"

	tuplv1 "github.com/chandanpasunoori/tupl/gen/tupl/v1"
	"github.com/chandanpasunoori/tupl/tuple"
)

// Out is c in the API; nil for none.
func Out(c tuple.Caveat) *tuplv1.ContextualizedCaveat {
	if c.Name == "" {
		return nil
	}
	out := &tuplv1.ContextualizedCaveat{Name: c.Name}
	if c.Context != "" {
		var m map[string]any
		if json.Unmarshal([]byte(c.Context), &m) == nil {
			out.Context, _ = structpb.NewStruct(m)
		}
	}
	return out
}

// In is c from the API. Its context is JSON as json.Marshal writes a map:
// compact, keys sorted, which is the canonical form; validation refuses one
// over the size limit. A Struct holds numbers as doubles, so an integer
// past 2^53 can't come through exactly.
func In(c *tuplv1.ContextualizedCaveat) tuple.Caveat {
	if c == nil {
		return tuple.Caveat{}
	}
	out := tuple.Caveat{Name: c.GetName()}
	if ctx := c.GetContext(); len(ctx.GetFields()) > 0 {
		if b, err := json.Marshal(ctx.AsMap()); err == nil {
			out.Context = string(b)
		}
	}
	return out
}

// Context is a request's caveat context in the API; nil for none. It goes
// through JSON, so any value JSON encodes will do, such as a []string for a
// list parameter, which a Struct takes only as []any.
func Context(m map[string]any) (*structpb.Struct, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("the caveat context: %w", err)
	}
	var plain map[string]any
	if err := json.Unmarshal(b, &plain); err != nil {
		return nil, fmt.Errorf("the caveat context: %w", err)
	}
	return structpb.NewStruct(plain)
}
