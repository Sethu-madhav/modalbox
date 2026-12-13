// Package recipes embeds the built-in workload recipes (*.toml) shipped in the
// modalbox binary. The format and loader live in internal/recipe.
package recipes

import "embed"

// FS holds every built-in recipe file at its top level, named <name>.toml.
//
//go:embed *.toml
var FS embed.FS
