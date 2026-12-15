//go:build playground

package playground

import "embed"

// Built says whether this tupl holds the playground.
const Built = true

// dist is the standalone playground, as make playground builds it.
//
//go:embed all:dist
var dist embed.FS
