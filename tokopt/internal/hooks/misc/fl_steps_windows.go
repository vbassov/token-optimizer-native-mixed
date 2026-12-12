//go:build windows

package hookmisc

// fl_steps_windows.go: the steps of a due flush (lifecycle.py:176-267). A step
// this port is not sure of is skipped and logged (flSure). Every step swallows
// its own errors.

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- 4. collect -------------------------------------------------------------------------

// collect is the worker's collect block: the first-ever run is a deep
// backfill (.initial-backfill-done / .initial-backfill-attempts), then
// `tokopt collect --days N --quiet --hook --worker`.
func (c *flCtx) collect() {
	done := filepath.Join(c.snap, ".initial-backfill-done")
	attemptsPath := filepath.Join(c.snap, ".initial-backfill-attempts")
	var deep, raised bool
	var days, attempts, maxAttempts int64 = 90, 0, 0
	if !flSure("collect-block", func() {
		_, err := os.Stat(done)
		switch {
		case err == nil:
		case flExistsFalse(err):
			deep = true
		default:
			raised = true // Path.exists() raises: the block's `except Exception` skips it all
			return
		}
		if deep {
			e := flEnv()
			days = quality.IntEnv(e, "TOKEN_OPTIMIZER_INITIAL_BACKFILL_DAYS", collect.InitialBackfillDays)
			maxAttempts = quality.IntEnv(e, "TOKEN_OPTIMIZER_INITIAL_BACKFILL_MAX_ATTEMPTS", collect.ColInitialBackfillMax)
			attempts = flReadAttempts(attemptsPath)
		}
	}) || raised {
		return
	}
	if deep {
		// Counted BEFORE the heavy call, so a killed run still counts.
		if os.MkdirAll(c.snap, 0o777) == nil {
			_ = os.WriteFile(attemptsPath, []byte(strconv.FormatInt(attempts+1, 10)), 0o666)
		}
		if attempts+1 >= maxAttempts {
			_ = flTouch(done)
		}
	}
	if !flNativeCollect(days) {
		flLog("step collect: failed")
		return
	}
	if deep && os.MkdirAll(c.snap, 0o777) == nil {
		_ = flTouch(done)
	}
}

// flExistsFalse: the stat error for which pathlib's Path.exists() returns
// False (_ignore_error: ENOENT, or the Windows errors 21 not ready, 123
// invalid name, 1921 cannot resolve); any other OSError (access denied, a
// sharing violation) is raised.
func flExistsFalse(err error) bool {
	if os.IsNotExist(err) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case 21, 123, 1921:
			return true
		}
	}
	return false
}

// flReadAttempts is int(attempts_marker.read_text().strip() or "0") with
// (OSError, ValueError) -> 0. A damaged count (non-ASCII digits, near the
// int64 limits) is 0 too.
func flReadAttempts(path string) int64 {
	raw, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(raw) {
		return 0
	}
	s := pyx.StripSpace(flUniversalNewlines(string(raw)))
	if s == "" {
		return 0
	}
	v, valid, sure := pyx.IntStr(s)
	if !valid || !sure || v >= 1<<62 || v <= -(1<<62) {
		return 0
	}
	return v
}

// flNativeCollect is `tokopt collect ... --hook --worker` as a child (stdin
// NUL, 1800 s timeout), true on exit 0 or a timeout. TOKEN_OPTIMIZER_TOKOPT_BIN
// picks the binary; otherwise it is this binary. TOKEN_OPTIMIZER_NATIVE_INDEX=0
// (caches off) skips it, as before.
func flNativeCollect(days int64) bool {
	if os.Getenv("TOKEN_OPTIMIZER_NATIVE_INDEX") == "0" {
		return false
	}
	bin := os.Getenv("TOKEN_OPTIMIZER_TOKOPT_BIN")
	if bin != "" {
		if st, err := os.Stat(bin); err != nil || !st.Mode().IsRegular() {
			return false
		}
	} else {
		exe, err := os.Executable()
		if err != nil {
			return false
		}
		bin = exe
	}
	cmd := exec.Command(bin, "collect", "--days", strconv.FormatInt(days, 10), "--quiet", "--hook", "--worker")
	cmd.Env = flChildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: quality.PtQCreateNoWindow}
	if err := cmd.Start(); err != nil {
		return false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(1800 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		return true // killed: banked progress stays, like a swallowed _HookTimeout
	}
}

// ---- 5. dashboard -----------------------------------------------------------------------

// flDashRebuildEvery is the shortest gap between two dashboard rebuilds a
// flush starts (counted from the last page write or the last spawn).
const flDashRebuildEvery = 10 * time.Minute

// flDashRebuildStamp is touched each time a flush starts a rebuild.
const flDashRebuildStamp = "dashboard.flush-rebuild.stamp"

