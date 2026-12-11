package analytics

// db_quality.go: the context-quality card (unit "quality"). Mirrors
// skills/token-optimizer/scripts/_measure/quality_archive.py
// _collect_quality_for_dashboard and _find_current_session_jsonl, with
// runtime_env.detect_runtime / runtime_name_for_humans. The parse and the
// score are the PostToolUse quality port (pt_quality_parse.go
// quality.ParseJSONLForQualityRaw, pt_quality_score.go quality.ComputeQualityScoreRaw),
// called without a checkpoint and with session_id None.
//
// Python wraps the whole collection in `except Exception: return None`: an
// OSError the port can name (stat, listing) becomes None here too; anything
// the quality port cannot judge (pyx.PtQFail) still hands the build off.

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "quality", Keys: []string{"quality"}, Build: dbQualityBuild})
}

func dbQualityBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	return pyx.JsonObj{{K: "quality", V: dbQualityCollect(c)}}, nil
}

// dbQualityCollect is _collect_quality_for_dashboard(): the result dict, or nil (None).
func dbQualityCollect(c *dbcore.DbCtx) any {
	path, ok := dbQualityNewestTranscript(c)
	if !ok {
		return nil
	}
	qd, _ := quality.ParseJSONLForQualityRaw(c.Env, path, nil)
	if qd == nil {
		return nil // ParseFailure ("unreadable", "too_large") is falsy
	}
	result := quality.ComputeQualityScoreRaw(c.Env, qd, "")
	result = quality.JsonObjSet(result, "total_messages", int64(len(qd.Messages)))
	result = quality.JsonObjSet(result, "decisions_found", int64(len(qd.Decisions)))
	// detect_runtime() is always "claude"; dbcore.DbNewCtx refuses the remote hosts
	// runtime_name_for_humans() would label differently.
	result = quality.JsonObjSet(result, "runtime", "claude")
	result = quality.JsonObjSet(result, "runtime_label", "Claude Code")
	result = quality.JsonObjSet(result, "session_file", quality.PtQPathName(path))
	// quality_data.get("estimated") is never set by the parser.
	return result
}

// dbQualityNewestTranscript is _find_current_session_jsonl(): the
// globally newest CLAUDE_DIR/projects/*/*.jsonl by st_mtime. ok=false is
// None, or an OSError the caller's `except Exception` turns into None.
func dbQualityNewestTranscript(c *dbcore.DbCtx) (string, bool) {
	base := filepath.Join(c.ClaudeDir, "projects")
	if !quality.PtQExists(base) {
		return "", false
	}
	dirs, err := quality.ColListDir(base) // iterdir(): an OSError escapes to the except
	if err != nil {
		return "", false
	}
	type cand struct {
		path  string
		mtime float64
	}
	var all []cand
	for _, d := range dirs {
		dir := filepath.Join(base, d.Name())
		if st, err := os.Stat(dir); err != nil || !st.IsDir() { // is_dir() swallows OSError
			continue
		}
		ents, err := quality.ColListDir(dir) // pathlib's glob skips an unreadable directory
		if err != nil {
			continue
		}
		for _, e := range ents {
			// "*.jsonl": case-insensitive on Windows, dot files included,
			// directories too (the last pattern part matches any entry).
			name := e.Name()
			if len(name) < len(".jsonl") || !strings.EqualFold(name[len(name)-len(".jsonl"):], ".jsonl") {
				continue
			}
			all = append(all, cand{path: filepath.Join(dir, name)})
		}
	}
	if len(all) == 0 {
		return "", false
	}
	best := -1 // max() keeps the first of equal mtimes, in directory order
	for i := range all {
		st, err := os.Stat(all[i].path) // f.stat() inside max(): an OSError escapes
		if err != nil {
			return "", false
		}
		all[i].mtime = keepwarm.ColStatMtime(st)
		if best < 0 || all[i].mtime > all[best].mtime {
			best = i
		}
	}
	return all[best].path, true
}
