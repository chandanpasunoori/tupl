// Package caveat compiles schema caveats to CEL programs, and evaluates
// them. Linking it in registers its compiler with package schema; the engine
// links it unless built with the nocel tag, as the browser playground's
// default engine is.
package caveat

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"slices"
	"strings"
	"time"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"

	"github.com/chandanpasunoori/tupl/schema"
)

const (
	// MaxCost bounds one evaluation, in CEL's cost units; going over it is
	// an error. A comprehension over a list of a few thousand items fits;
	// one nested inside another doesn't.
	MaxCost = 100_000
	// MaxNodes bounds a caveat's expression, after macros expand.
	MaxNodes = 1000
	// maxNesting bounds how deeply the expression nests.
	maxNesting = 32
)

func init() { schema.RegisterCaveatCompiler(Compile) }

// program is a compiled caveat.
type program struct {
	c   *schema.Caveat
	prg cel.Program
}

// Compile type-checks a caveat's expression against its parameters and
// compiles it. The expression must give a bool.
func Compile(c *schema.Caveat) (schema.CaveatProgram, schema.Errors) {
	opts := []cel.EnvOption{
		cel.ParserExpressionSizeLimit(schema.MaxCaveatExprBytes),
		cel.ParserRecursionLimit(maxNesting),
		cel.ExpressionNodeLimit(MaxNodes),
		inCIDR,
	}
	for _, p := range c.Params {
		opts = append(opts, cel.Variable(p.Name, celType(p.Type)))
	}
	at := func(line, col int, msg string) *schema.Error {
		pos := c.ExprPos
		if line > 1 {
			pos.Line += line - 1
			pos.Col = col + 1
		} else {
			pos.Col += col
		}
		return &schema.Error{Pos: pos, Msg: "caveat " + c.Name + ": " + msg}
	}
	env, err := cel.NewEnv(opts...)
	if err != nil {
		return nil, schema.Errors{at(1, 0, err.Error())}
	}
	ast, iss := env.Compile(c.Expr)
	if iss.Err() != nil {
		var errs schema.Errors
		for _, e := range iss.Errors() {
			errs = append(errs, at(e.Location.Line(), e.Location.Column(), e.Message))
		}
		return nil, errs
	}
	if !ast.OutputType().IsExactType(cel.BoolType) {
		return nil, schema.Errors{at(1, 0, fmt.Sprintf("the expression gives %s; it must give a bool", ast.OutputType()))}
	}
	prg, err := env.Program(ast, cel.CostLimit(MaxCost), cel.EvalOptions(cel.OptPartialEval))
	if err != nil {
		return nil, schema.Errors{at(1, 0, err.Error())}
	}
	return &program{c: c, prg: prg}, nil
}

// inCIDR is ipaddress's one method, as SpiceDB has it: an address is a
// string, and ip.in_cidr("10.0.0.0/8") checks it against a prefix.
var inCIDR = cel.Function("in_cidr", cel.MemberOverload("ipaddress_in_cidr_string",
	[]*cel.Type{cel.StringType, cel.StringType}, cel.BoolType,
	cel.BinaryBinding(func(ip, cidr ref.Val) ref.Val {
		a, err := netip.ParseAddr(fmt.Sprint(ip.Value()))
		if err != nil {
			return types.NewErr("in_cidr: %q isn't an IP address", ip.Value())
		}
		p, err := netip.ParsePrefix(fmt.Sprint(cidr.Value()))
		if err != nil {
			return types.NewErr("in_cidr: %q isn't a CIDR prefix", cidr.Value())
		}
		return types.Bool(p.Contains(a))
	})))

func celType(t *schema.ParamType) *cel.Type {
	switch t.Name {
	case "int":
		return cel.IntType
	case "uint":
		return cel.UintType
	case "bool":
		return cel.BoolType
	case "string", "ipaddress":
		return cel.StringType
	case "double":
		return cel.DoubleType
	case "bytes":
		return cel.BytesType
	case "duration":
		return cel.DurationType
	case "timestamp":
		return cel.TimestampType
	case "list":
		return cel.ListType(celType(t.Args[0]))
	case "map":
		return cel.MapType(cel.StringType, celType(t.Args[0]))
	}
	return cel.DynType
}

// Eval decides the caveat for a context. Parameters the context lacks are
// unknown to CEL: when the answer needs one, it is conditional, and missing
// names every parameter the context lacks.
func (p *program) Eval(context map[string]any) (bool, []string, error) {
	vars, err := p.convert(context, false)
	if err != nil {
		return false, nil, err
	}
	var missing []string
	var unknowns []*cel.AttributePatternType
	for _, prm := range p.c.Params {
		if _, ok := vars[prm.Name]; !ok {
			missing = append(missing, prm.Name)
			unknowns = append(unknowns, cel.AttributePattern(prm.Name))
		}
	}
	slices.Sort(missing)
	act, err := cel.PartialVars(vars, unknowns...)
	if err != nil {
		return false, nil, err
	}
	out, _, err := p.prg.Eval(act)
	if err != nil {
		return false, nil, fmt.Errorf("caveat %s: %w", p.c.Name, err)
	}
	if types.IsUnknown(out) {
		return false, missing, nil
	}
	b, ok := out.Value().(bool)
	if !ok {
		return false, nil, fmt.Errorf("caveat %s gave %v, not a bool", p.c.Name, out.Value())
	}
	return b, nil, nil
}

