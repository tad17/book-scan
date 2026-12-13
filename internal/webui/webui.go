// Package webui embeds the production build of the Nue site (web/.dist).
package webui

import (
	"embed"
	"io/fs"
)

// The build step copies web/.dist into internal/webui/dist. The directory
// always contains .gitkeep so that a fresh clone compiles before the first
// UI build.
//
//go:embed all:dist
var embedded embed.FS

// FS returns the built site and whether index.html is present.
func FS() (fs.FS, bool) {
	sub, err := fs.Sub(embedded, "dist")
	if err != nil {
		return nil, false
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil, false
	}
	return sub, true
}
