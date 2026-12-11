//go:build windows

package cmdmisc

// uc_selftest_windows.go: `tokopt mod-action --selftest`,
// _measure/mod_action_selftest.py: books a warm-prepare and a warm-cancel
// through this binary in a temporary home and reads the ledger back.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func UcModSelftest() int {
	out := checkpoint.PtTextStdout(os.Stdout)
	if err := ucModSelftestRun(); err != nil {
		_, _ = io.WriteString(out, "FAIL: "+err.Error()+"\n")
		return 1
	}
	_, _ = io.WriteString(out, "PASS\n")
	return 0
}

func ucModSelftestRun() error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	root, err := os.MkdirTemp("", "to-mod-selftest-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	transcript := filepath.Join(root, "selftest-session.jsonl")
	line := `{"type": "assistant", "timestamp": "2026-01-01T00:00:00Z", "message": {"model": "claude-sonnet-4-5", ` +
		`"usage": {"cache_read_input_tokens": 20000, "cache_creation": {"ephemeral_1h_input_tokens": 100}}}}`
	if err := os.WriteFile(transcript, []byte(line+"\r\n"), 0o600); err != nil {
		return err
	}
	st, err := os.Stat(transcript)
	if err != nil {
		return err
	}
	seconds := func(t time.Time) float64 { return float64(t.Unix()) + float64(t.Nanosecond())*1e-9 }
	data := filepath.Join(root, "data")
	// Later entries win over the inherited ones.
	env := append(os.Environ(), "HOME="+root, "USERPROFILE="+root, "CLAUDE_CONFIG_DIR="+root,
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR="+data, "TOKEN_OPTIMIZER_RUNTIME=claude")
	for _, action := range []string{"warm-prepare", "warm-cancel"} {
		event := pyx.JsonDumps(pyx.JsonObj{{K: "action", V: action}, {K: "action_id", V: "selftest"}, {K: "session_id", V: "selftest-session"},
			{K: "timestamp", V: seconds(time.Now())}, {K: "transcript_path", V: transcript}, {K: "byte_size", V: st.Size()},
			{K: "transcript_mtime", V: seconds(st.ModTime())}}, true, false)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		cmd := exec.CommandContext(ctx, self, "mod-action")
		cmd.Env, cmd.Stdin = env, strings.NewReader(event)
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		err := cmd.Run()
		cancel()
		if err != nil {
			return fmt.Errorf("%s failed: %w", action, err)
		}
		reply, err := pyx.JsonLoads(pyx.StripSpace(stdout.String()))
		obj, _ := reply.(pyx.JsonObj)
		if err != nil || !pyx.PtQTruthy(pyx.PtQGet(obj, "ok", nil)) {
			return errors.New(action + " failed")
		}
	}
	raw, err := os.ReadFile(filepath.Join(data, "keepwarm_ledger.jsonl"))
	if err != nil {
		return err
	}
	var statuses []string
	for _, row := range pyx.SplitLines(string(raw)) {
		v, err := pyx.JsonLoads(row)
		if err != nil {
			return err
		}
		obj, _ := v.(pyx.JsonObj)
		s, _ := pyx.PtQGet(obj, "status", nil).(string)
		statuses = append(statuses, s)
	}
	if !slices.Equal(statuses, []string{"firing", "cancelled"}) {
		return errors.New("ledger verification failed")
	}
	return nil
}
