package quality

import (
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// A credential used as a dictionary key is redacted like any other string.
func TestPtRedactDeepRedactsKeys(t *testing.T) {
	// Not CLAUDE_CONFIG_DIR: CI temp paths use 8.3 names, which redaction does
	// not accept there.
	testkit.IsolateHome(t, redact.RdCustomEnv)
	redact.RdCustomReset()
	t.Cleanup(redact.RdCustomReset)
	key := "ghp_" + strings.Repeat("B", 36)
	v, redOK := PtQRedactDeep(pyx.JsonObj{{K: key, V: "v"}})
	got, ok := v.(pyx.JsonObj)
	if !redOK || !ok || len(got) != 1 || strings.Contains(got[0].K, key) {
		t.Fatalf("key left in clear: %v", got)
	}
}
