package platform

// handoff.go: the hand-off logs. A hook or step that cannot judge a case
// leaves it alone and records why (post-tool, pre-read and runner logs under
// HookStateDir), pruned after ptHandOffKeepDays.

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PrrRecordHandOff appends one "HH:MM:SS reason" line to
// ~/.cache/token-optimizer/native-hook/preread-handoffs-YYYY-MM-DD.log.
func PrrRecordHandOff(reason string, now time.Time) {
	RgRecordHandOff("preread", reason, now)
}

const ptHandOffKeepDays = 30

// PtWhy is the reason of the current call's hand-off ("" = none noted).
var PtWhy string

// PtHandOff notes a reason unless a more specific one is already set.
func PtHandOff(reason string) {
	if PtWhy == "" {
		PtWhy = reason
	}
}

// PtHandOffReason is the noted reason, or fallback.
func PtHandOffReason(fallback string) string {
	if PtWhy != "" {
		return PtWhy
	}
	return fallback
}

// PtRecordHandOff appends one line for this hand-off through the one
// hand-off log writer, RgRecordHandOff (rg_handoff.go).
func PtRecordHandOff(reason string, now time.Time) { RgRecordHandOff("posttool", reason, now) }

// RgRecordHandOff appends one "HH:MM:SS reason" line to the day file of kind
// (posttool, preread, prompt, guard, codemap, stop, sessionstart, flush, ...):
// the one hand-off log writer. Best effort, never fails the hook; a day
// file's first line prunes that kind's files older than ptHandOffKeepDays.
func RgRecordHandOff(kind, reason string, now time.Time) {
	dir, ok := HookStateDir()
	if !ok {
		return
	}
	prefix := kind + "-handoffs-"
	path := filepath.Join(dir, prefix+now.Format("2006-01-02")+".log")
	line := now.Format("15:04:05") + " " + strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' {
			return '_'
		}
		return r
	}, reason) + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return
		}
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			rgPruneHandOffLogs(dir, prefix, now)
		} else if f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600); err != nil {
			return
		}
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func rgPruneHandOffLogs(dir, prefix string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
	cutoff := now.AddDate(0, 0, -ptHandOffKeepDays).Format("2006-01-02")
	for _, m := range matches {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(m), prefix), ".log")
		if len(day) == len("2006-01-02") && day < cutoff {
			_ = os.Remove(m)
		}
	}
}
