package quality

// pt_quality_ckretention.go: what compact_capture does around its files:
// _write_checkpoint_atomic, list_checkpoints / _safe_checkpoint_file,
// _checkpoints_to_prune + checkpoint_retention.exclude_latest,
// _cleanup_checkpoints, _cleanup_quality_cache, _rotate_checkpoint_events and
// _append_checkpoint_event.
//
// Python writes these files in text mode, which on Windows turns every "\n"
// into "\r\n": PtQCRLF does the same.

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var (
	ptQCheckpointNameRe = pyx.LazyPy(`^(?P<sid>.+)-\d{8}-\d{6}(?:-(?P<trigger>[^.]+))?\.md$`, 0)
	ptQCheckpointTrigRe = pyx.LazyPy(`-\d{8}-\d{6}-(?:u[0-9a-f]{16}(?:-(.+))?|(.+))\.md$`, 0)
)

// PtQCRLF is the text-mode newline translation of a Windows write.
func PtQCRLF(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

func CheckpointDir(e *platform.Env) string { return filepath.Join(e.CacheDir, "checkpoints") }
func CheckpointEventLog(e *platform.Env) string {
	return filepath.Join(e.CacheDir, "checkpoint-events.jsonl")
}

// PtQRandHex is os.urandom(n).hex().
func PtQRandHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// ptQWriteCheckpointAtomic is _write_checkpoint_atomic(path, content).
func writeCheckpointAtomic(e *platform.Env, path, content string) bool {
	dir := CheckpointDir(e)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false
	}
	// The temp keeps the .checkpoint-*.md name the hourly tmp_cleanup knows.
	return platform.WriteFileAtomicVia(path, platform.TempNameLike(dir, ".checkpoint-*.md"), []byte(PtQCRLF(content)), 0o600, platform.SyncNone) == nil
}

// ---- listing and retention ---------------------------------------------------------------

type PtQCheckpoint struct {
	Path     string
	Filename string
	Created  time.Time // naive local wall time, as a UTC-zoned value
	Trigger  string
	Mtime    time.Time // the file's modification time (created.timestamp() is its epoch)
	size     int64     // bytes of the .md and its .json sidecar, from the directory listing
}

// LocalNaive is datetime.fromtimestamp(t) (naive local time) as a UTC value
// that compares like the naive datetime, with the C runtime's reading of TZ.
func LocalNaive(e *platform.Env, t time.Time) time.Time {
	return platform.MtEnvLocalNaive(e, t)
}

// SafeCheckpointFile is _safe_checkpoint_file: the file's path, or "" for
// None (a symlink, not a file).
func SafeCheckpointFile(e *platform.Env, path string) string {
	li, err := os.Lstat(path)
	if err != nil || li.Mode()&os.ModeSymlink != 0 {
		return ""
	}
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	return path
}

// ListCheckpoints is list_checkpoints() (no age limit), newest first.
func ListCheckpoints(e *platform.Env) []PtQCheckpoint {
	dir := CheckpointDir(e)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(entries))
	plain := make(map[string]bool, len(entries))
	infos := make(map[string]os.FileInfo, len(entries))
	for _, en := range entries {
		names = append(names, en.Name())
		plain[en.Name()] = en.Type().IsRegular()
		if en.Type().IsRegular() {
			if info, err := en.Info(); err == nil { // the listing's own data on Windows: no syscall
				infos[en.Name()] = info
			}
		}
	}
	size := func(name string) int64 {
		if info := infos[name]; info != nil {
			return info.Size()
		}
		return 0
	}
	sort.Slice(names, func(i, j int) bool { return strings.ToLower(names[i]) < strings.ToLower(names[j]) })
	var out []PtQCheckpoint
	for _, name := range names {
		if !strings.HasSuffix(strings.ToLower(name), ".md") || len(name) < 3 || strings.HasPrefix(name, ".checkpoint-") {
			continue
		}
		path := filepath.Join(dir, name)
		var st os.FileInfo
		if plain[name] {
			// The listing already says it is a plain file, not a link: its own
			// size and mtime, instead of SafeCheckpointFile's lstat + stat and
			// a third stat (one stat if the listing's info is missing).
			s := infos[name]
			if s == nil {
				var err error
				if s, err = os.Stat(path); err != nil {
					continue
				}
			}
			if !s.Mode().IsRegular() {
				continue
			}
			st = s
		} else {
			if path = SafeCheckpointFile(e, path); path == "" {
				continue
			}
			s, err := os.Stat(path)
			if err != nil {
				continue
			}
			st = s
		}
		trigger := "auto"
		if m := pyx.ReSearch(ptQCheckpointTrigRe(), name); m != nil {
			if g, ok := pyx.ModelGroup(m, 1); ok && g != "" {
				trigger = g
			} else if g, ok := pyx.ModelGroup(m, 2); ok && g != "" {
				trigger = g
			}
		}
		out = append(out, PtQCheckpoint{path, name, LocalNaive(e, st.ModTime()), trigger, st.ModTime(), st.Size() + size(name[:len(name)-3]+".json")})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Created.After(out[j].Created) })
	return out
}

