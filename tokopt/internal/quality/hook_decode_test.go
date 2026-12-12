package quality

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// Transcript and checkpoint files the hooks used to skip whole: a byte that
// is not UTF-8 (read with errors="replace"), a UTF-8 BOM, bare CR newlines.
func TestHookDecodeQuirks(t *testing.T) {
	dir := t.TempDir()
	tr := filepath.Join(dir, "s.jsonl")
	body := "{\"type\":\"assistant\",\"message\":{\"model\":\"claude-opus-4-5\",\"content\":\"caf\xe9\"}}\r" +
		"{\"type\":\"assistant\",\"message\":{\"model\":\"claude-sonnet-4-5\"}}\r\n" +
		"{\"type\":\"assistant\",\"message\":{\"model\":\"claude-opus-4-5\",\"content\":\"\xff\"}}\n"
	if err := os.WriteFile(tr, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := platform.CatchSkip(func() { got = PtQDominantModel(tr) }); err != nil {
		t.Fatalf("ptQDominantModel skipped: %v", err)
	}
	if want := PtQNormalizeModelName("claude-opus-4-5"); got != want || got == "" {
		t.Errorf("dominant model = %q, want %q", got, want)
	}

	for _, line := range []string{"\xef\xbb\xbf{\"a\":1}\n", "{\"a\":\"caf\xe9\"}\n"} {
		var ok bool
		if err := platform.CatchSkip(func() { _, ok = ptQLineRecord([]byte(line), false) }); err != nil {
			t.Fatalf("ptQLineRecord(%q) skipped: %v", line, err)
		}
		if want := line[0] == 0xEF; ok != want { // the BOM line parses; the bad byte is a UnicodeDecodeError
			t.Errorf("ptQLineRecord(%q) ok = %v, want %v", line, ok, want)
		}
	}
	if _, ok := pcBoundaryRow([]byte("\xef\xbb\xbf{\"type\":\"system\",\"subtype\":\"compact_boundary\"}\n")); !ok {
		t.Error("pcBoundaryRow did not read a utf-8-sig line")
	}

	v, ok := ptQParseLine([]byte("{\"text\":\"a\xe9b\"}"))
	if o, isObj := v.(pyx.Dict); !ok || !isObj || pyx.DictGetOr(o, "text", nil) != "a�b" {
		t.Errorf("ptQParseLine with a bad byte = %v, %v", v, ok)
	}
}