// CheckContext reports a value that doesn't fit its parameter's type, or
// one the caveat has no parameter for.
func (p *program) CheckContext(context map[string]any) error {
	_, err := p.convert(context, true)
	return err
}

// convert turns a context, as JSON or a protobuf Struct decodes it, into
// CEL's values, one parameter at a time.
// convert types the context's values for the parameters. A name that isn't
// a parameter is refused when strict, for a stored context, and otherwise
// skipped: a request's context is shared by every caveat it meets.
func (p *program) convert(context map[string]any, strict bool) (map[string]any, error) {
	out := make(map[string]any, len(context))
	for k, v := range context {
		i := slices.IndexFunc(p.c.Params, func(prm *schema.Param) bool { return prm.Name == k })
		if i < 0 && !strict {
			continue
		}
		if i < 0 {
			return nil, fmt.Errorf("caveat %s has no parameter %q", p.c.Name, k)
		}
		cv, err := value(p.c.Params[i].Type, v)
		if err != nil {
			return nil, fmt.Errorf("caveat %s, parameter %s: %w", p.c.Name, k, err)
		}
		out[k] = cv
	}
	return out, nil
}

// number reads a number: json.Number, as a stored context decodes; float64,
// as a protobuf Struct does; or a Go number, from a Go caller.
func number(v any) (float64, string, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, string(n), err == nil
	case float64:
		return n, fmt.Sprint(n), true
	case float32:
		return float64(n), fmt.Sprint(n), true
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		var f float64
		_, err := fmt.Sscan(fmt.Sprint(n), &f)
		return f, fmt.Sprint(n), err == nil
	}
	return 0, "", false
}

func value(t *schema.ParamType, v any) (any, error) {
	if v == nil {
		return nil, fmt.Errorf("null isn't a %s", t)
	}
	switch t.Name {
	case "int":
		if n, ok := v.(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				return i, nil
			}
		}
		if _, s, ok := number(v); ok {
			var i int64
			if _, err := fmt.Sscan(s, &i); err == nil && fmt.Sprint(i) == s {
				return i, nil
			}
		}
		if f, _, ok := number(v); ok && f == math.Trunc(f) && math.Abs(f) <= 1<<53 {
			return int64(f), nil
		}
	case "uint":
		if f, s, ok := number(v); ok && f >= 0 && f == math.Trunc(f) {
			if n, ok := v.(json.Number); ok {
				var u uint64
				if _, err := fmt.Sscan(string(n), &u); err == nil {
					return u, nil
				}
				return nil, fmt.Errorf("%s isn't a uint", s)
			}
			if f <= 1<<53 {
				return uint64(f), nil
			}
		}
	case "double":
		if f, _, ok := number(v); ok {
			return f, nil
		}
	case "bool":
		if b, ok := v.(bool); ok {
			return b, nil
		}
	case "string":
		if s, ok := v.(string); ok {
			return s, nil
		}
	case "ipaddress":
		if s, ok := v.(string); ok {
			if _, err := netip.ParseAddr(s); err != nil {
				return nil, fmt.Errorf("%q isn't an IP address", s)
			}
			return s, nil
		}
	case "bytes":
		if s, ok := v.(string); ok {
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				return nil, fmt.Errorf("bytes must be base64: %w", err)
			}
			return b, nil
		}
	case "duration":
		if s, ok := v.(string); ok {
			d, err := time.ParseDuration(s)
			if err != nil {
				return nil, err
			}
			return d, nil
		}
	case "timestamp":
		if s, ok := v.(string); ok {
			ts, err := time.Parse(time.RFC3339Nano, s)
			if err != nil {
				return nil, fmt.Errorf("a timestamp must be RFC 3339: %w", err)
			}
			return ts, nil
		}
	case "list":
		if l, ok := v.([]any); ok {
			out := make([]any, len(l))
			for i, x := range l {
				cv, err := value(t.Args[0], x)
				if err != nil {
					return nil, fmt.Errorf("item %d: %w", i, err)
				}
				out[i] = cv
			}
			return out, nil
		}
	case "map":
		if m, ok := v.(map[string]any); ok {
			out := make(map[string]any, len(m))
			for k, x := range m {
				cv, err := value(t.Args[0], x)
				if err != nil {
					return nil, fmt.Errorf("key %q: %w", k, err)
				}
				out[k] = cv
			}
			return out, nil
		}
	case "any":
		return anyValue(v), nil
	}
	article := "a"
	if strings.IndexByte("aeiou", t.Name[0]) >= 0 {
		article = "an"
	}
	return nil, fmt.Errorf("%v isn't %s %s", v, article, t)
}

// anyValue turns JSON numbers into int64 when whole and float64 otherwise,
// all the way down, for a parameter of type any.
func anyValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i
		}
		f, _ := x.Float64()
		return f
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = anyValue(e)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = anyValue(e)
		}
		return out
	}
	return v
}