// dashboard starts the detached dashboard rebuild (the self-heal child of
// SsDashSpawnSelfheal: dashboard.selfheal.build.lock, the 600 s ceiling and
// the 24 h backoff) when flDashRebuildDue says so. It never builds in this
// process: a build takes longer than the whole flush budget. Every failure is
// swallowed. A started rebuild is normal and leaves only the stamp: the
// hand-off log is for what the worker skipped.
func (c *flCtx) dashboard() {
	var sc *settings.SsCtx
	var due bool
	if !flSure("dashboard", func() {
		e := flEnv()
		if e.TrendsDB == nil {
			return
		}
		trends, ok := e.TrendsDB()
		if !ok {
			return
		}
		now := time.Now()
		due = flDashRebuildDue(now, flMtime(filepath.Join(c.snap, "dashboard.html")),
			flMtime(filepath.Join(c.snap, flDashRebuildStamp)),
			flLatest(flMtime(trends), flMtime(trends+"-wal")))
		sc = &settings.SsCtx{In: map[string]any{}, Now: now, Plan: settings.HookPlan{Root: c.root, Env: flChildEnv()},
			Home: c.home, Snap: c.snap, Env: e}
	}) || !due {
		return
	}
	flSwallow(func() {
		if SsDashSpawnSelfheal(sc) {
			_ = flTouch(filepath.Join(c.snap, flDashRebuildStamp))
		}
	})
}

// flDashRebuildDue decides whether a flush starts a dashboard rebuild: not
// within flDashRebuildEvery of the last page write (built) or the last spawn
// (spawned), and only when the data (changed: the newest trends.db / -wal
// mtime) is newer than the page. No page at all counts as changed. A time in
// the future (clock skew) counts as recent.
func flDashRebuildDue(now, built, spawned, changed time.Time) bool {
	for _, t := range []time.Time{built, spawned} {
		if !t.IsZero() && now.Sub(t) < flDashRebuildEvery {
			return false
		}
	}
	if built.IsZero() {
		return true
	}
	return changed.After(built)
}

// flMtime is the file's modification time, zero when it cannot be stat'ed.
func flMtime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

func flLatest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// ---- 6. checkpoint ----------------------------------------------------------------------

// checkpoint is _flush_capture_checkpoint(args): compact_capture(trigger,
// backfill_tools=True, session_id, transcript_path) and the "stop_capture"
// status line. A given transcript path is confined (the Stop hook's capture,
// st_capture.go); without one the session's transcript is inferred
// (_current_jsonl_for_hook) and used only when it is a plain path inside the
// projects directory. Anything else is skipped.
func (c *flCtx) checkpoint() {
	trigger, sid, transcript := "end", "", ""
	for i, a := range c.args {
		if i+1 >= len(c.args) {
			break
		}
		switch a {
		case "--trigger":
			trigger = c.args[i+1]
		case "--session-id":
			sid = c.args[i+1]
		case "--transcript-path":
			transcript = c.args[i+1]
		}
	}
	var capture func() string
	if !flSure("checkpoint", func() {
		e := flEnv()
		cacheOf := func(file string) pyx.Dict {
			if quality.PtQExists(file) {
				return quality.PtQReadQualityCache(quality.CachePathFor(e, file))
			}
			return nil
		}
		var args quality.PtQCaptureArgs
		if transcript != "" {
			file, inside := quality.ConfineTranscriptPathOpt(e, transcript, true)
			if !inside {
				capture = func() string { return "" } // compact_capture returns None
				return
			}
			args = quality.PtQCaptureArgs{Transcript: transcript, SessionID: sid, Trigger: trigger, Cache: cacheOf(file),
				ParseCold: true, ResolveMissing: true, Confined: file}
		} else {
			args = quality.InferredCaptureArgs(e, sid, trigger)
		}
		args.Git = quality.NewPtQGitPrefetch() // git runs from the end of the dry run on
		quality.CompactCapture(e, args, true)
		var once sync.Once
		e.RedactStatus = func() { once.Do(func() { redact.WriteStatus(time.Now()) }) }
		capture = func() string { return quality.CompactCapture(e, args, false) }
	}) {
		return
	}
	redact.CustomReset()
	path := ""
	if flSwallow(func() { path = capture() }) {
		return // compact_capture raised: no status line
	}
	result := "no checkpoint written (session transcript not found)"
	if path != "" {
		result = "ok: checkpoint written"
	}
	c.status("stop_capture", result)
}

// ---- 7. retention -----------------------------------------------------------------------

// qualityCache is _cleanup_quality_cache() (pt_quality_ckretention.go).
func (c *flCtx) qualityCache() {
	if flSure("quality-cache", func() { quality.CleanupQualityCache(flEnv(), true) }) {
		flSwallow(func() { quality.CleanupQualityCache(flEnv(), false) })
	}
}

// events is _rotate_checkpoint_events() (pt_quality_ckretention.go).
func (c *flCtx) events() {
	if flSure("events", func() { quality.RotateCheckpointEvents(flEnv(), true) }) {
		flSwallow(func() { quality.RotateCheckpointEvents(flEnv(), false) })
	}
}

