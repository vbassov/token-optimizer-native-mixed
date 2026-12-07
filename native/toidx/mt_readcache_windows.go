//go:build windows

package main

// mt_readcache_windows.go: `toidx read-cache-clear [--session ID] [--quiet|-q]`
// and `toidx read-cache-stats [--session ID]` (cli.py "read-cache-clear" /
// "read-cache-stats", which run read_cache.py --clear / --stats as a child:
// read_cache.handle_clear and handle_stats). The child's exit status never
// reaches measure.py's, so both exit 0.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// mtReadCacheSetup is the shared preamble: the plugin root (read_cache.py
// must exist, else measure.py does nothing), a local host and the snapshot dir.
func mtReadCacheSetup() (snap string, present bool) {
	ptPluginRoot = exFindPluginRoot()
	if ptPluginRoot == "" {
		ptQFail("plugin root not found")
	}
	if !ssStructExists(filepath.Join(ptPluginRoot, "skills", "token-optimizer", "scripts", "read_cache.py")) {
		return "", false
	}
	if !ptLocalHost() {
		ptQFail("not a local host (snapshot dir resolution)")
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		ptQFail("snapshot dir")
	}
	return snap, true
}

// mtSessionArg is the last `--session X` (X may be any word).
func mtSessionArg(args []string, def string) string {
	sid := def
	for i, a := range args {
		if a == "--session" && i+1 < len(args) {
			sid = args[i+1]
		}
	}
	return sid
}

// mtHandoff runs fn, turning a ptQFail into exit 75.
func mtHandoff(fn func() int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			if _, is := r.(ptQUnsure); !is {
				panic(r)
			}
			code = dmExitHandoff
		}
	}()
	return fn()
}

func runReadCacheClear(args []string) int {
	sid := mtSessionArg(args, "all")
	quiet := containsStr(args, "--quiet") || containsStr(args, "-q")
	stderr := ptTextStdout(os.Stderr)
	return mtHandoff(func() int {
		snap, present := mtReadCacheSetup()
		if !present {
			return 0
		}
		cacheDir := filepath.Join(snap, "read-cache")
		switch {
		case sid != "" && sid != "all":
			if !ptSessionIDOK(sid) {
				ptQFail("session id SessionStore would sanitize")
			}
			// Past here nothing hands off: the store is cleared first.
			if !(&pcClearJob{snap: snap, sid: sid}).clearFileReads() {
				_, _ = io.WriteString(stderr, "[read_cache] clear_file_entries failed: session store unavailable\n")
				return 0
			}
			cp := filepath.Join(cacheDir, sid+".json")
			if ssStructExists(cp) {
				if err := mtUnlink(cp); err != nil {
					_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
					return 0
				}
			}
			decisions := filepath.Join(cacheDir, "decisions")
			if err := pyMkdir(decisions, 0o700); err != nil {
				_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
				return 0
			}
			if dp := filepath.Join(decisions, sid+".jsonl"); ssStructExists(dp) {
				_ = mtUnlink(dp)
			}
			if !quiet {
				_, _ = io.WriteString(stderr, "[Read Cache] Cleared cache for session "+sid+"\n")
			}
		case sid == "all" && ssStructExists(cacheDir):
			glob := func(dir, ext string) []string {
				ents, err := os.ReadDir(dir)
				if err != nil {
					return nil
				}
				var out []string
				for _, e := range ents {
					if strings.HasSuffix(strings.ToLower(e.Name()), ext) {
						out = append(out, filepath.Join(dir, e.Name()))
					}
				}
				return out
			}
			for _, p := range glob(cacheDir, ".json") {
				if err := mtUnlink(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
					_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
					return 0
				}
			}
			for _, p := range glob(cacheDir, ".tmp") {
				_ = mtUnlink(p)
			}
			if decisions := filepath.Join(cacheDir, "decisions"); ssStructExists(decisions) {
				for _, p := range glob(decisions, ".jsonl") {
					_ = mtUnlink(p)
				}
			}
			// cleanup_old_stores() prunes nothing on Windows (no fcntl).
			if !quiet {
				_, _ = io.WriteString(stderr, "[Read Cache] Cleared all caches\n")
			}
		}
		return 0
	})
}

