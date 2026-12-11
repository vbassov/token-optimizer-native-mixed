package analytics

// db_assets.go: the page template, its renderer modules and fonts, embedded.
// The source digest (platform.SourceDigest in hook.go, tokopt/source-digest.sh) covers
// dbassets/**, so an asset-only change gives a new release binary.

import (
	"embed"
	"io/fs"
)

//go:embed dbassets
var dbAssetsFS embed.FS

func DbAssets() fs.FS {
	sub, err := fs.Sub(dbAssetsFS, "dbassets")
	if err != nil {
		panic(err) // "dbassets" is a valid path by construction
	}
	return sub
}
