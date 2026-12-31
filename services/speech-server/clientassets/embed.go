// Package clientassets embeds the public speech browser client assets served
// by the speech image at /speech/client/v1/. The source files are the deployed
// artifact: there is no build step and no generated dist tree.
package clientassets

import (
	"embed"
	"io/fs"
)

// The embed list is explicit so tests, documentation, and the worklet source
// cannot leak into the public route.
//
//go:embed speech-client.js capture-worklet.js
var assets embed.FS

// FS returns the embedded browser client assets.
func FS() fs.FS {
	return assets
}

// ReadFile returns one embedded client asset by its route basename.
func ReadFile(name string) ([]byte, error) {
	return fs.ReadFile(assets, name)
}
