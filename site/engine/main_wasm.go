//go:build js && wasm

// Command engine is tupl's playground engine, compiled to WebAssembly. It
// registers globalThis.tupl, whose functions take strings and return JSON,
// then waits: the page calls it.
package main

import (
	"encoding/json"
	"syscall/js"

	"github.com/chandanpasunoori/tupl/site/engine/playground"
)

func main() {
	var s playground.Session
	api := map[string]any{
		"samples":        call(func(a []string) any { return playground.Samples() }),
		"load":           call(func(a []string) any { return s.Load(a[0], a[1]) }),
		"check":          call(func(a []string) any { return s.Check(a[0], a[1], a[2]) }),
		"expand":         call(func(a []string) any { return s.Expand(a[0], a[1]) }),
		"lookup":         call(func(a []string) any { return s.Lookup(a[0], a[1], a[2]) }),
		"lookupSubjects": call(func(a []string) any { return s.LookupSubjects(a[0], a[1], a[2]) }),
		"assertions":     call(func(a []string) any { return s.Assertions(a[0]) }),
		"format":         call(func(a []string) any { return playground.Format(a[0]) }),
		"importYAML":     call(func(a []string) any { return playground.ImportYAML(a[0]) }),
		"exportYAML":     call(func(a []string) any { return playground.ExportYAML(a[0], a[1], a[2], a[3]) }),
		"setNow": call(func(a []string) any {
			return struct {
				Error string `json:"error,omitempty"`
			}{s.SetNow(a[0])}
		}),
		"setContext": call(func(a []string) any {
			return struct {
				Error string `json:"error,omitempty"`
			}{s.SetContext(a[0])}
		}),
	}
	js.Global().Set("tupl", js.ValueOf(api))
	select {}
}

// call wraps f for JavaScript: up to four string arguments (missing or
// non-string ones are ""), and the result as JSON.
func call(f func(args []string) any) js.Func {
	return js.FuncOf(func(_ js.Value, args []js.Value) any {
		a := make([]string, 4)
		for i := range min(len(args), 4) {
			if args[i].Type() == js.TypeString {
				a[i] = args[i].String()
			}
		}
		b, err := json.Marshal(f(a))
		if err != nil {
			b, _ = json.Marshal(map[string]string{"error": err.Error()})
		}
		return string(b)
	})
}
