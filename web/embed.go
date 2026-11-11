// Package web embeds the built dashboard frontend. Run `npm run build`
// in this directory (or `task build:web`) to populate dist/; the server
// falls back to a friendly message when dist/index.html is absent.
package web

import "embed"

//go:embed all:dist
var Dist embed.FS
