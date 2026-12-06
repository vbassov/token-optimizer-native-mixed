package main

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
)

const (
	dbShapeMarker   = "estimated_volume_transformation_usd"
	dbMinValidBytes = 4096
	dbThrottleAge   = 60 * time.Second
)

// dbWritePaths is {DASHBOARD_PATH, legacy_dashboard}, DASHBOARD_PATH first.
func dbWritePaths(c *dbCtx) []string {
	legacy := filepath.Join(c.RuntimeDir, "_backups", "token-optimizer", "dashboard.html")
	if strings.EqualFold(filepath.Clean(legacy), filepath.Clean(c.DashboardPath)) {
		return []string{c.DashboardPath}
	}
	return []string{c.DashboardPath, legacy}
}

func dbMetaPath(html string) string {
	return strings.TrimSuffix(html, filepath.Ext(html)) + ".meta.json"
}

// dbReplaceFile writes content to a temp sibling and renames it over path.
func dbReplaceFile(path, pattern, content string) bool {
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o777) != nil {
		return false
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return false
	}
	_, werr := tmp.WriteString(content)
	cerr := tmp.Close()
	if werr != nil || cerr != nil || os.Rename(tmp.Name(), path) != nil {
		_ = os.Remove(tmp.Name())
		return false
	}
	return true
}

// dbWriteDashboard writes the page and then the sidecars; ok=false when no
// path could be written.
func dbWriteDashboard(c *dbCtx, html, version string) (string, bool) {
	text := strings.ReplaceAll(html, "\n", "\r\n")
	paths := dbWritePaths(c)
	wrote := false
	for _, p := range paths {
		if dbReplaceFile(p, ".dash-*.tmp", text) {
			wrote = true
		}
	}
	if !wrote {
		return "", false
	}
	meta := pyDumps(pyObj{{"version", version}, {"shape", dbShapeMarker}}, true, false)
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			dbReplaceFile(dbMetaPath(p), ".dashmeta-*.tmp", meta)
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
	core := strings.TrimLeft(pyStrip(s), "vV")
	core, _, _ = strings.Cut(core, "+")
	core, _, _ = strings.Cut(core, "-")
	parts := append(strings.Split(core, "."), "0", "0", "0")[:3]
	out := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(pyStrip(p))
		if err != nil {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

// dbOnDiskIsNewer: a real page on disk was written by a strictly newer version.
func dbOnDiskIsNewer(html, version string) bool {
	mine, ok := dbParseSemver(version)
	if !ok {
		return false
	}
	st, err := os.Stat(html)
	if err != nil || st.Size() < dbMinValidBytes {
		return false
	}
	f := ptQReadJSON(dbMetaPath(html), false)
	if f.state != ptQFileOK {
		return false
	}
	theirsRaw, _ := dbGet(f.v, "version")
	theirs, ok := dbParseSemver(theirsRaw)
	return ok && slices.Compare(theirs, mine) > 0
}

// dbThrottled: a quiet, unforced build skips a page younger than 60 s.
func dbThrottled(c *dbCtx) bool {
	if !c.Quiet || c.Force {
		return false
	}
	st, err := os.Stat(c.DashboardPath)
	return err == nil && c.Now().Sub(st.ModTime()) < dbThrottleAge
}
