package analytics

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

// The plan offers a skill for archiving only with 30 days of history behind it,
// nothing naming it and, as a duplicate, the plugin's own content; the token is
// bound to that content.
func TestAvPlanOffersSkillsOnEvidence(t *testing.T) {
	home, claude := testkit.Isolate(t, &platform.PluginRoot)
	platform.PluginRoot = filepath.Join(home, "root")
	testkit.WriteFile(t, filepath.Join(platform.PluginRoot, "skills", "token-optimizer", "scripts", "keep"), "")
	old := time.Now().AddDate(0, 0, -60)
	aged := func(path string) {
		t.Helper()
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	plugin := filepath.Join(claude, "plugins", "cache", "m", "p", "1.0.0")
	skill := func(dir, name, body string) string {
		p := filepath.Join(dir, "skills", name)
		testkit.WriteFile(t, filepath.Join(p, "SKILL.md"), "---\nname: "+name+"\ndescription: does "+name+" things for a while\n---\n"+body)
		aged(p)
		return p
	}
	for _, n := range []string{"idle", "named", "bycommand", "byhook", "byskill"} {
		skill(claude, n, "body\n")
	}
	skill(claude, "other", "First run the byskill skill.\n")
	skill(plugin, "same", "body\n")
	skill(plugin, "custom", "body\n")
	skill(claude, "same", "body\r\n")
	skill(claude, "custom", "my own body\n")
	testkit.WriteFile(t, filepath.Join(claude, "CLAUDE.md"), "Use /named for it. named-not-this: idleness\n@extra.md\n")
	testkit.WriteFile(t, filepath.Join(claude, "extra.md"), "Also /custom.\n")
	testkit.WriteFile(t, filepath.Join(claude, "commands", "c.md"), "Run bycommand.\n")
	settingsPath := filepath.Join(claude, "settings.json")
	testkit.WriteFile(t, settingsPath, `{"enabledPlugins": {"p@m": true},
	 "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "py ~/.claude/skills/byhook/run.py"}]}]}}`)
	aged(settingsPath)
	testkit.WriteFile(t, filepath.Join(claude, "plugins", "installed_plugins.json"),
		`{"plugins": {"p@m": [{"installPath": "`+filepath.ToSlash(plugin)+`"}]}}`)
	today := time.Now().Format("2006-01-02")
	// The skill list was sent and fits its budget, which makes skills eligible.
	stamp := time.Now().Add(-time.Hour).UTC().Format("2006-01-02T15:04:05Z")
	testkit.WriteFile(t, filepath.Join(claude, "projects", "C--x", "s.jsonl"),
		`{"type":"attachment","timestamp":"`+stamp+`","attachment":{"type":"skill_listing","isInitial":true,"content":"abc","skillCount":8}}`+"\n"+
			`{"type":"assistant","timestamp":"`+stamp+
			`","requestId":"r1","message":{"id":"m1","model":"claude-sonnet-4-5","role":"assistant","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":10,"output_tokens":10}}}`+"\n")
	t.Setenv("SLASH_COMMAND_TOOL_CHAR_BUDGET", "100000")

	c, err := dbcore.NewCtx(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	t.Cleanup(transcript.CloseComputeCache) // or the temp dir cannot be removed
	c.PluginRoot = platform.PluginRoot
	x := DbGapRfAvCtx(c)
	db := store.ColInitTrendsDB(x.Sc.E)
	session := func(path, date string) {
		t.Helper()
		if _, err := db.Exec("INSERT INTO session_log (jsonl_path, date, parent_daily_usage_json, daily_metrics_json) VALUES (?, ?, ?, ?)", path, date,
			`{"`+today+`": {"claude-sonnet-4-5": {"requests": 1000, "input": 100}}}`, `{}`); err != nil {
			t.Fatal(err)
		}
		if err := db.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	defer db.Close()

	plan := func() (ids []string, advice string, items []pyx.Dict) {
		t.Helper()
		c.MemoStore = nil
		p := AvBuildPlan(DbGapRfAvCtx(c))
		list, _ := pyx.DictGetOr(p, "items", nil).([]any)
		for _, v := range list {
			it := v.(pyx.Dict)
			if id, _ := pyx.DictGetOr(it, "id", nil).(string); strings.Contains(id, "_skill:") {
				ids = append(ids, id)
				items = append(items, it)
			}
		}
		advice, _ = pyx.DictGetOr(p, "advice", nil).(string)
		return ids, advice, items
	}

	// Ten days of history: only the duplicate needs none.
	session("recent", time.Now().AddDate(0, 0, -10).Format("2006-01-02"))
	ids, advice, _ := plan()
	if !slices.Equal(ids, []string{"duplicate_skill:same"}) || !strings.Contains(advice, "30 days") {
		t.Errorf("short history: %v %q", ids, advice)
	}

	session("old", time.Now().AddDate(0, 0, -45).Format("2006-01-02"))
	ids, advice, items := plan()
	want := []string{"duplicate_skill:same", "unused_skill:idle", "unused_skill:other"}
	if !slices.Equal(ids, want) || strings.Contains(advice, "not offered") {
		t.Fatalf("offered %v (%q), want %v", ids, advice, want)
	}
	token := AvPlanToken(items)
	testkit.WriteFile(t, filepath.Join(claude, "skills", "idle", "SKILL.md"), "---\nname: idle\ndescription: does idle things for a while\n---\nedited\n")
	aged(filepath.Join(claude, "skills", "idle"))
	if _, _, again := plan(); AvPlanToken(again) == token {
		t.Error("the token survived a change of a skill's content")
	}

	// A reference source that cannot be read: nothing is taken as unreferenced.
	testkit.WriteFile(t, filepath.Join(claude, "commands", "big.md"), strings.Repeat("x", avSkillMaxFile+1))
	ids, advice, _ = plan()
	if !slices.Equal(ids, []string{"duplicate_skill:same"}) || !strings.Contains(advice, "big.md") {
		t.Errorf("unreadable source: %v %q", ids, advice)
	}
}

func TestAvSkillDuplicate(t *testing.T) {
	dir := t.TempDir()
	plugin, local := filepath.Join(dir, "plugin"), filepath.Join(dir, "local")
	testkit.WriteFile(t, filepath.Join(plugin, "SKILL.md"), "a\nb\n")
	testkit.WriteFile(t, filepath.Join(plugin, "ref.md"), "more")
	for _, tc := range []struct {
		body, extra, why string
	}{
		{"a\r\nb\r\n", "", ""},
		{"a\nc\n", "", "SKILL.md differs"},
		{"a\nb\n", "run.py", "extra files (run.py)"},
	} {
		_ = os.RemoveAll(local)
		testkit.WriteFile(t, filepath.Join(local, "SKILL.md"), tc.body)
		testkit.WriteFile(t, filepath.Join(local, ".hidden"), "x")
		if tc.extra != "" {
			testkit.WriteFile(t, filepath.Join(local, tc.extra), "x")
		}
		dup, why := AvSkillDuplicate(local, []string{plugin})
		if dup != (tc.why == "") || !strings.Contains(why, tc.why) {
			t.Errorf("%q + %q: %v %q", tc.body, tc.extra, dup, why)
		}
	}
	if dup, _ := AvSkillDuplicate(plugin, []string{plugin}); dup {
		t.Error("the plugin's own folder is not a copy of it")
	}
}