// archives is archive_result.cleanup_old_archives() (pt_cleanup.go), after a
// read-only check that the port deletes exactly what Python would.
func (c *flCtx) archives() {
	var roots []string
	if !flSure("archives", func() {
		var ok bool
		if roots, ok = posttool.ArchiveRoots(); !ok {
			pyx.Fail("archive roots")
		}
		flArchivesSure(roots)
	}) {
		return
	}
	flSwallow(func() { posttool.CleanupOldArchives(roots, "") })
}

// flStorePruneBudget bounds the session-store prune of one flush.
const flStorePruneBudget = 2 * time.Second

// stores is session_store.cleanup_old_stores() (pt_store_prune_windows.go).
// Python runs it only from `read_cache --clear` for every session, and on
// Windows prunes nothing; the flush runs it so stores really age out.
func (c *flCtx) stores() {
	flSwallow(func() {
		stop := time.Now().Add(flStorePruneBudget)
		if !c.end.IsZero() && c.end.Before(stop) {
			stop = c.end
		}
		store.PtCleanupOldStores(c.snap, "", stop) // normal work: nothing for the hand-off log
	})
}

// flArchivesSure fails (pyx.Fail) where posttool.CleanupOldArchives could delete
// something cleanup_old_archives keeps: a non-ASCII knob (int() reads other
// digits), a session directory that is a junction or another reparse point
// (Python's is_symlink() says no and rmtree refuses it), a name whose lease
// file Python sanitizes, an .active marker that cannot be stat'ed (Python
// then protects the session), and, in a protected session whose entries may
// be pruned, a *.JSON name in another case or a manifest whose lines Python
// would read differently.
func flArchivesSure(roots []string) {
	for _, k := range []string{"TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", "TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_FILES",
		"TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_BYTES", "TOKEN_OPTIMIZER_ARCHIVE_ACTIVE_GRACE_SECONDS"} {
		if v, ok := os.LookupEnv(k); ok && (!pyx.PtQASCII(v) || strings.ContainsRune(v, utf8.RuneError)) {
			pyx.Fail("non-ASCII " + k)
		}
	}
	now := platform.Now()
	for _, root := range roots {
		st, err := os.Lstat(root)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.Mode()&os.ModeIrregular != 0 {
			pyx.Fail("archive root that is a reparse point")
		}
		entries, err := settings.PtReadDirUnsorted(root)
		if err != nil {
			continue
		}
		for _, en := range entries {
			name := en.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			dir := filepath.Join(root, name)
			dst, err := os.Lstat(dir)
			if err != nil {
				continue
			}
			if dst.Mode()&os.ModeIrregular != 0 {
				pyx.Fail("archive session directory that is a reparse point")
			}
			if dst.Mode()&os.ModeSymlink != 0 || !dst.IsDir() {
				continue
			}
			if pyx.SanitizeSessionID(name) != name {
				pyx.Fail("archive session directory whose lease name Python sanitizes")
			}
			if _, err := os.Lstat(filepath.Join(dir, ".active")); err != nil && !os.IsNotExist(err) {
				pyx.Fail("archive .active marker that cannot be stat'ed")
			}
			if posttool.SessionActive(dir, now) {
				flArchiveDirSure(dir)
			}
		}
	}
}

// flArchiveDirSure checks what _prune_session_entries reads in a protected
// session: the *.json glob (case-insensitive on Windows) and the manifest.
func flArchiveDirSure(dir string) {
	entries, err := settings.PtReadDirUnsorted(dir)
	if err != nil {
		return
	}
	for _, en := range entries {
		n := en.Name()
		if strings.HasSuffix(strings.ToLower(n), ".json") && !strings.HasSuffix(n, ".json") {
			pyx.Fail("archive entry whose .json suffix differs in case")
		}
	}
	manifest := filepath.Join(dir, "manifest.jsonl")
	st, err := os.Lstat(manifest)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		pyx.Fail("archive manifest that cannot be read")
	}
	if !utf8.Valid(raw) {
		pyx.Fail("archive manifest that is not UTF-8")
	}
	for _, line := range pyx.SplitLines(flUniversalNewlines(string(raw))) {
		pv, perr := pyx.Loads(line)
		if perr == pyx.ErrPyJSONUnsure {
			pyx.Fail("archive manifest line this port cannot judge")
		}
		var rec map[string]any // what ptPruneEntries reads
		gerr := json.Unmarshal([]byte(line), &rec)
		if (perr == nil) != (gerr == nil) {
			pyx.Fail("archive manifest line read differently")
		}
		if perr != nil {
			continue
		}
		obj, isObj := pv.(pyx.Dict)
		if !isObj || rec == nil {
			pyx.Fail("archive manifest line that is not an object") // record.get raises AttributeError
		}
		pyID, pyIsStr := "", false
		for _, kv := range obj { // a repeated key: the last one wins in json.loads
			if kv.K == "tool_use_id" {
				pyID, pyIsStr = kv.V.(string)
			}
		}
		goID, goIsStr := rec["tool_use_id"].(string)
		if pyIsStr != goIsStr || pyID != goID {
			pyx.Fail("archive manifest tool_use_id read differently")
		}
	}
}
