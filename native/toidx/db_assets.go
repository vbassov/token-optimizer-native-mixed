package main

// db_assets.go: the page template, its renderer modules and fonts, embedded.
// dbassets/ is a copy of skills/token-optimizer/assets (db_assets_test.go
// compares the two) until the Python is deleted; then it is the original.

import (
	"embed"
	"io/fs"
)

//go:embed dbassets
var dbAssetsFS embed.FS

// dbAssetsDigest pins the embedded files. native_index.source_digest() only
// hashes *.go, go.mod and go.sum, so an asset-only change would not rebuild the
// binary: changing an asset must change this line (the test prints the new value).
const dbAssetsDigest = "515675ae3ea436fcdc355e7da61f37ffb1ae743e9b299e237be76de1563d19ea"

func dbAssets() fs.FS {
	sub, err := fs.Sub(dbAssetsFS, "dbassets")
	if err != nil {
		panic(err) // "dbassets" is a valid path by construction
	}
	return sub
}
