//go:build windows

package main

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
			days = e.intEnv("TOKEN_OPTIMIZER_INITIAL_BACKFILL_DAYS", colInitialBackfillDays)
			maxAttempts = e.intEnv("TOKEN_OPTIMIZER_INITIAL_BACKFILL_MAX_ATTEMPTS", colInitialBackfillMax)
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
	s := pyStrip(flUniversalNewlines(string(raw)))
	if s == "" {
		return 0
	}
	v, valid, sure := pyIntStr(s)
	if !valid || !sure || v >= 1<<62 || v <= -(1<<62) {
		return 0
	}
	return v
}

// flNativeCollect is `tokopt collect ... --hook --worker` as a child (stdin
// NUL, 1800 s timeout), true on exit 0 or a timeout. TOKEN_OPTIMIZER_TOIDX
// picks the binary; otherwise it is this binary.
func flNativeCollect(days int64) bool {
	if os.Getenv("TOKEN_OPTIMIZER_NATIVE_COLLECT") == "0" || os.Getenv("TOKEN_OPTIMIZER_NATIVE_INDEX") == "0" {
		return false
	}
	bin := os.Getenv("TOKEN_OPTIMIZER_TOIDX")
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
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: ptQCreateNoWindow}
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
// ssDashSpawnSelfheal: dashboard.selfheal.build.lock, the 600 s ceiling and
// the 24 h backoff) when flDashRebuildDue says so. It never builds in this
// process: a build takes longer than the whole flush budget. The hook back-off
// still skips it. Every failure is swallowed.
func (c *flCtx) dashboard() {
	var sc *ssCtx
	var due bool
	if !flSure("dashboard", func() {
		version := ssDmnVersion(&ssCtx{plan: hookPlan{root: c.root}})
		if flDashHookBackoffActive(c.snap, version, ptNow()) {
			return
		}
		e := flEnv()
		if e.trendsDB == nil {
			return
		}
		trends, ok := e.trendsDB()
		if !ok {
			return
		}
		now := time.Now()
		due = flDashRebuildDue(now, flMtime(filepath.Join(c.snap, "dashboard.html")),
			flMtime(filepath.Join(c.snap, flDashRebuildStamp)),
			flLatest(flMtime(trends), flMtime(trends+"-wal")))
		sc = &ssCtx{in: map[string]any{}, now: now, plan: hookPlan{root: c.root, env: flChildEnv()},
			home: c.home, snap: c.snap, env: e}
	}) || !due {
		return
	}
	flSwallow(func() {
		if ssDashSpawnSelfheal(sc) {
			_ = flTouch(filepath.Join(c.snap, flDashRebuildStamp))
			flLog("dashboard: detached rebuild started")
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

// flDashHookBackoffActive is lifecycle._dashboard_hook_backoff_active(): the
// dashboard.hook.backoff marker names this version and the dashboard was
// rewritten after it, less than an hour ago (5 s of clock skew allowed).
func flDashHookBackoffActive(snap, version string, now float64) bool {
	marker := filepath.Join(snap, "dashboard.hook.backoff")
	mst, err := os.Stat(marker)
	if err != nil {
		return false
	}
	dst, err := os.Stat(filepath.Join(snap, "dashboard.html"))
	if err != nil {
		return false
	}
	markerMtime := float64(mst.ModTime().UnixNano()) / 1e9
	dashMtime := float64(dst.ModTime().UnixNano()) / 1e9
	age := now - dashMtime
	if dashMtime < markerMtime || !(-5 <= age && age < 3600) {
		return false
	}
	f, err := os.Open(marker)
	if err != nil {
		return false
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || !st.Mode().IsRegular() {
		return false
	}
	buf := make([]byte, 64)
	n, _ := f.Read(buf)
	kept := make([]byte, 0, n)
	for _, b := range buf[:n] { // .decode("ascii", errors="ignore")
		if b < 0x80 {
			kept = append(kept, b)
		}
	}
	return string(kept) == version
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
		cacheOf := func(file string) pyObj {
			if ptQExists(file) {
				return ptQReadQualityCache(e.cachePathFor(file))
			}
			return nil
		}
		var args ptQCaptureArgs
		if transcript != "" {
			file, inside := e.confineTranscriptPathOpt(transcript, true)
			if !inside {
				capture = func() string { return "" } // compact_capture returns None
				return
			}
			args = ptQCaptureArgs{transcript: transcript, sessionID: sid, trigger: trigger, cache: cacheOf(file),
				parseCold: true, resolveMissing: true}
		} else {
			args = e.inferredCaptureArgs(sid, trigger)
		}
		e.compactCapture(args, true)
		var once sync.Once
		e.redactStatus = func() { once.Do(func() { writeRedactStatus(time.Now()) }) }
		capture = func() string { return e.compactCapture(args, false) }
	}) {
		return
	}
	rdCustomReset()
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
	if flSure("quality-cache", func() { flEnv().cleanupQualityCache(true) }) {
		flSwallow(func() { flEnv().cleanupQualityCache(false) })
	}
}

// events is _rotate_checkpoint_events() (pt_quality_ckretention.go).
func (c *flCtx) events() {
	if flSure("events", func() { flEnv().rotateCheckpointEvents(true) }) {
		flSwallow(func() { flEnv().rotateCheckpointEvents(false) })
	}
}

// archives is archive_result.cleanup_old_archives() (pt_cleanup.go), after a
// read-only check that the port deletes exactly what Python would.
func (c *flCtx) archives() {
	var roots []string
	if !flSure("archives", func() {
		var ok bool
		if roots, ok = ptArchiveRoots(); !ok {
			ptQFail("archive roots")
		}
		flArchivesSure(roots)
	}) {
		return
	}
	flSwallow(func() { ptCleanupOldArchives(roots, "") })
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
		if n := ptCleanupOldStores(c.snap, "", stop); n > 0 {
			flLog("stores: pruned " + strconv.Itoa(n) + " session stores")
		}
	})
}

// flArchivesSure fails (ptQFail) where ptCleanupOldArchives could delete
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
		if v, ok := os.LookupEnv(k); ok && (!ptQASCII(v) || strings.ContainsRune(v, utf8.RuneError)) {
			ptQFail("non-ASCII " + k)
		}
	}
	now := ptNow()
	for _, root := range roots {
		st, err := os.Lstat(root)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if st.Mode()&os.ModeIrregular != 0 {
			ptQFail("archive root that is a reparse point")
		}
		entries, err := ptReadDirUnsorted(root)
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
				ptQFail("archive session directory that is a reparse point")
			}
			if dst.Mode()&os.ModeSymlink != 0 || !dst.IsDir() {
				continue
			}
			if ptSanitizeSessionID(name) != name {
				ptQFail("archive session directory whose lease name Python sanitizes")
			}
			if _, err := os.Lstat(filepath.Join(dir, ".active")); err != nil && !os.IsNotExist(err) {
				ptQFail("archive .active marker that cannot be stat'ed")
			}
			if ptSessionActive(dir, now) {
				flArchiveDirSure(dir)
			}
		}
	}
}

