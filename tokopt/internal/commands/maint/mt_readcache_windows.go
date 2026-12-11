//go:build windows

package maint

// mt_readcache_windows.go: `tokopt read-cache-clear [--session ID] [--quiet|-q]`
// and `tokopt read-cache-stats [--session ID]` (cli.py "read-cache-clear" /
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	hookmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mtStorePruneBudget bounds cleanup_old_stores in `read-cache-clear`.
const mtStorePruneBudget = 5 * time.Second

// mtReadCacheSetup is the shared preamble: a local host and the snapshot
// dir. measure.py does nothing when read_cache.py is missing; this port runs
// either way (the Python file is deleted at cut-over), so it needs no plugin
// root: the snapshot dir and the session stores do not depend on it.
func mtReadCacheSetup() (snap string, present bool) {
	if !platform.PtLocalHost() {
		pyx.PtQFail(keepwarm.AvWhyRemoteHost)
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		pyx.PtQFail("snapshot dir")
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

// mtHandoff runs fn, turning a pyx.PtQFail into exit 75. An ledger.McFail is the
// traceback of the read_cache.py child: measure.py ignores the child's exit
// status, so the message goes to stderr and the exit stays 0.
func mtHandoff(fn func() int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case pyx.PtQUnsure:
				code = keepwarm.DmExitHandoff
			case keepwarm.McBroken:
				_, _ = io.WriteString(os.Stderr, "[Token Optimizer] error: "+b.Why+"\n")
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
	if store.PtSessionIDOK(sid) {
		return sid
	}
	if strings.HasSuffix(sid, "\n") && store.PtSessionIDOK(sid[:len(sid)-1]) {
		pyx.PtQFail("session id with a trailing newline (SessionStore keeps it)")
	}
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		pyx.PtQFail("no random source for the fallback session store")
	}
	return "fallback-" + hex.EncodeToString(buf[:])
}

func RunReadCacheClear(args []string) int {
	sid := mtSessionArg(args, "all")
	quiet := settings.ContainsStr(args, "--quiet") || settings.ContainsStr(args, "-q")
	stderr := checkpoint.PtTextStdout(os.Stderr)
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
			if !(&hookmisc.PcClearJob{Snap: snap, Sid: storeSID}).ClearFileReads() {
				_, _ = io.WriteString(stderr, "[read_cache] clear_file_entries failed: session store unavailable\n")
				return 0
			}
			safe := mtCacheSafeID(sid)
			cp := filepath.Join(cacheDir, safe+".json")
			if settings.SsStructExists(cp) {
				if err := mtUnlink(cp); err != nil {
					_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
					return 0
				}
			}
			decisions := filepath.Join(cacheDir, "decisions")
			if err := store.MkdirLeafMode(decisions, 0o700); err != nil {
				_, _ = io.WriteString(stderr, "[read_cache] "+mtErrText(err)+"\n")
				return 0
			}
			if dp := filepath.Join(decisions, safe+".jsonl"); settings.SsStructExists(dp) {
				_ = mtUnlink(dp)
			}
			if !quiet {
				_, _ = io.WriteString(stderr, "[Read Cache] Cleared cache for session "+sid+"\n")
			}
		case sid == "all" && settings.SsStructExists(cacheDir):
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
			if decisions := filepath.Join(cacheDir, "decisions"); settings.SsStructExists(decisions) {
				for _, p := range glob(decisions, ".jsonl") {
					_ = mtUnlink(p)
				}
			}
			deleted := store.PtCleanupOldStores(snap, "", time.Now().Add(mtStorePruneBudget))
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

func RunReadCacheStats(args []string) int {
	sid := mtSessionArg(args, "unknown")
	var out string
	code := mtHandoff(func() int {
		snap, present := mtReadCacheSetup()
		if !present {
			return 0
		}
		s := store.NewPtStore(snap, mtStoreSID(sid))
		defer s.Close()
		db, err := s.Connect()
		if err != nil {
			pyx.PtQFail("session store connect failed")
		}
		rows, err := db.Query("SELECT file_path, read_count, tokens_est, ranges_seen FROM file_reads")
		if err != nil {
			pyx.PtQFail("file_reads query failed")
		}
		type entry struct{ reads, tokens any }
		files := map[string]entry{}
		for _, r := range rows {
			fp, ok := r[0].(string)
			if !ok {
				pyx.PtQFail("file_path that is not a str")
			}
			if b, isBlob := r[3].([]byte); isBlob && len(b) > 0 {
				pyx.PtQFail("ranges_seen blob")
			}
			files[fp] = entry{r[1], r[2]}
		}
		var reads, tokens int64
		for _, e := range files {
			reads += mtPyInt(e.reads)
			tokens += mtPyInt(e.tokens)
		}

		decisions, reasons, replacements := pyx.JsonObj{}, pyx.JsonObj{}, pyx.JsonObj{}
		var eligible, repeats, avoided int64
		decDir := filepath.Join(snap, "read-cache", "decisions")
		if err := store.MkdirLeafMode(decDir, 0o700); err != nil {
			ledger.McFail("cannot create " + decDir + ": " + mtErrText(err)) // _decisions_log_path raises
		}
		m := &pyx.SurMasker{}
		if lp := filepath.Join(decDir, mtCacheSafeID(sid)+".jsonl"); settings.SsStructExists(lp) {
			if raw, err := os.ReadFile(lp); err == nil {
				if !quality.Utf8Valid(raw) {
					// read_text(encoding="utf-8") raises UnicodeDecodeError, which
					// `except OSError` does not catch.
					ledger.McFail("'utf-8' codec can't decode the decisions log " + lp)
				}
				for _, l := range pyx.SplitLines(analytics.SsDmnUniversalNewlines(string(raw))) {
					v, ok := MtLoads(m, l)
					if !ok {
						continue
					}
					ev, ok := v.(pyx.JsonObj)
					if !ok {
						ledger.McFail(MtNoGet(v))
					}
					str := func(k string) string {
						x := pyx.PtQGet(ev, k, "")
						if !pyx.PtQTruthy(x) {
							return ""
						}
						return MtPyStr(x, m)
					}
					decisions = MtInc(decisions, str("decision"), 1)
					if rc := str("reason_code"); rc != "" {
						reasons = MtInc(reasons, rc, 1)
					}
					if rt := pyx.PtQGet(ev, "replacement_type", nil); pyx.PtQTruthy(rt) {
						replacements = MtInc(replacements, MtPyStr(rt, m), 1)
					}
					if pyx.PtQTruthy(pyx.PtQGet(ev, "eligible", nil)) {
						eligible++
					}
					if mtPyInt(pyx.PtQGet(ev, "repeat_replacement_count", int64(0))) > 1 {
						repeats++
					}
					if pyx.PtQTruthy(pyx.PtQGet(ev, "actual_substitution", nil)) {
						avoided += mtPyInt(pyx.PtQGet(ev, "net_saved_tokens_est", int64(0)))
					}
				}
			}
		}
		out = mtUnmaskDumped(quality.JsonDumpsIndent(pyx.JsonObj{
			{K: "session_id", V: sid},
			{K: "cached_files", V: int64(len(files))},
			{K: "total_reads", V: reads},
			{K: "total_tokens_cached", V: tokens},
			{K: "decisions", V: decisions},
			{K: "structure", V: pyx.JsonObj{
				{K: "eligible_events", V: eligible},
				{K: "repeat_replacement_events", V: repeats},
				{K: "actual_tokens_avoided", V: avoided},
				{K: "replacement_types", V: replacements},
				{K: "reason_codes", V: reasons},
			}},
		}, true), m) + "\n"
		return 0
	})
	if code == 0 && out != "" {
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), out)
	}
	return code
}
