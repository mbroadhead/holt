// Package assets holds holt's logos: the SVG files here are the originals,
// and the ones holt itself shows are embedded below.
package assets

import _ "embed"

// PupIcon is the otter pup in its den, cropped for small sizes.
//
//go:embed pup-icon.svg
var PupIcon []byte
