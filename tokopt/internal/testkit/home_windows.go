package testkit

// Home isolation and custom redaction patterns for the redaction tests (redact,
// hooks/preread). The callers pass the redact names they need, so this package
// imports nothing of the module.

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
)

// IsolateHome points HOME, USERPROFILE, TEMP and TMP at a fresh temp dir,
// clears HOMEDRIVE, HOMEPATH, CLAUDE_CONFIG_DIR and every name in empty, and
// returns the dir.
func IsolateHome(t *testing.T, empty ...string) string {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "TEMP", "TMP"} {
		t.Setenv(k, home)
	}
	for _, k := range append([]string{"HOMEDRIVE", "HOMEPATH", "CLAUDE_CONFIG_DIR"}, empty...) {
		t.Setenv(k, "")
	}
	return home
}

// SeedPatterns writes <claude>/token-optimizer/redact-patterns.json and, when
// verdicts is not "", the probe cache record for that file's hash. It returns
// the hash. The caller resets redact's pattern cache afterwards.
func SeedPatterns(t *testing.T, claude, patterns, verdicts string) string {
	t.Helper()
	dir := filepath.Join(claude, "token-optimizer")
	WriteFile(t, filepath.Join(dir, "redact-patterns.json"), patterns)
	sum := sha256.Sum256([]byte(patterns))
	hash := hex.EncodeToString(sum[:])
	if verdicts != "" {
		WriteFile(t, filepath.Join(dir, "redact-probe-cache.json"),
			`{"`+hash+`": {"verdicts": `+verdicts+`, "complete": true, "probed_at": "2026-01-01T00:00:00+00:00"}}`)
	}
	return hash
}
