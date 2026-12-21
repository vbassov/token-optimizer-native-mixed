package main

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRefreshKeepsRetiredModels(t *testing.T) {
	old := parsed(t, `{"anthropic": {"haiku_3_5": {"input": 0.8, "output": 4}, "opus_9": {"input": 5, "output": 25},
		"haiku_9_9": {"input": 1, "output": 5}}, "anthropic_long_context": {"haiku_9_9": {"input": 2, "output": 9}}}`)
	updated := parsed(t, `{"anthropic": {"haiku_9_9": {"input": 1, "output": 5}}}`)
	kept := keepRetired(old, updated, []string{"dropped anthropic.opus_9: out-of-range input"})
	if !slices.Equal(kept, []string{"haiku_3_5"}) {
		t.Fatalf("kept %v", kept)
	}
	wantRate(t, updated.anthropic, "haiku_3_5", "output", 4)
	// A card dropped as absurd, and a long-context price of a live model, still alarm.
	if a := guard(old, updated); len(a) != 2 {
		t.Errorf("alarms: %v", a)
	}
}

func TestRefreshAddedModels(t *testing.T) {
	base, _ := build(fixtureFeed(t, feedJSON), officialMD)
	without := func(keys ...string) document {
		d, _ := build(fixtureFeed(t, feedJSON), officialMD)
		for _, k := range keys {
			d.anthropic.delete(k)
			d.longContext.delete(k)
		}
		return d
	}
	if got := addedModels(without("opus_7", "haiku_9_9"), base, officialMD); !slices.Equal(got, []string{"haiku_9_9", "opus_7"}) {
		t.Errorf("additions: %v", got)
	}
	changed := without("opus_7")
	changed.anthropic.cards["sonnet_5"] = rates(3, 15, 0.3, 3.75, 6)
	noLC := without()
	noLC.longContext.delete("haiku_9_9")
	for name, got := range map[string][]string{
		"nothing new":                      addedModels(base, base, officialMD),
		"another price changed too":        addedModels(changed, base, officialMD),
		"a model is gone":                  addedModels(base, without("opus_7"), officialMD),
		"only the community feed names it": addedModels(without("opus_7"), base, strings.ReplaceAll(officialMD, "Claude Opus 7", "Opus 7")),
		"new long-context price":           addedModels(noLC, base, officialMD),
		"no official page":                 addedModels(without("opus_7"), base, ""),
	} {
		if got != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
	// A page that does not state one plain price for the new model.
	const row = "| Claude Opus 7 | $4 / MTok | $5 / MTok | $8 / MTok | $0.20 / MTok<sup>2</sup> | $20 / MTok |"
	for name, change := range map[string][2]string{
		"another full row disagrees": {"\n| Model |", "\n" + strings.ReplaceAll(row, "$4 ", "$6 ") + "\n\n| Model |"},
		"a zero rate":                {row, strings.Replace(row, "$20", "$0", 1)},
		"another prompt threshold": {row, strings.Replace(row, "Opus 7", "Opus 7 (for prompts up to 200,000 tokens)", 1) + "\n" +
			strings.Replace(row, "Opus 7", "Opus 7 (for prompts over 200,000 tokens)", 1)},
		"half a price by length": {row, strings.Replace(row, "Opus 7", "Opus 7 (for prompts up to 100,000 tokens)", 1)},
		"a .0 release":           {row, strings.Replace(row, "Opus 7", "Opus 7.0", 1)},
		"an unknown family":      {row, strings.Replace(row, "Opus 7", "Nova 7", 1)},
	} {
		page := strings.Replace(officialMD, change[0], change[1], 1)
		if page == officialMD {
			t.Fatalf("%s: the page did not change", name)
		}
		// Without the feed's own Opus 7, so the page's row is the addition.
		feed := fixtureFeed(t, strings.Replace(feedJSON, "claude-opus-7", "x", 1))
		updated, _ := build(feed, page)
		old, _ := build(feed, strings.Replace(officialMD, row, "", 1))
		if got := addedModels(old, updated, page); got != nil {
			t.Errorf("%s: %v", name, got)
		}
	}
}

func TestRefreshSurvivesARetiredRepresentative(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	full, _ := build(fixtureFeed(t, feedJSON), officialMD)
	args := []string{"--litellm-file", write("feed.json", feedJSON), "--prices", write("prices.json", string(render(full, ""))),
		"--anthropic-file", write("page.md", strings.Replace(officialMD, "Claude Sonnet 4.6", "Sonnet 4.6", 1))}
	if code := run(args, io.Discard, io.Discard); code != 0 {
		t.Errorf("exit %d, want 0: the shipped card is kept", code)
	}
}

func TestRefreshRelease(t *testing.T) {
	const (
		table  = `{"anthropic": {"opus_5": {"input": 5, "output": 25}%s}}`
		more   = `, "opus_5_6": {"input": 4, "output": 20}, "sonnet_5_6": {"input": 2, "output": 10}`
		plugin = "{\n  \"version\": \"6.4.9\",\n  \"x\": 1\n}\n"
		market = "{\"plugins\": [{\"version\": \"6.4.9\"}]}\n"
		log    = "# Changelog\n\n## [6.4.9] - 2026-01-01\n\n- Old.\n"
	)
	setup := func(t *testing.T, plugin, market, log string) (string, string) {
		root := t.TempDir()
		for name, text := range map[string]string{pluginManifest: plugin, marketplaceManifest: market, changelog: log,
			defaultPrices: strings.Replace(table, "%s", more, 1), "before.json": strings.Replace(table, "%s", "", 1)} {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return root, filepath.Join(root, "before.json")
	}
	read := func(t *testing.T, root, name string) string {
		b, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	root, before := setup(t, plugin, market, log)
	var out strings.Builder
	if code := runRelease([]string{"--root", root, "--before", before}, &out, io.Discard); code != 0 || out.String() != "6.4.10\n" {
		t.Fatalf("exit %d, printed %q", code, out.String())
	}
	if got := read(t, root, pluginManifest); got != strings.Replace(plugin, "6.4.9", "6.4.10", 1) {
		t.Errorf("plugin.json: %s", got)
	}
	if got := read(t, root, marketplaceManifest); got != strings.Replace(market, "6.4.9", "6.4.10", 1) {
		t.Errorf("marketplace.json: %s", got)
	}
	got := read(t, root, changelog)
	if !strings.HasPrefix(got, "# Changelog\n\n## [6.4.10] - ") || !strings.HasSuffix(got, strings.TrimPrefix(log, "# Changelog\n\n")) ||
		!strings.Contains(got, "- Prices for new Claude models: Opus 5.6, Sonnet 5.6.\n\n## [6.4.9]") {
		t.Errorf("changelog: %s", got)
	}

	for name, f := range map[string][3]string{
		"manifests disagree":  {plugin, strings.Replace(market, "6.4.9", "6.4.8", 1), log},
		"unreleased changes":  {plugin, market, strings.Replace(log, "## [6.4.9]", "## Unreleased\n\n- New.\n\n## [6.4.9]", 1)},
		"two versions in one": {plugin + plugin, market, log},
	} {
		root, before := setup(t, f[0], f[1], f[2])
		if code := runRelease([]string{"--root", root, "--before", before}, io.Discard, io.Discard); code != 1 {
			t.Errorf("%s: exit %d", name, code)
		}
		if read(t, root, pluginManifest) != f[0] || read(t, root, marketplaceManifest) != f[1] || read(t, root, changelog) != f[2] {
			t.Errorf("%s: a refused release wrote", name)
		}
	}
	root, before = setup(t, plugin, market, log)
	if code := runRelease([]string{"--root", root, "--before", filepath.Join(root, defaultPrices)}, io.Discard, io.Discard); code != 1 {
		t.Errorf("no new model: exit %d (%s)", code, before)
	}
}
