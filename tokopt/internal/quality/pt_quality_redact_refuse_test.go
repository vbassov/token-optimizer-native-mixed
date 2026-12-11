package quality

import (
	"io"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// When the credential redactor refuses a text (here: bytes that are not
// UTF-8), the checkpoint code stores nothing and says so; it no longer panics
// the whole hook into a skip.
func TestQualityRedactRefusalStoresNothing(t *testing.T) {
	old := redact.RdWarnOut
	redact.RdWarnOut = io.Discard
	defer func() { redact.RdWarnOut = old }()

	state := pyx.JsonObj{{K: "task_state", V: pyx.JsonObj{{K: "current_direction", V: []any{"use token sk-ant-api03-\xff here"}}}}}
	var out any
	var ok bool
	if err := platform.CatchSkip(func() { out, ok = PtQRedactDeep(state) }); err != nil {
		t.Fatalf("ptQRedactDeep panicked into a skip: %v", err)
	}
	if ok || out != nil {
		t.Errorf("ptQRedactDeep of a refused text = %v, %v; want nil, false", out, ok)
	}
	clean := pyx.JsonObj{{K: "note", V: "plain text"}}
	if out, ok := PtQRedactDeep(clean); !ok || pyx.JsonDumps(out, false, false) != pyx.JsonDumps(clean, false, false) {
		t.Errorf("ptQRedactDeep of plain text = %v, %v", out, ok)
	}
}
