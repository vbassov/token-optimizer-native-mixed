package main

// db_quality.go: the context-quality card (unit "quality"). Mirrors
// skills/token-optimizer/scripts/_measure/quality_archive.py
// _collect_quality_for_dashboard and _find_current_session_jsonl, with
// runtime_env.detect_runtime / runtime_name_for_humans. The parse and the
// score are the PostToolUse quality port (pt_quality_parse.go
// parseJSONLForQualityRaw, pt_quality_score.go computeQualityScoreRaw),
// called without a checkpoint and with session_id None.
//
// Python wraps the whole collection in `except Exception: return None`: an
// OSError the port can name (stat, listing) becomes None here too; anything
// the quality port cannot judge (ptQFail) still hands the build off.

import (
	"os"
	"path/filepath"
	"strings"
)

func init() {
	dbRegister(dbUnit{ID: "quality", Keys: []string{"quality"}, Build: dbQualityBuild})
}

func dbQualityBuild(c *dbCtx) (pyObj, error) {
	return pyObj{{"quality", dbQualityCollect(c)}}, nil
}

// dbQualityCollect is _collect_quality_for_dashboard(): the result dict, or nil (None).
func dbQualityCollect(c *dbCtx) any {
	path, ok := dbQualityNewestTranscript(c)
	if !ok {
		return nil
	}
	qd, _ := c.Env.parseJSONLForQualityRaw(path, nil)
	if qd == nil {
		return nil // ParseFailure ("unreadable", "too_large") is falsy
	}
	result := c.Env.computeQualityScoreRaw(qd, "")
	result = pyObjSet(result, "total_messages", int64(len(qd.Messages)))
	result = pyObjSet(result, "decisions_found", int64(len(qd.Decisions)))
	// detect_runtime() is always "claude"; dbNewCtx refuses the remote hosts
	// runtime_name_for_humans() would label differently.
	result = pyObjSet(result, "runtime", "claude")
	result = pyObjSet(result, "runtime_label", "Claude Code")
	result = pyObjSet(result, "session_file", ptQPathName(path))
	// quality_data.get("estimated") is never set by the parser.
	return result
}

// dbQualityNewestTranscript is _find_current_session_jsonl(): the
// globally newest CLAUDE_DIR/projects/*/*.jsonl by st_mtime. ok=false is
// None, or an OSError the caller's `except Exception` turns into None.
func dbQualityNewestTranscript(c *dbCtx) (string, bool) {
	base := filepath.Join(c.ClaudeDir, "projects")
	if !ptQExists(base) {
		return "", false
	}
	dirs, err := os.ReadDir(base) // iterdir(): an OSError escapes to the except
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
		ents, err := os.ReadDir(dir) // pathlib's glob skips an unreadable directory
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
	best, tie := -1, false
	for i := range all {
		st, err := os.Stat(all[i].path) // f.stat() inside max(): an OSError escapes
		if err != nil {
			return "", false
		}
		all[i].mtime = colStatMtime(st)
		switch {
		case best < 0 || all[i].mtime > all[best].mtime:
			best, tie = i, false
		case all[i].mtime == all[best].mtime:
			tie = true
		}
	}
	if tie {
		// max() keeps the first in scandir order, which is not os.ReadDir's.
		ptQFail("db_quality_mtime_tie")
	}
	return all[best].path, true
}
