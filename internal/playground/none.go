//go:build !playground

package playground

import "embed"

// Built says whether this tupl holds the playground.
const Built = false

// dist is empty: this build has no playground.
var dist embed.FS
