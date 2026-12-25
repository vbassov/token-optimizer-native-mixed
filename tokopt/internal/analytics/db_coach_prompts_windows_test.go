//go:build windows

package analytics

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

// The costliest prompts reach the page and `coach --json`: a secret in one, even
// where the 300-character cut splits it, must not.
func TestCostlyPromptsAreRedactedBeforeTheCut(t *testing.T) {
	_, claude := testkit.Isolate(t, &platform.PluginRoot)
	platform.PluginRoot = testkit.RepoDir(t)
	t.Cleanup(transcript.CloseComputeCache) // or the temp dir cannot be removed
	c, err := dbcore.NewCtx(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	secret := "sk-ant-api03-" + strings.Repeat("Ab3dEf7hJk", 9) // built here: no literal key in the repo
	// The cut at 300 falls 10 characters into the first secret.
	prompt := strings.Repeat("word ", 58) + secret + " and token=" + secret
	line := func(v pyx.Dict) string { return pyx.Dumps(v, false, false) + "\n" }
	path := filepath.Join(claude, "projects", "C--x", "11111111-2222-3333-4444-555555555555.jsonl")
	testkit.WriteFile(t, path, line(pyx.Dict{{K: "type", V: "user"}, {K: "message", V: pyx.Dict{
		{K: "role", V: "user"}, {K: "content", V: prompt}}}})+
		line(pyx.Dict{{K: "type", V: "assistant"}, {K: "message", V: pyx.Dict{{K: "model", V: "claude-opus-4-6"},
			{K: "usage", V: pyx.Dict{{K: "input_tokens", V: int64(1000)}, {K: "output_tokens", V: int64(10)}}}}}}))

	old := filepath.Join(c.SnapshotDir, "coach_costly_prompts.json")
	testkit.WriteFile(t, old, `{"version":1,"files":{"x":[{"text":"`+secret+`"}]}}`)

	got := dbCoachCostlyPrompts(c, dbDetectColEnv(c), path, dbcore.PricingTier(c), 3)
	if len(got) != 1 {
		t.Fatalf("got %d prompts, want 1", len(got))
	}
	text, _ := pyx.DictGetOr(got[0], "text", "").(string)
	if !strings.HasPrefix(text, "word word") || pyx.RuneLen(text) > 300 {
		t.Errorf("excerpt = %q", text)
	}
	if strings.Contains(text, secret[:10]) {
		t.Errorf("the excerpt shows part of the secret: %q", text)
	}
	dbCoachDropPromptStore(c)
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("the old unredacted store is still there: %v", err)
	}
}

func TestCostlyPromptTheRedactorRefusesIsNotKept(t *testing.T) {
	warn := redact.WarnOut
	redact.WarnOut = io.Discard
	defer func() { redact.WarnOut = warn }()
	if got := dbCoachPromptExcerpt("token sk-ant-api03-\xff here"); got != dbCoachPromptWithheld {
		t.Errorf("excerpt of a refused text = %q", got)
	}
}
