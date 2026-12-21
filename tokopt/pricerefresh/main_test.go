// TestRefresh* checks the tool with fixture sources (no live dollar figures).
// TestShipped* checks the committed table, and runs on the refreshed one.
package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const (
	shippedTable = "../../" + defaultPrices
	goLiterals   = "../internal/prices/col_ctx_price.go"
)

const feedJSON = `{
 "claude-opus-7": {"litellm_provider": "anthropic", "input_cost_per_token": 5e-6,
  "output_cost_per_token": 25e-6, "cache_read_input_token_cost": 5e-7,
  "cache_creation_input_token_cost": 6.25e-6, "cache_creation_input_token_cost_above_1hr": 1e-5},
 "claude-haiku-9-9": {"litellm_provider": "anthropic",
  "input_cost_per_token": 1e-7, "output_cost_per_token": 5e-7,
  "cache_read_input_token_cost": 1e-8, "cache_creation_input_token_cost": 1.25e-7,
  "cache_creation_input_token_cost_above_1hr": 2e-7,
  "input_cost_per_token_above_100k_tokens": 5e-7, "output_cost_per_token_above_100k_tokens": 2.5e-6,
  "cache_read_input_token_cost_above_100k_tokens": 5e-8,
  "cache_creation_input_token_cost_above_100k_tokens": 6.25e-7,
  "cache_creation_input_token_cost_above_1hr_above_100k_tokens": 1e-6}
}`

const officialMD = `
| Model | Base input | 5m writes | 1h writes | Cache hits | Output |
| :-- | :-- | :-- | :-- | :-- | :-- |
| Claude Opus 7 | $4 / MTok | $5 / MTok | $8 / MTok | $0.20 / MTok<sup>2</sup> | $20 / MTok |
| Claude Opus 5 | $5 / MTok | $6.25 / MTok | $10 / MTok | $0.50 / MTok | $25 / MTok |
| Claude Fable 5 | $10 / MTok | $12.50 / MTok | $20 / MTok | $1 / MTok | $50 / MTok |
| Claude Sonnet 5 | $2 / MTok<sup>3</sup> | $2.50 / MTok | $4 / MTok | $0.20 / MTok | $10 / MTok |
| Claude Sonnet 4.6 | $3 / MTok | $3.75 / MTok | $6 / MTok | $0.30 / MTok | $15 / MTok |
| Claude Haiku 4.5 | $1 / MTok | $1.25 / MTok | $2 / MTok | $0.10 / MTok | $5 / MTok |
| Claude Haiku 9.9 (for prompts up to 100,000 tokens) | $0.20 / MTok | $0.25 / MTok | $0.40 / MTok | $0.02 / MTok | $1 / MTok |
| Claude Haiku 9.9 (for prompts over 100,000 tokens) | $1 / MTok | $1.25 / MTok | $2 / MTok | $0.10 / MTok | $5 / MTok |

| Claude Opus 7 | $8 / MTok | $40 / MTok |
| Claude Haiku 9.9 (for prompts over 100,000 tokens) | $0.50 / MTok | $2.50 / MTok |
`

