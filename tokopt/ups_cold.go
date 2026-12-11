package main

// ups_cold.go: the cold-session guard of the UserPromptSubmit runner
// (_measure/cold_guard.py evaluate, Windows branch: no setitimer, so the last
// assistant usage comes from _bounded_last_usage, the final 1 MiB of the
// transcript).
//
// Native: "pass" (no side effect) and "warn" (an idle gap of an hour or more
// on a context of 300K or more that was not told yet: the systemMessage, the
// marker publish under its lease and the compression event, ups_cold_warn.go).
// The "ask" mode holds a prompt only for a terminal owner that
// keepwarm_safety finds with ps (POSIX): on Windows it warns, and a marker's
// earlier holds are carried into the new one (_publish's history).

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	upsColdMinContext = 300_000
	upsColdHour       = 3600
	upsColdRetention  = 14 * 86400
	upsColdTailBytes  = 1024 * 1024
)

var (
	upsSessionIDRe  = pyx.LazyRe(`^[A-Za-z0-9_-]+$`)
	upsColdMarkerRe = pyx.LazyRe(`^[0-9a-f]{64}\.json$`)
)

// upsPyOr is `a or b or c`: the first truthy value, else the last.
func upsPyOr(vals ...any) any {
	var last any
	for _, v := range vals {
		last = v
		if pyx.PyTruthy(v) {
			return v
		}
	}
	return last
}

// ptColdMarkersLease is cold_guard._marker_lock(directory): the lock around
// the cold-guard markers' prune, publish and resolve. Every user takes over a
// released lease (reclaim_released), so its reuse window never holds anyone
// back: a critical section only. The OS lock .markers.lease.lock comes first,
// the lease file stays for 6.0.x binaries (legacy lease: drop after 6.1).
func ptColdMarkersLease(dir string) *platform.PtLease {
	lease := platform.NewPtLeaseOS(filepath.Join(dir, ".markers.lease"), 0.025, true)
	lease.ReclaimReleased = true
	return lease
}

// upsColdPrune is cold_guard._prune: up to 50 markers older than the
// retention window are removed under the markers lease (a busy lease removes
// none), each one only if it is still that old.
//
// This is the one write of the plan phase, on purpose: evaluate() prunes
// before it reads the session's own marker, so the plan must see the
// directory after the prune. It is safe before a hand-off: Python's own
// prune then finds nothing older than the window and ends where this one did.
func upsColdPrune(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	cutoff := float64(now.UnixNano())/1e9 - upsColdRetention
	var stale []string
	for _, en := range entries {
		if !upsColdMarkerRe().MatchString(en.Name()) {
			continue
		}
		path := filepath.Join(dir, en.Name())
		li, err := os.Lstat(path) // entry.is_file(follow_symlinks=False)
		if err != nil || !li.Mode().IsRegular() {
			continue
		}
		if float64(li.ModTime().UnixNano())/1e9 < cutoff {
			stale = append(stale, path)
			if len(stale) == 50 {
				break
			}
		}
	}
	if len(stale) == 0 {
		return
	}
	lease := ptColdMarkersLease(dir)
	if !lease.Acquire() {
		return
	}
	defer lease.Release()
	for _, path := range stale {
		if st, err := os.Stat(path); err == nil && float64(st.ModTime().UnixNano())/1e9 < cutoff {
			_ = os.Remove(path)
		}
	}
}

// upsColdLastUsage is _bounded_last_usage(path): the last main-session
// assistant row of the final 1 MiB with a non-empty usage, with its model
// (message.model or row.model) and timestamp.
func upsColdLastUsage(path string) (usage pyx.JsonObj, model any, ts any, found bool) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, nil, false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return nil, nil, nil, false
	}
	start := max(0, size-upsColdTailBytes)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, nil, nil, false
	}
	buf := make([]byte, upsColdTailBytes)
	n, err := io.ReadFull(f, buf)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return nil, nil, nil, false
	}
	lines := strings.Split(string(buf[:n]), "\n")
	if start > 0 {
		lines = lines[1:]
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if !utf8.ValidString(line) || strings.HasPrefix(line, "\xef\xbb\xbf") || strings.ContainsRune(line, 0) {
			pyx.PtQFail("transcript line json.loads(bytes) may decode differently")
		}
		v, err := pyx.JsonLoads(line)
		if err != nil {
			if err == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("transcript JSON this port cannot judge")
			}
			continue
		}
		row, isDict := v.(pyx.JsonObj)
		if !isDict {
			continue
		}
		if pyx.PtQTruthy(pyx.PtQGet(row, "isSidechain", nil)) || pyx.PtQTruthy(pyx.PtQGet(row, "agentId", nil)) || pyx.PtQTruthy(pyx.PtQGet(row, "teamName", nil)) {
			continue
		}
		msg, isMsg := pyx.PtQGet(row, "message", nil).(pyx.JsonObj)
		if pyx.PtQGet(row, "type", nil) != "assistant" || !isMsg {
			continue
		}
		u, isU := pyx.PtQGet(msg, "usage", nil).(pyx.JsonObj)
		m := upsPyOr(pyx.PtQGet(msg, "model", nil), pyx.PtQGet(row, "model", nil))
		if !isU || len(u) == 0 || m == "<synthetic>" {
			continue
		}
		return u, m, upsPyOr(pyx.PtQGet(row, "timestamp", nil), pyx.PtQGet(row, "ts", nil)), true
	}
	return nil, nil, nil, false
}