// checkpointSession is _checkpoint_session(filename).
func PtQCheckpointSession(filename string) string {
	if m := pyx.ReMatch(ptQCheckpointNameRe(), filename); m != nil {
		if g, ok := pyx.ModelGroup(m, 1); ok {
			return g
		}
	}
	return filename
}

// checkpointsToPrune is _checkpoints_to_prune(checkpoints) with the defaults.
func checkpointsToPrune(e *platform.Env, cps []PtQCheckpoint) []PtQCheckpoint {
	now := LocalNaive(e, e.Now)
	days := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS", 7)
	totalMax := max(1, IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_MAX", 400))
	perSession := max(1, IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_PER_SESSION", 5))
	// clamped to what a date can hold; AddDate, as a Duration stops near 292 years
	cutoff := now.AddDate(0, 0, -int(max(-700000, min(700000, days))))

	var prune, newest, extra []PtQCheckpoint
	for _, cp := range cps {
		if cp.Created.Before(cutoff) {
			prune = append(prune, cp)
		}
	}
	type kept struct {
		count    int64
		triggers map[string]bool
	}
	seen := map[string]*kept{}
	for _, cp := range cps {
		if cp.Created.Before(cutoff) {
			continue
		}
		sid := PtQCheckpointSession(cp.Filename)
		k := seen[sid]
		if k == nil {
			k = &kept{triggers: map[string]bool{}}
			seen[sid] = k
		}
		trigger := cp.Trigger
		if trigger == "" {
			trigger = "auto"
		}
		switch {
		case k.count == 0:
			newest = append(newest, cp)
		case k.count < perSession || !k.triggers[trigger]:
			extra = append(extra, cp)
		default:
			prune = append(prune, cp)
			continue
		}
		k.count++
		k.triggers[trigger] = true
	}
	over := int64(len(newest)+len(extra)) - totalMax
	if over > 0 {
		var dropExtra []PtQCheckpoint
		for i := len(extra) - 1; i >= 0 && int64(len(dropExtra)) < over; i-- {
			dropExtra = append(dropExtra, extra[i])
		}
		prune = append(prune, dropExtra...)
	}
	return prune
}

// CheckpointRestorable is _checkpoint_has_restorable_body(path).
func CheckpointRestorable(e *platform.Env, path string) bool {
	if path == "" {
		return false
	}
	cp := SafeCheckpointFile(e, path)
	if cp == "" {
		return false
	}
	content := ""
	if data, err := os.ReadFile(cp); err == nil {
		content = strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(data), "\r\n", "\n"), "\r", "\n") // errors="replace"
	}
	lines := strings.Split(content, "\n")
	var kept []string
	if len(lines) > 2 {
		for _, ln := range lines[2:] {
			if pyx.StripSpace(ln) != "" {
				kept = append(kept, ln)
			}
		}
	}
	body := strings.Join(kept, "\n")
	if strings.Contains(body, "## ") && pyx.RuneLen(pyx.StripSpace(body)) > 20 {
		return true
	}
	return len(ReadCheckpointSidecar(e, cp)) > 0
}

// ReadCheckpointSidecar is _read_checkpoint_sidecar(path).
func ReadCheckpointSidecar(e *platform.Env, path string) pyx.Dict {
	side := strings.TrimSuffix(path, filepath.Ext(path)) + ".json"
	f := platform.ReadJSONOrSkip(side, false)
	if f.State == platform.JsonFileOK {
		if o, ok := f.V.(pyx.Dict); ok {
			return o
		}
	}
	return nil
}

func Utf8Valid(b []byte) bool { return utf8.Valid(b) }

// Checkpoint limits past _cleanup_checkpoints' (audit D7): the newest
// checkpoint of a session is kept past the retention window only so long, and
// the folder has a size cap.
const (
	ptQCheckpointLatestDays = 30  // TOKEN_OPTIMIZER_CHECKPOINT_LATEST_DAYS (0 or less: forever)
	ptQCheckpointMaxMB      = 256 // TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB (0 or less: no cap)
	ptQCheckpointFresh      = 24 * time.Hour
)

