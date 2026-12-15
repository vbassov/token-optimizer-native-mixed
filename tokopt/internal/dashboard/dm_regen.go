package dashboard

// dm_regen.go: the regeneration plumbing of the generated dashboard-server.py:
// daemon-regen.log, the per-path reject trace, the throttled background
// refresh (_maybe_refresh_dashboard + _reap_bg_regen) and the log cap.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	dmLogCapBytes       = 1048576
	dmRejectLogMinGap   = 30.0
	dmRejectLogMaxKeys  = 512
	dmLogTimeFormat     = "2006-01-02T15:04:05"
	dmWindowsLineEnding = "\r\n" // text-mode appends on Windows
)

func dmJoin(parts ...string) string { return filepath.Join(parts...) }
func dmDir(p string) string         { return filepath.Dir(p) }
func dmBase(p string) string        { return filepath.Base(p) }
func dmExt(p string) string         { return filepath.Ext(p) }
func dmUTF8Valid(b []byte) bool     { return utf8.Valid(b) }

// capLog is _cap_log: a log past max bytes is rotated to .1 (pt_logrotate.go)
// instead of having its older half cut in place. Never fails.
func dmCapLog(path string, max int64) {
	platform.RotateLog(path, max+1)
}

// logRegen is _log_regen(msg). Never raises.
func (s *dmServer) logRegen(msg string) {
	dmCapLog(s.regenLog, dmLogCapBytes)
	s.appendLog(time.Now().Format(dmLogTimeFormat) + " " + msg)
}

func (s *dmServer) appendLog(line string) {
	f, err := os.OpenFile(s.regenLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line + dmWindowsLineEnding)
	_ = f.Close()
}

// dmSanitizeLogPath keeps only printable ASCII (no CR/LF/ESC injection).
func dmSanitizeLogPath(p string) string {
	out := make([]byte, 0, len(p))
	for _, r := range p {
		if r >= 32 && r < 127 {
			out = append(out, byte(r))
		}
	}
	return string(out)
}

// logRejectRegen is _log_reject_regen(path): one line per path per 30 s.
func (s *dmServer) logRejectRegen(path string) {
	now := s.clock()
	clean := dmSanitizeLogPath(path)
	s.mu.Lock()
	if last := s.rejectLast[clean]; now-last < dmRejectLogMinGap {
		s.mu.Unlock()
		return
	}
	s.rejectLast[clean] = now
	if len(s.rejectLast) > dmRejectLogMaxKeys {
		keys := make([]string, 0, len(s.rejectLast))
		for k := range s.rejectLast {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return s.rejectLast[keys[i]] < s.rejectLast[keys[j]] })
		for _, k := range keys[:len(keys)/2] {
			delete(s.rejectLast, k)
		}
	}
	s.mu.Unlock()
	dmCapLog(s.regenLog, dmLogCapBytes)
	s.appendLog(time.Now().Format(dmLogTimeFormat) + " REJECT api/* POST token-mismatch path=" + clean)
}

// maybeRefreshDashboard is _maybe_refresh_dashboard: stale-while-revalidate.
// The current page is served regardless; a stale one starts ONE throttled
// background `dashboard --quiet`, whose in-flight flag is shared with the manual
// regeneration and cleared by the reaper (bounded, so it can never stick).
func (s *dmServer) maybeRefreshDashboard() {
	st, err := os.Stat(s.cfg.Dashboard)
	if err != nil {
		return
	}
	mtime := float64(st.ModTime().UnixNano()) / 1e9
	now := s.clock()
	s.mu.Lock()
	if s.regenInflight {
		s.mu.Unlock()
		return
	}
	if now-mtime <= dmFreshSeconds || now-s.lastRegen <= dmFreshSeconds {
		s.mu.Unlock()
		return
	}
	s.lastRegen = now
	s.regenInflight = true
	s.regenWhat, s.regenSince = "background refresh of an old page (dashboard --quiet)", now
	s.mu.Unlock()

	spawned := false
	var errf *os.File
	defer func() {
		if errf != nil {
			_ = errf.Close()
		}
		if !spawned {
			s.mu.Lock()
			s.regenInflight, s.regenWhat = false, ""
			s.mu.Unlock()
		}
	}()
	dmCapLog(s.regenLog, dmLogCapBytes)
	errf, err = os.OpenFile(s.regenLog, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		s.logRegen("regen launch failed: " + err.Error())
		return
	}
	wait, err := s.exec.Start(dmChildArgv("dashboard", "--quiet"), dmInteractiveEnv(), errf)
	if err != nil {
		s.logRegen("regen launch failed: " + (dmExecResult{StartErr: err}).errText())
		return
	}
	spawned = true
	go s.reapBGRegen(wait)
}

// reapBGRegen is _reap_bg_regen: clear the guard when the child exits, or after
// the timeout when it hangs (the child is left running).
func (s *dmServer) reapBGRegen(wait func(time.Duration) bool) {
	if !wait(dmRegenBGTimeout) {
		s.logRegen("background regen reaper: child did not exit within 300s; clearing guard")
	}
	s.mu.Lock()
	s.regenInflight, s.regenWhat = false, ""
	s.mu.Unlock()
}

// dmBusyLogMinGap: the page retries a refused regeneration every few seconds;
// one log line per this many seconds is enough to see it happened.
const dmBusyLogMinGap = 30.0

// logRegenBusy records that a regeneration request got 409 and what holds the
// guard (the page then waits and asks again, so the line is throttled).
func (s *dmServer) logRegenBusy(what string, since float64) {
	now := s.clock()
	s.mu.Lock()
	if now-s.busyLogLast < dmBusyLogMinGap {
		s.mu.Unlock()
		return
	}
	s.busyLogLast = now
	s.mu.Unlock()
	if what == "" {
		what = "unknown job"
	}
	s.logRegen(fmt.Sprintf("regen request refused (409, busy): %s, running for %ds", what, int(now-since)))
}
