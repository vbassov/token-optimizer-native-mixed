package analytics

import (
	"encoding/base64"
	"fmt"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dashui"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"io/fs"
	"strings"
)

var dbFonts = []struct{ family, file, weights string }{
	{"Space Grotesk", "SpaceGrotesk-wght.woff2", "300 700"},
	{"JetBrains Mono", "JetBrainsMono-wght.woff2", "300 500"},
}

func dbFontFaces(assets fs.FS) string {
	var rules []string
	for _, f := range dbFonts {
		b, err := fs.ReadFile(assets, "fonts/"+f.file)
		if err != nil {
			continue
		}
		rules = append(rules, fmt.Sprintf("@font-face { font-family: '%s'; font-style: normal; font-weight: %s; "+
			"font-display: swap; src: url(data:font/woff2;base64,%s) format('woff2'); }",
			f.family, f.weights, base64.StdEncoding.EncodeToString(b)))
	}
	return strings.Join(rules, "\n")
}

// DbRender builds the same standalone document for disk and the daemon.
func DbRender(assets fs.FS, data pyx.Dict) (string, error) {
	return dashui.Render(data, dbFontFaces(assets))
}