// cleanupCheckpoints is _cleanup_checkpoints() (dry: decide only), with two
// limits of its own:
//   - a session's newest (restorable) checkpoint outlives the retention window
//     for TOKEN_OPTIMIZER_CHECKPOINT_LATEST_DAYS (30) days, not forever: it is
//     what resuming that session restores, and resuming after a month is rare;
//   - past TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB (256) of .md + .json, the oldest
//     checkpoints go first, those a session has newer copies of before any
//     session's latest, never one written in the last 24 h (the new-session
//     pointer and compact restore read those).
func cleanupCheckpoints(e *platform.Env, dry bool) {
	if !PtQExists(CheckpointDir(e)) {
		return
	}
	cps := ListCheckpoints(e)
	if len(cps) == 0 {
		return
	}
	gone := checkpointsToRemove(e, cps)
	if dry || len(gone) == 0 {
		return
	}
	for _, cp := range cps {
		if !gone[cp.Filename] {
			continue
		}
		if err := os.Remove(cp.Path); err != nil {
			continue
		}
		_ = os.Remove(strings.TrimSuffix(cp.Path, filepath.Ext(cp.Path)) + ".json")
	}
}

// checkpointsToRemove is the set (by filename) cleanupCheckpoints deletes.
func checkpointsToRemove(e *platform.Env, cps []PtQCheckpoint) map[string]bool {
	gone := map[string]bool{}
	if prune := checkpointsToPrune(e, cps); len(prune) > 0 {
		keep := checkpointsLatestKept(e, cps, prune)
		for _, cp := range prune {
			if !keep[cp.Filename] {
				gone[cp.Filename] = true
			}
		}
	}
	maxMB := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB", ptQCheckpointMaxMB)
	if maxMB <= 0 {
		return gone
	}
	limit := min(maxMB, 1<<30) << 20
	var total int64
	for _, cp := range cps {
		if !gone[cp.Filename] {
			total += cp.size
		}
	}
	if total <= limit {
		return gone
	}
	// Two passes, oldest first in each: the copies a session has newer ones of,
	// and only then each session's latest (what resuming it restores), so one
	// session's only checkpoint never goes while another's spare copies stay.
	fresh := LocalNaive(e, e.Now).Add(-ptQCheckpointFresh)
	latest := checkpointsSessionLatest(e, cps, gone)
	for pass := range 2 {
		for i := len(cps) - 1; i >= 0 && total > limit; i-- {
			cp := cps[i]
			if gone[cp.Filename] || !cp.Created.Before(fresh) || latest[cp.Filename] != (pass == 1) {
				continue
			}
			gone[cp.Filename] = true
			total -= cp.size
		}
	}
	return gone
}

// checkpointsSessionLatest is the set (by filename) of each session's newest
// checkpoint among those not gone, and its newest restorable one when the
// newest is not restorable.
func checkpointsSessionLatest(e *platform.Env, cps []PtQCheckpoint, gone map[string]bool) map[string]bool {
	const (
		seenNewest = 1 // the newest is kept, a restorable one is still wanted
		done       = 2
	)
	latest := map[string]bool{}
	state := map[string]int{}
	for _, cp := range cps { // newest first
		if gone[cp.Filename] {
			continue
		}
		sid := PtQCheckpointSession(cp.Filename)
		switch state[sid] {
		case 0:
			latest[cp.Filename] = true
			state[sid] = seenNewest
			if CheckpointRestorable(e, cp.Path) {
				state[sid] = done
			}
		case seenNewest:
			if CheckpointRestorable(e, cp.Path) {
				latest[cp.Filename] = true
				state[sid] = done
			}
		}
	}
	return latest
}

// checkpointsLatestKept is checkpoint_retention.exclude_latest: of the pruned
// sessions, the newest checkpoint (or the newest restorable one when it is
// not) is kept, while it is younger than TOKEN_OPTIMIZER_CHECKPOINT_LATEST_DAYS.
func checkpointsLatestKept(e *platform.Env, cps, prune []PtQCheckpoint) map[string]bool {
	expired := func(PtQCheckpoint) bool { return false }
	if days := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_LATEST_DAYS", ptQCheckpointLatestDays); days > 0 {
		cutoff := LocalNaive(e, e.Now).AddDate(0, 0, -int(min(days, 700000)))
		expired = func(cp PtQCheckpoint) bool { return cp.Created.Before(cutoff) }
	}
	candidates := map[string]bool{}
	for _, cp := range prune {
		candidates[PtQCheckpointSession(cp.Filename)] = true
	}
	newest := map[string]PtQCheckpoint{}
	var newestOrder []string
	for _, cp := range cps {
		sid := PtQCheckpointSession(cp.Filename)
		if candidates[sid] {
			if _, has := newest[sid]; !has {
				newest[sid] = cp
				newestOrder = append(newestOrder, sid)
			}
		}
	}
	keep := map[string]bool{}
	missing := map[string]bool{}
	for _, sid := range newestOrder {
		cp := newest[sid]
		if expired(cp) {
			continue // every older one is too
		}
		keep[cp.Filename] = true
		if !CheckpointRestorable(e, cp.Path) {
			missing[sid] = true
		}
	}
	for _, cp := range cps {
		sid := PtQCheckpointSession(cp.Filename)
		if missing[sid] && !expired(cp) && CheckpointRestorable(e, cp.Path) {
			keep[cp.Filename] = true
			delete(missing, sid)
		}
	}
	return keep
}

