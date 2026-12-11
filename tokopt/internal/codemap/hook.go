package codemap

import (
	"os"
)

// HookTrace is a test hook (tokopt/rehearsal.ps1): it records
// which path was taken.
func HookTrace(kind string) {
	if trace := os.Getenv("TOKOPT_HOOK_TRACE"); trace != "" {
		_ = os.WriteFile(trace, []byte(kind+"\n"), 0o600)
	}
}
