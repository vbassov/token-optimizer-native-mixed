package preread

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// TestColTopicWithheldWhenCustomRedactionFails: a custom pattern file that
// fails to load makes redact_credentials raise, so _extract_topic stores no
// topic. The prompt text (and the secret in it) must never come back as one.
func TestColTopicWithheldWhenCustomRedactionFails(t *testing.T) {
	home := rdIsolateHome(t)
	rdSeedPatterns(t, filepath.Join(home, ".claude"), `{"patterns": [`, "")
	t.Cleanup(redact.RdCustomReset)
	ledger.ColRedactProblemOnce = sync.Once{}
	var warn strings.Builder
	e := &store.ColEnv{Warn: func(s string) { warn.WriteString(s) }}
	topic, ok := ledger.ColExtractTopic(e, "# deploy with MYCO-12345678 now")
	if ok || topic != "" {
		t.Fatalf("topic = %q, %v; want none while the custom patterns cannot be applied", topic, ok)
	}
	if !strings.Contains(warn.String(), "nothing that needs redaction is written") {
		t.Errorf("stderr = %q, want the rdCustomProblem reason", warn.String())
	}
	if strings.Contains(warn.String(), "12345678") {
		t.Errorf("stderr leaks the prompt: %q", warn.String())
	}
}
