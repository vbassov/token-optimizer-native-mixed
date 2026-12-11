package settings

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var upsEncodeRe = pyx.LazyRe(`[^A-Za-z0-9]`)

// UpsEncodeProjectDir is _encode_project_dir_name(path) for plain paths.
func UpsEncodeProjectDir(p string) string {
	return upsEncodeRe().ReplaceAllString(p, "-")
}