// upsColdGuard is cold_guard.evaluate on this port: nil is {"kind": "pass"}
// without touching anything, a *upsColdWarn the "warn" decision; it hands off
// (pyx.PtQFail) when Python might do something else (the "ask" mode, ask-mode
// marker history, state it cannot read).
func upsColdGuard(e *platform.Env, in map[string]any, now time.Time) *upsColdWarn {
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		pyx.PtQFail("snapshot dir this port cannot resolve")
	}
	dir := filepath.Join(snap, "cold-guard")
	upsColdPrune(dir, now)

	prompt := upsPyOr(in["prompt"], in["current_prompt"], in["user_prompt"])
	sid, sidIsStr := in["session_id"].(string)
	text, isStr := prompt.(string)
	if !isStr || pyx.StripSpace(text) == "" || strings.HasPrefix(pyx.StripSpaceLeft(text), "/") {
		return nil
	}
	if _, has := in["agent_id"]; has {
		return nil
	}
	if _, has := os.LookupEnv("TOKEN_OPTIMIZER_KEEPWARM_PING"); has {
		return nil
	}
	if !sidIsStr || !upsSessionIDRe().MatchString(sid) {
		return nil
	}
	mode := "warn"
	if v, set := os.LookupEnv("TOKEN_OPTIMIZER_COLD_GUARD"); set && (v == "off" || v == "warn" || v == "ask") {
		mode = v
	} else if s, isS := quality.ReadConfigFlag(e, "cold_guard_mode", "warn").(string); isS && (s == "off" || s == "warn" || s == "ask") {
		mode = s
	}
	if mode == "off" {
		return nil
	}

	// _transcript: the confined path must be projects/<project>/<session>.jsonl.
	tp, isTP := in["transcript_path"].(string)
	if !isTP {
		if in["transcript_path"] == nil || !pyx.PyTruthy(in["transcript_path"]) {
			return nil // Path(None) raises TypeError: no transcript
		}
		pyx.PtQFail("transcript_path of an unusual type")
	}
	if tp == "" {
		return nil
	}
	path, ok := upsConfineTranscript(e, tp)
	if !ok {
		return nil
	}
	projects, ok := upsResolveNonStrict(filepath.Join(e.ClaudeDir, "projects"))
	if !ok {
		pyx.PtQFail("projects directory that does not resolve")
	}
	if !platform.SamePath(filepath.Dir(filepath.Dir(path)), projects) || filepath.Base(path) != sid+".jsonl" {
		return nil
	}

	usage, model, ts, found := upsColdLastUsage(path)
	if !found {
		return nil // context 0 < 300K
	}
	context := quality.PtQContextTokenCount(usage)
	var last float64
	haveLast := false
	if ts != nil {
		s, isS := ts.(string)
		if !isS {
			pyx.PtQFail("timestamp of an unusual type")
		}
		ep, st := quality.IsoEpoch(e, strings.ReplaceAll(s, "Z", "+00:00"), false)
		switch st {
		case quality.PtQISOOK:
			last, haveLast = ep, true
		case quality.PtQISOUnsure:
			pyx.PtQFail("timestamp this port cannot parse")
		}
	}
	if context < upsColdMinContext || !haveLast {
		return nil
	}
	idle := float64(now.UnixNano())/1e9 - last
	if idle < upsColdHour {
		return nil
	}
	// Idle for an hour on a big context: told already for this gap?
	marker := upsColdMarkerPath(dir, sid)
	cur := platform.PtQReadJSON(marker, false)
	switch cur.State {
	case platform.JsonFileMissing:
	case platform.JsonFileOK:
		o, isO := cur.V.(pyx.JsonObj)
		if !isO {
			pyx.PtQFail("cold-guard marker that is not a dict")
		}
		if gk, isS := pyx.PtQGet(o, "gap_key", nil).(string); isS && gk == ts.(string) {
			return nil
		}
	default:
		pyx.PtQFail("cold-guard marker this port cannot read")
	}
	// mode "ask": the hold needs keepwarm_safety.session_owner, whose
	// process_info answers None off POSIX, so on Windows no checkpoint is
	// captured and the decision stays "warn" (the same text, marker and event).
	return upsPlanColdWarn(e, dir, marker, sid, filepath.Base(filepath.Dir(path)), ts.(string), model, usage, context, idle, now)
}