// flArchiveDirSure checks what _prune_session_entries reads in a protected
// session: the *.json glob (case-insensitive on Windows) and the manifest.
func flArchiveDirSure(dir string) {
	entries, err := ptReadDirUnsorted(dir)
	if err != nil {
		return
	}
	for _, en := range entries {
		n := en.Name()
		if strings.HasSuffix(strings.ToLower(n), ".json") && !strings.HasSuffix(n, ".json") {
			ptQFail("archive entry whose .json suffix differs in case")
		}
	}
	manifest := filepath.Join(dir, "manifest.jsonl")
	st, err := os.Lstat(manifest)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		ptQFail("archive manifest that cannot be read")
	}
	if !utf8.Valid(raw) {
		ptQFail("archive manifest that is not UTF-8")
	}
	for _, line := range pySplitlines(flUniversalNewlines(string(raw))) {
		pv, perr := pyJSONLoads(line)
		if perr == errPyJSONUnsure {
			ptQFail("archive manifest line this port cannot judge")
		}
		var rec map[string]any // what ptPruneEntries reads
		gerr := json.Unmarshal([]byte(line), &rec)
		if (perr == nil) != (gerr == nil) {
			ptQFail("archive manifest line read differently")
		}
		if perr != nil {
			continue
		}
		obj, isObj := pv.(pyObj)
		if !isObj || rec == nil {
			ptQFail("archive manifest line that is not an object") // record.get raises AttributeError
		}
		pyID, pyIsStr := "", false
		for _, kv := range obj { // a repeated key: the last one wins in json.loads
			if kv.k == "tool_use_id" {
				pyID, pyIsStr = kv.v.(string)
			}
		}
		goID, goIsStr := rec["tool_use_id"].(string)
		if pyIsStr != goIsStr || pyID != goID {
			ptQFail("archive manifest tool_use_id read differently")
		}
	}
}
