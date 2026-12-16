//go:build !nocel

package tupl

// The engine checks caveats with CEL. The browser playground's default
// engine is built with the nocel tag, to leave CEL out; a schema with a
// caveat then fails to load with schema.CodeNeedsCEL.
import _ "github.com/chandanpasunoori/tupl/caveat"
