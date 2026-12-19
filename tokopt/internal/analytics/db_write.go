package analytics

// db_write.go: where the page goes (two paths, atomic, CRLF like Python's text
// mode on Windows), the version sidecar, the downgrade guard and the throttle.
// Mirrors _measure/dashboard.py (generate_standalone_dashboard) and
// _measure/runtime.py (_parse_semver, _write_dashboard_meta_atomic,
// _dashboard_on_disk_is_newer).

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dashui"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	DbShapeMarker   = dashui.Shape
	DbMinValidBytes = 4096
	dbThrottleAge   = 60 * time.Second
)

// DbWritePaths is {DASHBOARD_PATH, legacy_dashboard}, DASHBOARD_PATH first.
func DbWritePaths(c *dbcore.Ctx) []string {
	legacy := filepath.Join(c.RuntimeDir, "_backups", "token-optimizer", "dashboard.html")
	if strings.EqualFold(filepath.Clean(legacy), filepath.Clean(c.DashboardPath)) {
		return []string{c.DashboardPath}
	}
	return []string{c.DashboardPath, legacy}
}

func DbMetaPath(html string) string {
	return strings.TrimSuffix(html, filepath.Ext(html)) + ".meta.json"
}

// DbReplaceFile writes content to a temp sibling and renames it over path
// (platform.WriteFileAtomic; pattern was the temp name before it and is unused).
func DbReplaceFile(path, pattern, content string) bool {
	_ = pattern
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		return false
	}
	return platform.WriteStringAtomic(path, content, 0o600) == nil
}

// DbWriteDashboard writes the page and then the sidecars; ok=false when no
// path could be written.
func DbWriteDashboard(c *dbcore.Ctx, html, version string) (string, bool) {
	text := strings.ReplaceAll(html, "\n", "\r\n")
	paths := DbWritePaths(c)
	wrote := false
	for _, p := range paths {
		if DbReplaceFile(p, ".dash-*.tmp", text) {
			wrote = true
		}
	}
	if !wrote {
		return "", false
	}
	meta := pyx.Dumps(pyx.Dict{{K: "version", V: version}, {K: "shape", V: DbShapeMarker}}, true, false)
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			DbReplaceFile(DbMetaPath(p), ".dashmeta-*.tmp", meta)
		}
	}
	return c.DashboardPath, true
}

// dbParseSemver is _parse_semver; ok=false where it returns None.
func dbParseSemver(v any) ([]int, bool) {
	s, isStr := v.(string)
	if !isStr {
		return nil, false // str(None), str(5) ...: only a string names a version
	}
	core := strings.TrimLeft(pyx.StripSpace(s), "vV")
	core, _, _ = strings.Cut(core, "+")
	core, _, _ = strings.Cut(core, "-")
	parts := append(strings.Split(core, "."), "0", "0", "0")[:3]
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(pyx.StripSpace(p))
		if err != nil {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// DbOnDiskIsNewer: a real page on disk was written by a strictly newer version.
func DbOnDiskIsNewer(html, version string) bool {
	mine, ok := dbParseSemver(version)
	if !ok {
		return false
	}
	st, err := os.Stat(html)
	if err != nil || st.Size() < DbMinValidBytes {
		return false
	}
	f := platform.ReadJSONOrSkip(DbMetaPath(html), false)
	if f.State != platform.JsonFileOK {
		return false
	}
	theirsRaw, _ := dbcore.DbGet(f.V, "version")
	theirs, ok := dbParseSemver(theirsRaw)
	return ok && slices.Compare(theirs, mine) > 0
}

// DbThrottled: a quiet, unforced build skips a page younger than 60 s.
func DbThrottled(c *dbcore.Ctx) bool {
	if !c.Quiet || c.Force {
		return false
	}
	st, err := os.Stat(c.DashboardPath)
	return err == nil && c.Now().Sub(st.ModTime()) < dbThrottleAge
}
