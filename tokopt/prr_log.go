package main

// prr_log.go: the two telemetry files the Read hook appends to, byte for byte
// as Python writes them:
//
//   - <snap>/read-cache/decisions/<session>.jsonl (read_cache._log_decision):
//     json.dumps(entry, sort_keys=True), one line per decision;
//   - <snap>/diagnostics/structure_funnel.jsonl (_measure/structure_funnel):
//     json.dumps(row, separators=(",", ":")), one line per hook call that has a
//     session and a tool-use id.
//
// Both are opened in text mode "a", so on Windows each "\n" is written as
// "\r\n".

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func prrNewline() string { return "\r\n" }

// prrAppendLine is os.open(O_WRONLY|O_CREAT|O_APPEND, 0o600) + a text-mode
// write of line + "\n". Errors are the caller's to swallow.
func prrAppendLine(path, line string) error { return prrAppendLineCapped(path, line, 0) }

// prrAppendLineCapped is prrAppendLine for a diagnostics log that rotates at
// maxBytes (pt_logrotate.go).
func prrAppendLineCapped(path, line string, maxBytes int64) error {
	return platform.PtAppendLog(path, []byte(line+prrNewline()), 0o600, maxBytes)
}

// prrSafeID is re.sub(r"[^a-zA-Z0-9_-]", "", s) or "unknown".
func prrSafeID(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// prrLogDecision is read_cache._log_decision: extra holds the keyword
// arguments (the line sorts every key); the file is logged as safe_path(file).
func prrLogDecision(snap, decision, filePath, reason, sessionID string, extra pyx.JsonObj) {
	entry := pyx.JsonObj{{K: "ts", V: platform.PtNow()}, {K: "decision", V: decision}, {K: "file", V: redact.RdSafePath(filePath)}, {K: "reason", V: reason}, {K: "session", V: sessionID}}
	for _, kv := range extra {
		entry = quality.JsonObjSet(entry, kv.K, kv.V)
	}
	dir := filepath.Join(snap, "read-cache", "decisions")
	if err := store.MkdirLeafMode(dir, 0o700); err != nil {
		return
	}
	_ = prrAppendLine(filepath.Join(dir, prrSafeID(sessionID)+".jsonl"), pyx.JsonDumps(entry, true, true))
}

// prrFunnel is _measure.structure_funnel.Funnel (hashed ids, tri-state fields).
type prrFunnel struct {
	sessionKey, agentKey, toolKey string
	state                         *bool
	mtime, size, covered          *bool
	structElig                    *bool
	structReason                  *string
	exitReason                    *string
	mode                          string
	outputEmitted, eventWritten   bool
}

func prrFunnelKey(v string) string {
	if v == "" {
		return ""
	}
	h := sha256.Sum256([]byte(v))
	return hex.EncodeToString(h[:])
}

func newPrrFunnel(sessionID, agentID, toolUseID, mode string) *prrFunnel {
	return &prrFunnel{sessionKey: prrFunnelKey(sessionID), agentKey: prrFunnelKey(agentID), toolKey: prrFunnelKey(toolUseID), mode: mode}
}

func prrBoolp(b bool) *bool       { return &b }
func exit(f *prrFunnel, s string) { f.exitReason = &s }

// structure is Funnel.structure(eligible, reason): a reason outside the
// funnel's set is recorded as "other".
func structure(f *prrFunnel, eligible bool, reason string) {
	f.structElig = prrBoolp(eligible)
	switch reason {
	case "ok", "unsupported_language", "partial_range_not_supported", "empty_file", "below_min_tokens", "over_ast_caps",
		"generated_like", "ast_parse_failed", "structure_over_cap", "fallback_digest", "low_signal_structure",
		"too_large_to_parse", "parse_error", "no_keys", "no_headings", "no_structure", "unreadable":
	default:
		reason = "other"
	}
	f.structReason = &reason
}

func line(f *prrFunnel) string {
	b := func(p *bool) string {
		switch {
		case p == nil:
			return "null"
		case *p:
			return "true"
		}
		return "false"
	}
	s := func(p *string) string {
		if p == nil {
			return "null"
		}
		return pyx.JsonDumps(*p, true, false)
	}
	t := func(v bool) string {
		if v {
			return "true"
		}
		return "false"
	}
	var sb strings.Builder
	sb.WriteString(`{"timestamp":` + pyx.Repr(platform.PtNow()))
	sb.WriteString(`,"session_id":` + pyx.JsonDumps(f.sessionKey, true, false))
	sb.WriteString(`,"agent_id":` + pyx.JsonDumps(f.agentKey, true, false))
	sb.WriteString(`,"tool_use_id":` + pyx.JsonDumps(f.toolKey, true, false))
	sb.WriteString(`,"hook_entered":true`)
	sb.WriteString(`,"state_found":` + b(f.state))
	sb.WriteString(`,"mtime_match":` + b(f.mtime))
	sb.WriteString(`,"size_match":` + b(f.size))
	sb.WriteString(`,"range_covered":` + b(f.covered))
	sb.WriteString(`,"structure_eligible":` + b(f.structElig))
	sb.WriteString(`,"structure_reason":` + s(f.structReason))
	sb.WriteString(`,"exit_reason":` + s(f.exitReason))
	sb.WriteString(`,"mode":` + pyx.JsonDumps(f.mode, true, false))
	sb.WriteString(`,"output_emitted":` + t(f.outputEmitted))
	sb.WriteString(`,"event_written":` + t(f.eventWritten) + `}`)
	return sb.String()
}

// finish is Funnel.finish() with the structure_funnel.append sink.
func finish(f *prrFunnel, snap string) {
	if f.sessionKey == "" || f.toolKey == "" {
		return
	}
	dir := filepath.Join(snap, "diagnostics")
	if err := store.MkdirLeafMode(dir, 0o700); err != nil {
		return
	}
	_ = prrAppendLineCapped(filepath.Join(dir, "structure_funnel.jsonl"), line(f), platform.PtLogCapFunnel)
}
