//go:build windows

package sessionstart

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dashui"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

const ssDashShape = dashui.Shape // _DASHBOARD_SHAPE_MARKER

// ssEHDashboardStale regenerates (in a detached child) a dashboard HTML that
// a different build wrote.
func ssEHDashboardStale(c *settings.SsCtx) {
	html := filepath.Join(c.Snap, "dashboard.html")
	if !settings.SsMiscExists(html) || c.Lean {
		return
	}
	version := DmnVersion(c)
	if ssDashFresh(html, version) {
		return
	}
	hookmisc.SsDashSpawnSelfheal(c)
	c.Warn("  [Token Optimizer] Refreshing dashboard to v" + version + " (background)\n")
}

// ssDashFresh is the sidecar check (dashboard.meta.json), or the one-time
// legacy scan of the HTML when there is no sidecar.
func ssDashFresh(html, version string) bool {
	meta := strings.TrimSuffix(html, filepath.Ext(html)) + ".meta.json"
	if settings.SsMiscExists(meta) {
		f := platform.ReadJSONOrSkip(meta, false)
		if f.State != platform.JsonFileOK {
			return false
		}
		return ssDashMetaIsFresh(f.V, version)
	}
	data, err := os.ReadFile(html)
	if err != nil {
		return false
	}
	if strings.ContainsAny(version, "\r\n�") {
		pyx.Fail("version text the legacy dashboard scan cannot match byte-wise")
	}
	return bytes.Contains(data, []byte(`"version": "`+version+`"`)) && bytes.Contains(data, []byte(ssDashShape))
}

// ssDashMetaIsFresh is runtime._dashboard_meta_is_fresh(meta).
func ssDashMetaIsFresh(v any, version string) bool {
	meta, ok := v.(pyx.Dict)
	if !ok {
		return false
	}
	mv, _ := pyx.DictGet(meta, "version")
	existing, okE := ssParseSemver(mv)
	mine, okM := ssParseSemver(version)
	if okE && okM && ssSemverGreater(existing, mine) {
		return true
	}
	ms, _ := pyx.DictGet(meta, "shape")
	return ledger.SsPyEq(mv, version) && ledger.SsPyEq(ms, ssDashShape)
}

// ssParseSemver is runtime._parse_semver(v): ok=false for None.
func ssParseSemver(v any) ([3]int64, bool) {
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case nil, bool, []any, pyx.Dict:
		return [3]int64{}, false // "None" / "True" / a repr: int() fails
	case json.Number:
		s = pyx.Str(x)
	case float64:
		s = pyx.FloatStr(x)
	default:
		pyx.Fail("_parse_semver of an unexpected type")
	}
	core := strings.TrimLeft(pyx.StripSpace(s), "vV")
	core, _, _ = strings.Cut(core, "+")
	core, _, _ = strings.Cut(core, "-")
	parts := append(strings.Split(core, "."), "0", "0", "0")[:3]
	var out [3]int64
	for i, p := range parts {
		n, valid, sure := pyx.IntStr(p)
		if !valid || !sure {
			return [3]int64{}, false
		}
		out[i] = n
	}
	return out, true
}

func ssSemverGreater(a, b [3]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}
