package quality

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptQDominantLegacy is PtQDominantModel as it read the bytes before the memo:
// the reference the fast pass and the parse's count must match.
func ptQDominantLegacy(data []byte) string {
	text := strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(data), "\r\n", "\n"), "\r", "\n")
	counts := map[string]int{}
	var order []string
	for line := range strings.SplitSeq(text, "\n") {
		if line == "" {
			continue
		}
		v, err := (&pyx.SurMasker{}).Loads(line)
		if err != nil {
			continue
		}
		d, ok := v.(pyx.Dict)
		if !ok {
			continue
		}
		msg, ok := pyx.DictGetOr(d, "message", nil).(pyx.Dict)
		if !ok {
			continue
		}
		m := pyx.DictGetOr(msg, "model", nil)
		if !pyx.PtQTruthy(m) {
			continue
		}
		if _, isStr := m.(string); !isStr {
			continue
		}
		n := PtQNormalizeModelName(m)
		if n == "" {
			continue
		}
		if counts[n] == 0 {
			order = append(order, n)
		}
		counts[n]++
	}
	best := ""
	for _, n := range order {
		if best == "" || counts[n] > counts[best] {
			best = n
		}
	}
	return best
}

// The dominant model is the same through the line pass, the '\r' pass, the
// memo and a full parse's count, on lines that test each rule.
func TestDominantModelMatchesLegacy(t *testing.T) {
	ptQDominantMemoReset()
	ptQParseMemoReset()
	t.Cleanup(func() { ptQDominantMemoReset(); ptQParseMemoReset() })
	const bs = `\` // escapes below are spelled bs + "u...", as in the file
	a := func(model string) string {
		return `{"type":"assistant","timestamp":"2026-12-08T10:00:02Z","message":{"model":"` + model + `","content":[{"type":"text","text":"ok"}]}}`
	}
	lines := map[string]string{
		"opus":      a("claude-opus-4-5"),
		"sonnet":    a("claude-sonnet-4-5"),
		"sonnet5":   a("claude-sonnet-5"),
		"haiku":     a("claude-haiku-4-5"),
		"synthetic": a("<synthetic>"),
		"other":     a("gpt-x"),
		"nonstr":    `{"type":"assistant","message":{"model":123}}`,
		"empty":     a(""),
		"escaped":   `{"type":"assistant","message":{"mod` + bs + `u0065l":"claude-haiku-4-5"}}`,
		"escaped2":  `{"type":"assistant","message":{"` + bs + `u006Dodel":"claude-haiku-4-5"}}`,
		"dupkey":    `{"type":"assistant","message":{"model":"claude-opus-4"},"message":{"model":"claude-haiku-4"}}`,
		"badutf8":   `{"type":"assistant","message":{"model":"claude-haiku-4","content":"x` + "\xff\xfe" + `y"}}`,
		"user":      `{"type":"user","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"say \"model\" twice"}}`,
		"notjson":   `{"message":{"model":"claude-opus-4"`,
		"list":      `[{"message":{"model":"claude-opus-4"}}]`,
		"blank":     `   `,
	}
	cases := []struct {
		name  string
		order []string
	}{
		{"tie first seen", []string{"sonnet", "opus", "opus", "sonnet"}},
		{"most frequent", []string{"opus", "haiku", "haiku", "sonnet5", "haiku"}},
		{"none", []string{"user", "synthetic", "nonstr", "empty", "notjson", "list", "blank"}},
		{"other names count", []string{"other", "other", "opus"}},
		{"escaped key and dup", []string{"escaped", "dupkey", "opus", "escaped2"}},
		{"invalid utf8", []string{"badutf8", "badutf8", "opus"}},
		{"mixed", []string{"user", "opus", "blank", "sonnet", "sonnet", "synthetic", "haiku", "user", "sonnet"}},
	}
	e := ptQMemoEnv(t, nil)
	for _, c := range cases {
		var parts []string
		for _, k := range c.order {
			parts = append(parts, lines[k])
		}
		for _, form := range []struct {
			name, sep, tail string
		}{{"lf", "\n", "\n"}, {"lf partial", "\n", ""}, {"blank lines", "\n\n", "\n"}, {"crlf", "\r\n", "\r\n"}, {"cr", "\r", ""}} {
			data := []byte(strings.Join(parts, form.sep) + form.tail)
			want := ptQDominantLegacy(data)
			if got := ptQDominantOf(data); got != want {
				t.Errorf("%s/%s: pass = %q, legacy %q", c.name, form.name, got, want)
			}
			path := filepath.Join(t.TempDir(), "s.jsonl")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			// The parse's count (when it fills the memo) is the same answer.
			ptQDominantMemoReset()
			ptQParseMemoReset()
			parseJSONLForQuality(e, path, nil)
			got, hit := ptQDominantMemoGet(data)
			if hit && got != want {
				t.Errorf("%s/%s: parse count = %q, legacy %q", c.name, form.name, got, want)
			}
			if hit == strings.Contains(form.sep, "\r") {
				t.Errorf("%s/%s: parse filled the memo = %v", c.name, form.name, hit)
			}
			if got := PtQDominantModel(path); got != want {
				t.Errorf("%s/%s: PtQDominantModel = %q, legacy %q", c.name, form.name, got, want)
			}
			if got := PtQDominantModel(path); got != want { // memo hit
				t.Errorf("%s/%s: memo = %q, legacy %q", c.name, form.name, got, want)
			}
		}
	}
	// A lone surrogate: strict decoding cannot judge the line, so the parse
	// hands off and fills nothing; the lenient pass still counts it.
	data := []byte(a("claude-opus-4") + "\n" + `{"type":"assistant","message":{"model":"claude-haiku-4","content":"x\ud83d y"}}` + "\n" +
		`{"type":"assistant","message":{"model":"claude-haiku-4"}}` + "\n")
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ptQDominantMemoReset()
	parseJSONLForQuality(e, path, nil)
	if _, hit := ptQDominantMemoGet(data); hit {
		t.Fatal("a parse that hands off filled the memo")
	}
	if got, want := PtQDominantModel(path), ptQDominantLegacy(data); got != want || want != "haiku" {
		t.Fatalf("lone surrogate: %q, legacy %q", got, want)
	}
	// The file changed: counted again.
	if err := os.WriteFile(path, []byte(a("claude-opus-4")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := PtQDominantModel(path); got != "opus" {
		t.Fatalf("changed file: %q", got)
	}
	// A hit is compared in chunks: same size other bytes, a longer file and a
	// shorter one are all counted again; the same bytes are a hit.
	big := strings.Repeat(a("claude-opus-4")+"\n", 40000) // over one chunk
	for _, c := range []struct{ body, want string }{
		{big, "opus"},
		{strings.Replace(big, "opus", "haik", 30000), "claude-haik-4"}, // same size, other bytes
		{big + a("claude-haiku-4") + "\n", "opus"},
		{big[:len(big)/2], "opus"},
		{big, "opus"},
	} {
		if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := PtQDominantModel(path); got != c.want {
			t.Fatalf("len %d: %q, want %q", len(c.body), got, c.want)
		}
	}
	if m, hit := ptQDominantMemoMatchFile(path); !hit || m != "opus" {
		t.Fatalf("same bytes: %q %v", m, hit)
	}
}