// CleanupQualityCache is _cleanup_quality_cache(). A dry run only reads the
// setting (where an unreadable value hands off or warns): the rest removes
// files or nothing.
func CleanupQualityCache(e *platform.Env, dry bool) {
	days := IntEnv(e, "TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS", 7)
	if days <= 0 || dry {
		return
	}
	entries, err := os.ReadDir(e.CacheDir)
	if err != nil {
		return
	}
	cutoff := float64(e.Now.UnixNano())/1e9 - float64(days)*86400 // float first: the product can pass int64
	for _, en := range entries {
		low := strings.ToLower(en.Name())
		if !strings.HasSuffix(low, ".json") {
			continue
		}
		match := false
		for _, pre := range []string{"quality-cache-", "once-", "resumable-"} {
			if strings.HasPrefix(low, pre) && len(low) >= len(pre)+len(".json") {
				match = true
			}
		}
		if !match || en.IsDir() {
			continue
		}
		path := filepath.Join(e.CacheDir, en.Name())
		st, err := ptQEntryStat(en, path)
		if err != nil {
			continue
		}
		if float64(st.ModTime().UnixNano())/1e9 < cutoff {
			_ = os.Remove(path)
		}
	}
}

// ptQEntryStat is os.Stat(path) for a directory entry: a plain file's info
// comes from the listing (no syscall on Windows); a link or other reparse
// point is followed by os.Stat, as before.
func ptQEntryStat(en os.DirEntry, path string) (os.FileInfo, error) {
	if en.Type().IsRegular() {
		if info, err := en.Info(); err == nil {
			return info, nil
		}
	}
	return os.Stat(path)
}

// RotateCheckpointEvents is _rotate_checkpoint_events(). A dry run only reads
// the setting (see CleanupQualityCache): rotating writes or does nothing.
func RotateCheckpointEvents(e *platform.Env, dry bool) {
	limit := IntEnv(e, "TOKEN_OPTIMIZER_CHECKPOINT_EVENT_MAX", 1000)
	if limit <= 0 || dry {
		return // limit <= 0 is no limit: Python's lines[-0:] keeps every line
	}
	file := CheckpointEventLog(e)
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	data, err := os.ReadFile(file)
	if err != nil || !Utf8Valid(data) {
		return // OSError / UnicodeDecodeError: swallowed
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	lines := pyx.SplitLines(text)
	if int64(len(lines)) <= limit {
		return
	}
	keep := lines[int64(len(lines))-limit:]
	_ = platform.WriteStringAtomic(file, PtQCRLF(strings.Join(keep, "\n")+"\n"), 0o600)
}

// appendCheckpointEvent is _append_checkpoint_event(...) (a no-op unless
// TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY is on).
func appendCheckpointEvent(e *platform.Env, dry bool, sessionID, trigger, checkpointPath string, fillPct, qualityScore any,
	placeholder, qualityUnmeasured bool) {
	raw, _ := e.Getenv("TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY")
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
	default:
		return
	}
	ts := e.Now
	if !dry {
		ts = time.Now()
	}
	event := pyx.Dict{
		{K: "timestamp", V: PtQUTCISO(ts)},
		{K: "platform", V: "claude-code"},
		{K: "session_id", V: pyx.SanitizeSessionID(sessionID)},
		{K: "trigger", V: trigger},
		{K: "checkpoint_path", V: checkpointPath},
	}
	if fillPct != nil {
		event = append(event, pyx.DictItem{K: "fill_pct", V: pyx.RoundN(pyx.MustNum(fillPct), 1).Value()})
	}
	if qualityScore != nil {
		event = append(event, pyx.DictItem{K: "quality_score", V: pyx.RoundN(pyx.MustNum(qualityScore), 1).Value()})
	}
	if placeholder {
		event = append(event, pyx.DictItem{K: "placeholder", V: true})
	}
	if qualityUnmeasured {
		event = append(event, pyx.DictItem{K: "quality_unmeasured", V: true})
	}
	if dry {
		return
	}
	if err := os.MkdirAll(filepath.Dir(CheckpointEventLog(e)), 0o777); err != nil {
		return
	}
	f, err := os.OpenFile(CheckpointEventLog(e), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(PtQCRLF(pyx.Dumps(event, true, false) + "\n"))
	_ = f.Close()
}
