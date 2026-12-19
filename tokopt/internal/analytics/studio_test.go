package analytics

import (
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func TestStudioRender(t *testing.T) {
	raw, err := pyx.Loads(`{"version":"test","generated_at":"2026-12-19T08:00:00","trends":{"daily":[
		{"date":"2026-12-19","sessions":2,"total_cost_usd":3.75},
		{"date":"2026-12-18","sessions":1,"total_cost_usd":0.002},
		{"date":"not-a-date","sessions":1}
	]},"plan":"</script><b>untrusted</b>"}`)
	if err != nil {
		t.Fatal(err)
	}
	page, err := DbRender(DbAssets(), raw.(pyx.Dict))
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{
		`data-tab="today"`, `data-tab="spend"`, `data-tab="fix"`, `data-tab="settings"`,
		`data-day="2026-12-19"`, "$3.75", "&lt;$0.01", "function navigate", "html.dark body", "data:font/woff2;base64,",
	} {
		if !strings.Contains(page, text) {
			t.Errorf("missing %q", text)
		}
	}
	for _, text := range []string{`data-day="not-a-date"`, "</script><b>untrusted", "/*@include", "<!--@studio-->", "window.__TOKEN_DATA__", "?classic", "innerHTML"} {
		if strings.Contains(page, text) {
			t.Errorf("unexpected %q", text)
		}
	}
}

func TestStudioEmptySnapshot(t *testing.T) {
	page, err := DbRender(DbAssets(), nil)
	if err != nil || !strings.Contains(page, `id="spend"`) || strings.Contains(page, "NaN%") {
		t.Fatalf("empty dashboard: %v", err)
	}
}
