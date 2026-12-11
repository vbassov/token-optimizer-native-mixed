//go:build windows

package sessionstart

import (
	"strings"
)

// FaAsURI is Path(path).as_uri() for an absolute Windows path.
func FaAsURI(path string) string {
	posix := strings.ReplaceAll(path, `\`, "/")
	var prefix, rest string
	switch {
	case len(path) >= 2 && path[1] == ':':
		prefix, rest = "file:///"+path[:2], posix[2:]
	case strings.HasPrefix(posix, "//"):
		prefix, rest = "file:", posix
	default:
		prefix, rest = "file://", path
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0xF])
	}
	return b.String()
}
