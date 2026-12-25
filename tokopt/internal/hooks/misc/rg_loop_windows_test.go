package hookmisc

// The re-fetch guard lets a repeated MCP call through, so the model gets fresh
// data, and denies only a proven loop. Archives are invented, under t.TempDir().

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func TestGuardDeniesOnlyAProvenLoop(t *testing.T) {
	const (
		sid     = "sess-loop"
		payload = `{"session_id":"` + sid + `","tool_name":"mcp__srv__list","tool_input":{"q":"a"}}`
	)
	savedRoot := platform.PluginRoot
	platform.PluginRoot = `C:\plugin`
	t.Cleanup(func() { platform.PluginRoot = savedRoot })
	now := time.Date(2031, 1, 1, 12, 0, 0, 0, time.UTC)

	// call is one earlier archived call, oldest first.
	type call struct {
		ago       time.Duration
		response  string
		truncated bool
	}
	cases := []struct {
		name    string
		calls   []call
		payload string
		window  string
		reset   time.Duration // context reset this long ago (0: none)
		deny    bool
	}{
		{name: "first repeat", calls: []call{{10 * time.Second, "same", false}}},
		{name: "third identical call", calls: []call{{60 * time.Second, "same", false}, {10 * time.Second, "same", false}}, deny: true},
		{name: "answers differ", calls: []call{{60 * time.Second, "old", false}, {10 * time.Second, "new", false}}},
		{name: "answered differently before", calls: []call{{time.Hour, "old", false}, {60 * time.Second, "same", false}, {10 * time.Second, "same", false}}},
		{name: "older call outside the window", calls: []call{{200 * time.Second, "same", false}, {10 * time.Second, "same", false}}},
		{name: "longer window asked for", calls: []call{{200 * time.Second, "same", false}, {10 * time.Second, "same", false}}, window: "300"},
		{name: "guard turned off", calls: []call{{60 * time.Second, "same", false}, {10 * time.Second, "same", false}}, window: "0"},
		{name: "context reset in between", calls: []call{{60 * time.Second, "same", false}, {10 * time.Second, "same", false}}, reset: 30 * time.Second},
		{name: "cut archives", calls: []call{{60 * time.Second, "same", true}, {10 * time.Second, "same", true}}},
		{name: "no arguments in the payload", calls: []call{{60 * time.Second, "same", false}, {10 * time.Second, "same", false}},
			payload: `{"session_id":"` + sid + `","tool_name":"mcp__srv__list"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap := t.TempDir()
			t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", snap)
			t.Setenv("TOKEN_OPTIMIZER_REFETCH_GUARD_WINDOW_SECONDS", c.window)
			dir := filepath.Join(snap, "tool-archive", sid)
			hash := posttool.ToolFingerprint("mcp__srv__list", map[string]any{"q": "a"})
			manifest := ""
			for i, k := range c.calls {
				id := "toolu_" + pyx.Itoa(i)
				testkit.WriteFile(t, filepath.Join(dir, id+".json"),
					pyx.Dumps(pyx.Dict{{K: "response", V: k.response}}, true, false))
				manifest += pyx.Dumps(pyx.Dict{{K: "tool_name", V: "mcp__srv__list"}, {K: "tool_use_id", V: id},
					{K: "args_hash", V: hash}, {K: "tokens_est", V: int64(0)}, {K: "truncated", V: k.truncated},
					{K: "timestamp", V: now.Add(-k.ago).Format("2006-01-02T15:04:05+00:00")}}, true, false) + "\n"
			}
			testkit.WriteFile(t, filepath.Join(dir, "manifest.jsonl"), manifest)
			if c.reset > 0 {
				testkit.WriteFile(t, filepath.Join(dir, "context_reset_at"), pyx.Itoa64(now.Add(-c.reset).Unix()))
			}
			text := c.payload
			if text == "" {
				text = payload
			}
			var out strings.Builder
			if !rgNativeTo([]byte(text), now, &out) {
				t.Fatalf("handed off: %s", platform.HandOffReason(""))
			}
			if got := strings.Contains(out.String(), `"deny"`); got != c.deny {
				t.Errorf("deny = %v, want %v: %s", got, c.deny, out.String())
			}
			if c.deny && !strings.Contains(out.String(), "toolu_1") {
				t.Errorf("the denial does not name the newest saved result: %s", out.String())
			}
		})
	}
}
