// Package web holds VISION's browser app, embedded into the server binary.
//
// Phase 1 ships a dependency-free page (plain HTML, CSS and JavaScript). A
// framework build arrives with the Viewing Shell in Phase 3; see ADR 0004.
package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var files embed.FS

// Static returns the app files rooted at static/.
func Static() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // the directory is embedded at build time
	}
	return sub
}
