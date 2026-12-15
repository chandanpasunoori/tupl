//go:build !(js && wasm)

// Command engine is tupl's playground engine, for the browser only:
//
//	GOOS=js GOARCH=wasm go build -o tupl.wasm ./site/engine
package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "the playground engine runs in a browser: GOOS=js GOARCH=wasm go build ./site/engine")
	os.Exit(2)
}
