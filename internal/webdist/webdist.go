//go:build !js

// Package webdist carries the browser build inside the desktop binary and serves
// it to the phones of a LAN party.
//
// The build is what scripts/build-wasm.sh last put under dist/, maybe nothing:
// see Ready.
package webdist

import (
	"embed"
	"io/fs"
)

// dist/.gitkeep is committed so that the pattern always matches.
//
//go:embed all:dist
var files embed.FS

// FS is the browser build.
func FS() fs.FS {
	sub, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err) // the directory is embedded above
	}
	return sub
}

// Ready reports whether this binary carries a whole browser build.
func Ready() bool { return ready(FS()) }

func ready(fsys fs.FS) bool {
	for _, name := range []string{"index.html", "join.html", "jetris.wasm", "wasm_exec.js"} {
		if _, err := fs.Stat(fsys, name); err != nil {
			return false
		}
	}
	return true
}