func runReadCacheStats(args []string) int {
	sid := mtSessionArg(args, "unknown")
	var out string
	code := mtHandoff(func() int {
		snap, present := mtReadCacheSetup()
		if !present {
			return 0
		}
		if !ptSessionIDOK(sid) {
			ptQFail("session id SessionStore would sanitize")
		}
		s := newPtStore(snap, sid)
		defer s.close()
		db, err := s.connect()
		if err != nil {
			ptQFail("session store connect failed")
		}
		rows, err := db.query("SELECT file_path, read_count, tokens_est, ranges_seen FROM file_reads")
		if err != nil {
			ptQFail("file_reads query failed")
		}
		type entry struct{ reads, tokens any }
		files := map[string]entry{}
		for _, r := range rows {
			fp, ok := r[0].(string)
			if !ok {
				ptQFail("file_path that is not a str")
			}
			if b, isBlob := r[3].([]byte); isBlob && len(b) > 0 {
				ptQFail("ranges_seen blob")
			}
			files[fp] = entry{r[1], r[2]}
		}
		var reads, tokens int64
		for _, e := range files {
			reads += mtPyInt(e.reads)
			tokens += mtPyInt(e.tokens)
		}

		decisions, reasons, replacements := pyObj{}, pyObj{}, pyObj{}
		var eligible, repeats, avoided int64
		decDir := filepath.Join(snap, "read-cache", "decisions")
		if err := pyMkdir(decDir, 0o700); err != nil {
			ptQFail("decisions dir mkdir raised")
		}
		if lp := filepath.Join(decDir, sid+".jsonl"); ssStructExists(lp) {
			if raw, err := os.ReadFile(lp); err == nil {
				if !utf8Valid(raw) {
					ptQFail("decisions log that is not UTF-8")
				}
				for _, l := range pySplitlines(ssDmnUniversalNewlines(string(raw))) {
					v, err := pyJSONLoads(l)
					if err != nil {
						if err == errPyJSONDecode {
							continue
						}
						ptQFail("decisions line this port does not parse")
					}
					ev, ok := v.(pyObj)
					if !ok {
						ptQFail("decisions event that is not a dict")
					}
					str := func(k string) string {
						x := ptQGet(ev, k, "")
						if !ptQTruthy(x) {
							return ""
						}
						return upsPyStr(x)
					}
					decisions = mtInc(decisions, str("decision"), 1)
					if rc := str("reason_code"); rc != "" {
						reasons = mtInc(reasons, rc, 1)
					}
					if rt := ptQGet(ev, "replacement_type", nil); ptQTruthy(rt) {
						replacements = mtInc(replacements, upsPyStr(rt), 1)
					}
					if ptQTruthy(ptQGet(ev, "eligible", nil)) {
						eligible++
					}
					if mtPyInt(ptQGet(ev, "repeat_replacement_count", int64(0))) > 1 {
						repeats++
					}
					if ptQTruthy(ptQGet(ev, "actual_substitution", nil)) {
						avoided += mtPyInt(ptQGet(ev, "net_saved_tokens_est", int64(0)))
					}
				}
			}
		}
		out = pyDumpsIndent(pyObj{
			{"session_id", sid},
			{"cached_files", int64(len(files))},
			{"total_reads", reads},
			{"total_tokens_cached", tokens},
			{"decisions", decisions},
			{"structure", pyObj{
				{"eligible_events", eligible},
				{"repeat_replacement_events", repeats},
				{"actual_tokens_avoided", avoided},
				{"replacement_types", replacements},
				{"reason_codes", reasons},
			}},
		}, true) + "\n"
		return 0
	})
	if code == 0 && out != "" {
		_, _ = io.WriteString(ptTextStdout(os.Stdout), out)
	}
	return code
}
