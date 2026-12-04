// Package catalog holds the built-in service definitions.
package catalog

import "embed"

//go:embed services/*.yml presets/*.yml
var FS embed.FS
