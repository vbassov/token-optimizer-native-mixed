package quality

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// PfCurrentTranscript is _current_jsonl_for_hook(session_id): the session's
// transcript by id, else the newest one of all projects. found=false is None.
func PfCurrentTranscript(e *platform.Env, hookSID string) (string, bool) {
	projects := filepath.Join(e.ClaudeDir, "projects")
	entries, err := os.ReadDir(projects)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		pyx.PtQFail("projects directory that cannot be listed")
	}
	var dirs []string
	for _, en := range entries {
		if st, err := os.Stat(filepath.Join(projects, en.Name())); err == nil && st.IsDir() {
			dirs = append(dirs, en.Name())
		}
	}
	if safe := pyx.PtSanitizeSessionID(hookSID); hookSID != "" && safe != "unknown" {
		var hit string
		var hitAt time.Time
		for _, d := range dirs {
			cand := filepath.Join(projects, d, safe+".jsonl")
			// Several projects can hold the id: the newest copy is the session's.
			if st, err := os.Stat(cand); err == nil && (hit == "" || st.ModTime().After(hitAt)) {
				hit, hitAt = cand, st.ModTime()
			}
		}
		if hit != "" {
			return hit, true
		}
	}
	var best string
	var bestAt float64 // st_mtime: max() keeps the first of two equal floats
	for _, d := range dirs {
		files, err := os.ReadDir(filepath.Join(projects, d))
		if err != nil {
			pyx.PtQFail("project directory that cannot be listed")
		}
		for _, f := range files {
			name := f.Name()
			if len(name) < 6 || !strings.EqualFold(name[len(name)-6:], ".jsonl") || !pyx.PtQASCII(name[len(name)-6:]) {
				continue // glob("*.jsonl"): case-insensitive on Windows
			}
			p := filepath.Join(projects, d, name)
			st, err := os.Stat(p)
			if err != nil {
				pyx.PtQFail("transcript that cannot be stat'ed")
			}
			at := float64(st.ModTime().Unix()) + float64(st.ModTime().Nanosecond())*1e-9
			if best == "" || at > bestAt {
				best, bestAt = p, at
			}
		}
	}
	return best, best != ""
}