func fixtureFeed(t *testing.T, raw string) []member {
	t.Helper()
	feed, err := members([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return feed
}

func wantRate(t *testing.T, tab *table, key, name string, want float64) {
	t.Helper()
	got, ok := tab.cards[key].get(name)
	if !ok || got.f != want {
		t.Errorf("%s.%s = %v (present %v), want %v", key, name, got, ok, want)
	}
}

func TestRefreshOfficialPageWins(t *testing.T) {
	d, notes := build(fixtureFeed(t, feedJSON), officialMD)
	wantRate(t, d.anthropic, "opus_7", "input", 4)
	wantRate(t, d.anthropic, "opus", "input", 5)
	wantRate(t, d.anthropic, "sonnet_legacy", "input", 3)
	wantRate(t, d.anthropic, "haiku_9_9", "input", 0.2)
	wantRate(t, d.anthropic, "opus_3", "input", 15)
	wantRate(t, d.anthropic, "haiku_3", "output", 1.25)
	for name, want := range map[string]float64{"input": 1, "output": 5, "cache_read": 0.1, "cache_write": 1.25, "cache_write_1h": 2} {
		wantRate(t, d.longContext, "haiku_9_9", name, want)
	}
	joined := strings.Join(notes, "\n")
	if !strings.Contains(joined, "opus_7") || !strings.Contains(joined, "long-context") {
		t.Errorf("notes: %s", joined)
	}
	if errs := validate(d); errs != nil {
		t.Errorf("validate: %v", errs)
	}
}

func TestRefreshFeedAlone(t *testing.T) {
	d, _ := build(fixtureFeed(t, feedJSON), "")
	wantRate(t, d.longContext, "haiku_9_9", "input", 0.5)
	wantRate(t, d.longContext, "haiku_9_9", "output", 2.5)
	wantRate(t, d.longContext, "haiku_9_9", "cache_write_1h", 1)
}

func TestRefreshRefusesAGuttedTable(t *testing.T) {
	d, _ := build(nil, "")
	if validate(d) == nil {
		t.Error("a table with no live models passed")
	}
}

func TestRefreshDropsAnAbsurdCard(t *testing.T) {
	feed := fixtureFeed(t, `{"claude-opus-9": {"litellm_provider": "anthropic",
		"input_cost_per_token": 0.05, "output_cost_per_token": 1e-6}}`)
	d, notes := build(feed, officialMD)
	if _, ok := d.anthropic.cards["opus_9"]; ok {
		t.Error("opus_9 kept")
	}
	if !strings.Contains(strings.Join(notes, "\n"), "opus_9") || validate(d) != nil {
		t.Errorf("notes %v, errors %v", notes, validate(d))
	}
}

func parsed(t *testing.T, raw string) document {
	t.Helper()
	d, _, err := readDocument([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestRefreshGuard(t *testing.T) {
	old := parsed(t, `{"anthropic": {"opus": {"input": 5, "output": 25, "cache_read": 0.5},
		"haiku_9": {"input": 2, "output": 8}}, "anthropic_long_context": {"haiku_9": {"input": 4, "output": 12}}}`)
	fine := `{"anthropic": {"opus": {"input": 4, "output": 20, "cache_read": 0.5}, "haiku_9": {"input": 2, "output": 8},
		"haiku_10": {"input": 1, "output": 1}}, "anthropic_long_context": {"haiku_9": {"input": 4, "output": 12}}}`
	if a := guard(old, parsed(t, fine)); a != nil {
		t.Errorf("fine change alarmed: %v", a)
	}
	for name, change := range map[string][2]string{
		"beyond 2x":    {`"output": 20`, `"output": 60`},
		"zeroed":       {`"output": 20`, `"output": 0`},
		"rate removed": {`, "cache_read": 0.5`, ``},
		"card removed": {`"haiku_9": {"input": 2, "output": 8},`, ``},
		"long context": {`"input": 4, "output": 12`, `"input": 40, "output": 12`},
	} {
		changed := strings.Replace(fine, change[0], change[1], 1)
		if changed == fine || guard(old, parsed(t, changed)) == nil {
			t.Errorf("%s: no alarm", name)
		}
	}
}

func TestRefreshRunWritesOnlyWhenAllowed(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	feed, page := write("feed.json", feedJSON), write("page.md", officialMD)
	prices := write("prices.json", `{"anthropic": {}}`)
	args := []string{"--litellm-file", feed, "--anthropic-file", page, "--prices", prices}
	read := func() string {
		b, err := os.ReadFile(prices)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	step := func(want int, extra ...string) {
		t.Helper()
		if code := run(append(slices.Clone(args), extra...), io.Discard, io.Discard); code != want {
			t.Fatalf("exit %d, want %d", code, want)
		}
	}
	step(10, "--dry-run")
	if read() != `{"anthropic": {}}` {
		t.Fatal("--dry-run wrote")
	}
	step(10)
	written := read()
	step(0)
	if read() != written {
		t.Fatal("an unchanged refresh rewrote the table")
	}
	write("feed.json", `[]`)
	step(1)
	if read() != written {
		t.Fatal("a failed refresh wrote")
	}
	write("feed.json", feedJSON)
	write("prices.json", strings.Replace(written, `"input": 4.0`, `"input": 40.0`, 1))
	step(3)
	args[len(args)-1] = filepath.Join(dir, "absent.json")
	step(1)
}

func shipped(t *testing.T) (document, string, []byte) {
	t.Helper()
	raw, err := os.ReadFile(shippedTable)
	if err != nil {
		t.Fatal(err)
	}
	d, stamp, err := readDocument(raw)
	if err != nil {
		t.Fatal(err)
	}
	return d, stamp, raw
}

func TestShippedTableIsValid(t *testing.T) {
	d, stamp, raw := shipped(t)
	if errs := validate(d); errs != nil {
		t.Error(errs)
	}
	if string(render(d, stamp)) != string(raw) {
		t.Error("the table is not in the generated form (it is never edited by hand)")
	}
}

// TestShippedTableMatchesGoLiterals: tokopt prices from its built-in literals
// when the table cannot be read, so the two must agree on the models both name.
func TestShippedTableMatchesGoLiterals(t *testing.T) {
	d, _, _ := shipped(t)
	file, err := parser.ParseFile(token.NewFileSet(), goLiterals, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	vars := map[string]ast.Expr{}
	ast.Inspect(file, func(n ast.Node) bool {
		if v, ok := n.(*ast.ValueSpec); ok && len(v.Names) == 1 && len(v.Values) == 1 {
			vars[v.Names[0].Name] = v.Values[0]
		}
		return true
	})
	// colRates(in, out, cr, cw, cw1h)
	literal := func(e ast.Expr) map[string]float64 {
		call, ok := e.(*ast.CallExpr)
		if !ok || len(call.Args) != 5 {
			t.Fatalf("%s: a card is not a colRates call", goLiterals)
		}
		out := map[string]float64{}
		for i, name := range []string{"input", "output", "cache_read", "cache_write", "cache_write_1h"} {
			lit, ok := call.Args[i].(*ast.BasicLit)
			if !ok {
				t.Fatalf("%s: a rate is not a literal", goLiterals)
			}
			out[name], err = strconv.ParseFloat(lit.Value, 64)
			if err != nil {
				t.Fatal(err)
			}
		}
		return out
	}
	compare := func(what string, got map[string]float64, tab *table, key string) {
		input, _ := tab.cards[key].get("input")
		derived := slices.Clone(tab.cards[key])
		derived.setDefault("cache_read", flt(round6(input.f*0.1)))
		derived.setDefault("cache_write", flt(round6(input.f*1.25)))
		derived.setDefault("cache_write_1h", flt(round6(input.f*2)))
		for name, v := range got {
			if want, _ := derived.get(name); want.f != v {
				t.Errorf("%s[%s].%s = %v, prices.json has %v", what, key, name, v, want)
			}
		}
	}
	for name, tab := range map[string]*table{"colFallbackClaudeModels": d.anthropic, "colFallbackClaudeModelsLC": d.longContext} {
		lit, ok := vars[name].(*ast.CompositeLit)
		if !ok {
			t.Fatalf("%s not found in %s", name, goLiterals)
		}
		var keys []string
		for _, e := range lit.Elts {
			kv := e.(*ast.KeyValueExpr)
			key, err := strconv.Unquote(kv.Key.(*ast.BasicLit).Value)
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, key)
			if _, ok := tab.cards[key]; ok {
				compare(name, literal(kv.Value), tab, key)
			}
		}
		// The table may name newer models: without it, tokopt prices those as the
		// release before (prices.GenerationKey). It never loses one.
		for _, key := range keys {
			if _, ok := tab.cards[key]; !ok {
				t.Errorf("%s has %s, prices.json does not", name, key)
			}
		}
	}
	intro, ok := vars["colSonnetIntroRates"]
	if !ok {
		t.Fatalf("colSonnetIntroRates not found in %s", goLiterals)
	}
	compare("colSonnetIntroRates", literal(intro), d.anthropic, "sonnet")
}
