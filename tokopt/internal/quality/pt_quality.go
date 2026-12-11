package quality

// pt_quality.go: the quality-cache --throttle-only subcommand, delegated by
// the runner to quality_cache_gate.main. Go
// answers only "not due": the throttle marker is missing or clearly younger
// than 120 s. A due tick imports measure.py and goes to Python.

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const ptQualityMarginS = 5.0

// ptPathStem is PureWindowsPath(p).stem: pathlib drops trailing separators and
// "." components first, and a bare root or drive has no name.
func ptPathStem(p string) string {
	for {
		p = strings.TrimRight(p, `/\`)
		if !strings.HasSuffix(p, "/.") && !strings.HasSuffix(p, `\.`) {
			break
		}
		p = p[:len(p)-1]
	}
	if p == "." || p == filepath.VolumeName(p) {
		return ""
	}
	return platform.PathStem(p)
}

// ptQualityMarkerName is quality_cache_gate._throttle_marker's file name.
func ptQualityMarkerName(in map[string]any) (string, bool) {
	identity := ""
	if fp, ok := in["transcript_path"].(string); ok && fp != "" {
		identity = ptPathStem(fp)
	} else if sid, ok := in["session_id"].(string); ok && sid != "" {
		var b strings.Builder
		for _, r := range sid {
			if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
				b.WriteRune(r)
			}
		}
		identity = b.String()
		if pyx.RuneLen(identity) < 6 {
			identity = "unknown"
		}
	}
	if identity == "" {
		return ".quality-cache-throttle", true
	}
	var b strings.Builder
	n := 0
	for _, r := range identity {
		if n == 128 {
			break
		}
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
		n++
	}
	return ".quality-cache-throttle-" + b.String(), true
}

// PtQualityIdle: the gate certainly returns without work.
func PtQualityIdle(in map[string]any, now time.Time) bool {
	if !platform.PtLocalHost() {
		return false // Cowork resolves the cache dir through plugin data
	}
	home, ok := platform.ClaudeHome()
	if !ok {
		return false
	}
	name, ok := ptQualityMarkerName(in)
	if !ok {
		return false
	}
	st, err := os.Stat(filepath.Join(home, "token-optimizer", name))
	if err != nil {
		return true // _tick_due: a missing or unreadable marker is not due
	}
	return now.Sub(st.ModTime()).Seconds() < 120-ptQualityMarginS
}
