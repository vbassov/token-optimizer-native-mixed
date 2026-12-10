//go:build windows

package main

// mt_readcache_windows.go: `toidx read-cache-clear [--session ID] [--quiet|-q]`
// and `toidx read-cache-stats [--session ID]` (cli.py "read-cache-clear" /
// "read-cache-stats", which run read_cache.py --clear / --stats as a child:
// read_cache.handle_clear and handle_stats). The child's exit status never
// reaches measure.py's, so both exit 0, also where the child crashes (its
// traceback becomes one "[Token Optimizer] error:" line on stderr).

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// mtStorePruneBudget bounds cleanup_old_stores in `read-cache-clear`.
const mtStorePruneBudget = 5 * time.Second

// mtReadCacheSetup is the shared preamble: a local host and the snapshot
// dir. measure.py does nothing when read_cache.py is missing; this port runs
// either way (the Python file is deleted at cut-over), so it needs no plugin
// root: the snapshot dir and the session stores do not depend on it.
func mtReadCacheSetup() (snap string, present bool) {
	ptPluginRoot = exFindPluginRoot()
	if !ptLocalHost() {
		ptQFail(avWhyRemoteHost)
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

// mtHandoff runs fn, turning a ptQFail into exit 75. An mcFail is the
// traceback of the read_cache.py child: measure.py ignores the child's exit
// status, so the message goes to stderr and the exit stays 0.
func mtHandoff(fn func() int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case ptQUnsure:
				code = dmExitHandoff
			case mcBroken:
				_, _ = io.WriteString(os.Stderr, "[Token Optimizer] error: "+b.why+"\n")
				code = 0
			default:
				panic(r)
			}
		}
	}()
	return fn()
}

// mtCacheSafeID is read_cache's re.sub(r"[^a-zA-Z0-9_-]", "", sid) or "unknown"
// (_cache_path, _decisions_log_path).
func mtCacheSafeID(sid string) string {
	var b strings.Builder
	for i := 0; i < len(sid); i++ {
		if c := sid[i]; c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			b.WriteByte(c)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// mtStoreSID is SessionStore's _sanitize_session_id(sid): the id itself, or
// for an id outside [a-zA-Z0-9_-]+ a fresh "fallback-<12 hex>" store (Python
// creates and opens it, so this port does too). An id with a trailing
// newline (`$` matches before it) hands off.
func mtStoreSID(sid string) string {
	if ptSessionIDOK(sid) {
		return sid
	}
	if strings.HasSuffix(sid, "\n") && ptSessionIDOK(sid[:len(sid)-1]) {
		ptQFail("session id with a trailing newline (SessionStore keeps it)")
	}
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		ptQFail("no random source for the fallback session store")
	}
	return "fallback-" + hex.EncodeToString(buf[:])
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
			storeSID := mtStoreSID(sid)
			// Past here nothing hands off: the store is cleared first.
			if !(&pcClearJob{snap: snap, sid: storeSID}).clearFileReads() {
				_, _ = io.WriteString(stderr, "[read_cache] clear_file_entries failed: session store unavailable\n")
				return 0
			}
			safe := mtCacheSafeID(sid)
			cp := filepath.Join(cacheDir, safe+".json")
			if ssStructExists(cp) {
				if err := mtUnlink(cp); err != nil {
					_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
					return 0
				}
			}
			decisions := filepath.Join(cacheDir, "decisions")
			if err := mkdirLeafMode(decisions, 0o700); err != nil {
				_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
				return 0
			}
			if dp := filepath.Join(decisions, safe+".jsonl"); ssStructExists(dp) {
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
			deleted := ptCleanupOldStores(snap, "", time.Now().Add(mtStorePruneBudget))
			if !quiet {
				extra := ""
				if deleted > 0 {
					extra = ", pruned " + strconv.Itoa(deleted) + " old session stores"
				}
				_, _ = io.WriteString(stderr, "[Read Cache] Cleared all caches"+extra+"\n")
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
		s := newPtStore(snap, mtStoreSID(sid))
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

		decisions, reasons, replacements := jsonObj{}, jsonObj{}, jsonObj{}
		var eligible, repeats, avoided int64
		decDir := filepath.Join(snap, "read-cache", "decisions")
		if err := mkdirLeafMode(decDir, 0o700); err != nil {
			mcFail("cannot create " + decDir + ": " + mtErrText(err)) // _decisions_log_path raises
		}
		m := &surMasker{}
		if lp := filepath.Join(decDir, mtCacheSafeID(sid)+".jsonl"); ssStructExists(lp) {
			if raw, err := os.ReadFile(lp); err == nil {
				if !utf8Valid(raw) {
					// read_text(encoding="utf-8") raises UnicodeDecodeError, which
					// `except OSError` does not catch.
					mcFail("'utf-8' codec can't decode the decisions log " + lp)
				}
				for _, l := range splitLines(ssDmnUniversalNewlines(string(raw))) {
					v, ok := mtLoads(m, l)
					if !ok {
						continue
					}
					ev, ok := v.(jsonObj)
					if !ok {
						mcFail(mtNoGet(v))
					}
					str := func(k string) string {
						x := ptQGet(ev, k, "")
						if !ptQTruthy(x) {
							return ""
						}
						return mtPyStr(x, m)
					}
					decisions = mtInc(decisions, str("decision"), 1)
					if rc := str("reason_code"); rc != "" {
						reasons = mtInc(reasons, rc, 1)
					}
					if rt := ptQGet(ev, "replacement_type", nil); ptQTruthy(rt) {
						replacements = mtInc(replacements, mtPyStr(rt, m), 1)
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
		out = mtUnmaskDumped(jsonDumpsIndent(jsonObj{
			{"session_id", sid},
			{"cached_files", int64(len(files))},
			{"total_reads", reads},
			{"total_tokens_cached", tokens},
			{"decisions", decisions},
			{"structure", jsonObj{
				{"eligible_events", eligible},
				{"repeat_replacement_events", repeats},
				{"actual_tokens_avoided", avoided},
				{"replacement_types", replacements},
				{"reason_codes", reasons},
			}},
		}, true), m) + "\n"
		return 0
	})
	if code == 0 && out != "" {
		_, _ = io.WriteString(ptTextStdout(os.Stdout), out)
	}
	return code
}
