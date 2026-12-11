package analytics

// db_render.go: dashboard_assets.inline and the data injection of
// generate_standalone_dashboard.
// Mirrors skills/token-optimizer/scripts/dashboard_assets.py.

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var dbIncludeRe = pyx.LazyRe(`/\*@include ([A-Za-z0-9_.-]+\.js)\*/`)

const (
	dbFontsMarker     = "/*@fonts*/"
	dbDataPlaceholder = "window.__TOKEN_DATA__ = null;"
	DbTemplateName    = "dashboard.html"
)

var dbFonts = []struct{ family, file, weights string }{
	{"Space Grotesk", "SpaceGrotesk-wght.woff2", "300 700"},
	{"JetBrains Mono", "JetBrainsMono-wght.woff2", "300 500"},
}

// dbReadText is Path.read_text: universal newlines ("\r\n" and "\r" become "\n").
func dbReadText(assets fs.FS, name string) (string, error) {
	b, err := fs.ReadFile(assets, name)
	if err != nil {
		return "", err
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), nil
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

// dbInline replaces the include and font markers; a missing module keeps its marker.
func dbInline(template string, assets fs.FS) string {
	out := dbIncludeRe().ReplaceAllStringFunc(template, func(m string) string {
		src, err := dbReadText(assets, dbIncludeRe().FindStringSubmatch(m)[1])
		if err != nil {
			return m
		}
		return strings.ReplaceAll(src, "</script", `<\/script`)
	})
	if strings.Contains(out, dbFontsMarker) {
		out = strings.Replace(out, dbFontsMarker, dbFontFaces(assets), 1)
	}
	return out
}

// dbDataJSON is json.dumps(data, ensure_ascii=True) made safe inside <script>.
func dbDataJSON(data pyx.JsonObj) string {
	return strings.ReplaceAll(pyx.JsonDumps(data, true, false), "</", `<\/`)
}

// DbRender builds the standalone page ("\n" line ends; DbWriteDashboard
// translates them).
func DbRender(assets fs.FS, data pyx.JsonObj) (string, error) {
	template, err := dbReadText(assets, DbTemplateName)
	if err != nil {
		return "", errors.New("db_render: dashboard template not found")
	}
	template = dbInline(template, assets)
	if !strings.Contains(template, dbDataPlaceholder) {
		return "", errors.New("db_render: data placeholder not found in template")
	}
	return strings.Replace(template, dbDataPlaceholder, "window.__TOKEN_DATA__ = "+dbDataJSON(data)+";", 1), nil
}
