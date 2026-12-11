package platform

// pt_handoff.go: why a PostToolUse call was skipped. The plan notes a
// reason code where it gives up (the most specific one wins: deep checks
// run first, their callers add a coarse code only when none is set), and
// runPostTool appends it to a per-day log next to the native-hook cache:
//
//	~/.cache/token-optimizer/native-hook/posttool-handoffs-YYYY-MM-DD.log
//
// one "HH:MM:SS reason" line per hand-off (append-only, so concurrent hooks
// never lose a count). Count them with e.g.
//
//	rg -o "[a-z_0-9]+$" posttool-handoffs-2026-12-01.log | sort | uniq -c
//
// Recording never blocks and never fails the hook: every error is ignored.
// Day files older than 30 days are removed when a new day's file starts.

import "time"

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
