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
// binary: changing an asset must change this line. The value is the sha256 of
// each file's path, a NUL and its bytes (CRLF as LF, .woff2 as is), in path order.
const dbAssetsDigest = "9bb3068f7f4281e4cc3c5bf285e22a904c814dd677fac6e93a6f7d077897abaf"

func dbAssets() fs.FS {
	sub, err := fs.Sub(dbAssetsFS, "dbassets")
	if err != nil {
		panic(err) // "dbassets" is a valid path by construction
	}
	return sub
}
