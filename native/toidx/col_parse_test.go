package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// colTestEnv: a temp home with ~/.claude/projects, literal price tables
// (TOKEN_OPTIMIZER_PRICING_AS_OF skips prices.json) and no real-home access.
func colTestEnv(t *testing.T, extra map[string]string) *colEnv {
	t.Helper()
	home := t.TempDir()
	claude := filepath.Join(home, ".claude")
	if err := os.MkdirAll(filepath.Join(claude, "projects"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv(rdCustomEnv, "")
	os.Unsetenv(rdCustomEnv)
	env := map[string]string{
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR":  filepath.Join(home, "snap"),
		"TOKEN_OPTIMIZER_PRICING_AS_OF": "2026-12-01",
	}
	for k, v := range extra {
		env[k] = v
	}
	e := &colEnv{
		ptQEnv: &ptQEnv{lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
			claudeDir: claude, now: time.Now()},
		Home: home, CacheRoot: filepath.Join(home, "cache"), t0: time.Now(),
	}
	if _, ok := env["TOKEN_OPTIMIZER_PRICING_AS_OF"]; !ok || env["TOKEN_OPTIMIZER_PRICING_AS_OF"] == "" {
		delete(env, "TOKEN_OPTIMIZER_PRICING_AS_OF")
	}
	colCtxCur = nil
	clear(colParseMemo)
	colSessionDirIdx.set = false
	t.Cleanup(func() { colCtxCur = nil; clear(colParseMemo); colSessionDirIdx.set = false })
	return e
}

func colWrite(t *testing.T, p, s string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func colHandoffOf(f func()) (why string) {
	defer func() {
		if r := recover(); r != nil {
			if h, ok := r.(colHandoff); ok {
				why = h.why
				return
			}
			panic(r)
		}
	}()
	f()
	return ""
}

// ---- model keys and cards ---------------------------------------------------------

func TestColParseClaudePriceKey(t *testing.T) {
	models := colClaudeCards(colFallbackClaudeModels, 1.0)
	for id, want := range map[string]string{
		"claude-opus-4-5-20251101":      "opus_4_5",
		"claude-opus-4-1-20250805":      "opus_4_1",
		"Claude-Opus-4-6":               "opus_4_6",
		"claude-sonnet-4-5-20250929":    "sonnet_4_5",
		"claude-3-5-sonnet-20241022":    "sonnet_legacy", // legacy id, no sonnet_3_5 card
		"claude-3-7-sonnet-20250219":    "sonnet_legacy",
		"claude-3-haiku-20240307":       "haiku_3",
		"claude-3-5-haiku-20241022":     "haiku_3_5",
		"claude-haiku-4-5-20251001":     "haiku_4_5",
		"us.anthropic.claude-haiku-5-5": "haiku_5_5",
		"claude-opus-5-5":               "opus_5_5",
		"claude-opus-5":                 "opus_5",
		"claude-sonnet-5-20260630":      "sonnet_5", // a date never becomes the minor
		"claude-fable-5-1":              "fable_5_1",
		"claude-mythos-5-1":             "mythos_5_1",
		"claude-mythos-6":               "fable", // Mythos shares the Fable family card
		"mythos":                        "fable",
		"sonnet":                        "sonnet",
		"claude-sonnet-4":               "sonnet_4",
		"gpt-4o":                        "gpt-4o",
	} {
		if got, ok := colClaudePriceKey(id, models); !ok || got != want {
			t.Errorf("%s: got %q %v, want %q", id, got, ok, want)
		}
	}
	if _, ok := colClaudePriceKey("<synthetic>", models); ok {
		t.Error("<synthetic> must be None")
	}
	if got, _ := colNormalizeModelName("claude-sonnet-4-6"); got != "sonnet_legacy" {
		t.Errorf("normalize sonnet 4.6: %q", got)
	}
	if got, _ := colNormalizeModelName("claude-sonnet-5"); got != "sonnet" {
		t.Errorf("normalize sonnet 5: %q", got)
	}
	if why := colHandoffOf(func() { colNormalizeModelName("claude-Kaiku") }); why == "" {
		t.Error("Kelvin sign must hand off")
	}
}

func TestColParseCards(t *testing.T) {
	e := colTestEnv(t, nil)
	p := colLoadPrices(e)
	eq := func(name string, got *priceCard, want priceCard) {
		t.Helper()
		if !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: got %+v, want %+v", name, *got, want)
		}
	}
	eq("opus 4.5", p.card("claude-opus-4-5-20251101", "anthropic"),
		priceCard{Kind: "claude", Priced: true, Rates: colRates(5, 25, 0.5, 6.25, 10), LCThreshold: 100000})
	eq("opus 4.5 vertex-regional", p.card("claude-opus-4-5-20251101", "vertex-regional"),
		priceCard{Kind: "claude", Priced: true, Rates: colRates(5.5, 27.5, 0.55, 6.875, 11), LCThreshold: 100000})
	eq("haiku 5.5", p.card("claude-haiku-5-5", "anthropic"),
		priceCard{Kind: "claude", Priced: true, Rates: colRates(0.1, 0.5, 0.01, 0.125, 0.2),
			LC: colRates(0.5, 2.5, 0.05, 0.625, 1.0), LCThreshold: 100000})
	eq("sonnet family", p.card("sonnet", "anthropic"),
		priceCard{Kind: "claude", Priced: true, Rates: colRates(2, 10, 0.2, 2.5, 4), LCThreshold: 100000})
	eq("sonnet 4.6", p.card("claude-sonnet-4-6", "bedrock"),
		priceCard{Kind: "claude", Priced: true, Rates: colRates(3, 15, 0.3, 3.75, 6), LCThreshold: 100000})
	eq("unknown tier", p.card("claude-opus-4-1", "nope"),
		priceCard{Kind: "claude", Priced: true, Rates: colRates(15, 75, 1.5, 18.75, 30), LCThreshold: 100000})
	eq("gpt", p.card("gpt-4o", "anthropic"), priceCard{Kind: "none"})
	eq("empty", p.card("", "anthropic"), priceCard{Kind: "none"})

	// _get_model_cost, hand-computed from the same rates and operation order.
	f := func(x float64) float64 { return x }
	cost := func(model string, inp, out, cr, cc int64, c1, c5 *int64, perReq bool) float64 {
		return colGetModelCost(e, model, inp, out, cr, cc, c1, c5, perReq)
	}
	inp, out := f(150000), f(2000)
	if got, want := cost("claude-haiku-5-5", 150000, 2000, 0, 0, nil, nil, true),
		inp*f(0.5)/1e6+out*f(2.5)/1e6+f(0)*f(0.05)/1e6+f(0)*f(0.625)/1e6; got != want {
		t.Errorf("haiku 5.5 long context: %v want %v", got, want)
	}
	if got, want := cost("claude-haiku-5-5", 150000, 2000, 0, 0, nil, nil, false),
		inp*f(0.1)/1e6+out*f(0.5)/1e6+f(0)*f(0.01)/1e6+f(0)*f(0.125)/1e6; got != want {
		t.Errorf("haiku 5.5 aggregate: %v want %v", got, want)
	}
	c1, c5 := int64(600), int64(300)
	if got, want := cost("claude-opus-4-5", 1234, 567, 89012, 1000, &c1, &c5, true),
		f(1234)*f(5)/1e6+f(567)*f(25)/1e6+f(89012)*f(0.5)/1e6+(f(600)*f(10)/1e6+f(400)*f(6.25)/1e6); got != want {
		t.Errorf("opus 4.5 split: %v want %v", got, want)
	}
	if got := cost("gpt-4o", 1000, 1000, 0, 0, nil, nil, true); got != 0 {
		t.Errorf("unpriced: %v", got)
	}
}

func TestColParseBundledPrices(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	old := ptPluginRoot
	ptPluginRoot = root
	t.Cleanup(func() { ptPluginRoot = old })
	e := colTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_PRICING_AS_OF": ""})
	p := colLoadPrices(e)
	lit := colLoadPrices(colTestEnv(t, nil))
	// A regression test pins literal == bundled (tests/test_bundled_prices).
	for _, k := range []string{"opus_4_5", "sonnet", "haiku_5_5", "fable_5_1"} {
		if !reflect.DeepEqual(p["anthropic"].models[k], lit["anthropic"].models[k]) {
			t.Errorf("%s: bundled %v literal %v", k, p["anthropic"].models[k], lit["anthropic"].models[k])
		}
	}
	ptPluginRoot = ""
	if why := colHandoffOf(func() { colLoadPrices(colTestEnv(t, map[string]string{"TOKEN_OPTIMIZER_PRICING_AS_OF": ""})) }); why != "prices_no_plugin_root" {
		t.Errorf("no plugin root: %q", why)
	}
}

// ---- time zone ------------------------------------------------------------------------

func TestColParseTZTable(t *testing.T) {
	now := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	tab, end := colTZTable(time.FixedZone("X", -3*3600), now)
	start := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	if len(tab) != 1 || tab[0] != [2]int64{start, -10800} {
		t.Fatalf("fixed zone: %v", tab)
	}
	if want := (now.Unix()/86400 + 401) * 86400; end != want {
		t.Fatalf("tz_max %d want %d", end, want)
	}
	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	tab, _ = colTZTable(madrid, now)
	if tab[0] != [2]int64{start, 3600} {
		t.Fatalf("first entry %v", tab[0])
	}
	// 2015-03-29 .. 2025-10-26 (end = 2026-02-05): two changes a year.
	if len(tab) != 1+2*11 {
		t.Fatalf("%d entries", len(tab))
	}
	has := func(sec, off int64) bool {
		for _, r := range tab {
			if r == [2]int64{sec, off} {
				return true
			}
		}
		return false
	}
	if !has(time.Date(2024, 3, 31, 1, 0, 0, 0, time.UTC).Unix(), 7200) ||
		!has(time.Date(2024, 10, 27, 1, 0, 0, 0, time.UTC).Unix(), 3600) {
		t.Fatalf("2024 transitions missing: %v", tab)
	}
	c := &computeCtx{TZ: tab, TZMax: end}
	t1, _ := parseISO("2024-03-30T23:30:00Z") // 00:30 CET
	t2, _ := parseISO("2024-06-30T22:30:00Z") // 00:30 CEST
	if c.localDay(t1) != "2024-03-31" || c.localDay(t2) != "2024-07-01" {
		t.Fatalf("local days %s %s", c.localDay(t1), c.localDay(t2))
	}
}

// ---- discovery --------------------------------------------------------------------------

func TestColParseFileDiscovery(t *testing.T) {
	e := colTestEnv(t, nil)
	projects := filepath.Join(e.claudeDir, "projects")
	const u1 = "11111111-2222-3333-4444-555555555555"
	const u2 = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	a := filepath.Join(projects, "-Users-jane-projects-acme-api")
	b := filepath.Join(projects, "-Users-jane-wt")
	colWrite(t, filepath.Join(a, u1+".jsonl"), "{}\n")
	colWrite(t, filepath.Join(a, "Notes.JSONL"), "{}\n")
	colWrite(t, filepath.Join(a, "readme.txt"), "x")
	colWrite(t, filepath.Join(b, u2+".jsonl"), "{}\n")
	colWrite(t, filepath.Join(b, u1+".jsonl"), "{}\n")                      // copy of u1 in a worktree dir
	colWrite(t, filepath.Join(a, u1, "subagents", "agent-1.jsonl"), "{}\n") // own subagent
	colWrite(t, filepath.Join(a, u1, "subagents", "agent-0.jsonl"), "")     // empty: skipped
	colWrite(t, filepath.Join(b, u1, "subagents", "agent-1.jsonl"), "{}\n") // same name: seen
	colWrite(t, filepath.Join(b, u1, "subagents", "agent-2.jsonl"), "{}\n")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, p := range []string{filepath.Join(a, u1+".jsonl"), filepath.Join(a, "Notes.JSONL"),
		filepath.Join(b, u2+".jsonl"), filepath.Join(b, u1+".jsonl")} {
		mt := base.Add(time.Duration(i) * time.Hour)
		os.Chtimes(p, mt, mt)
	}
	files := colFindAllJSONL(e)
	var got []string
	for _, f := range files {
		got = append(got, filepath.Base(f.Path)+"@"+filepath.Base(filepath.Dir(f.Path)))
	}
	want := []string{u1 + ".jsonl@-Users-jane-wt", u2 + ".jsonl@-Users-jane-wt", "Notes.JSONL@-Users-jane-projects-acme-api",
		u1 + ".jsonl@-Users-jane-projects-acme-api"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("files %v\nwant %v", got, want)
	}
	if files[3].Mtime != float64(base.Unix()) || files[3].Project != "-Users-jane-projects-acme-api" {
		t.Fatalf("entry %+v", files[3])
	}
	if n := len(colFindAllJSONLDays(e, 1)); n != 0 {
		t.Fatalf("1-day window: %d files", n)
	}

	main := filepath.Join(a, u1+".jsonl")
	if cp := colSessionCopyFiles(e, main); len(cp) != 1 || cp[0] != filepath.Join(b, u1+".jsonl") {
		t.Fatalf("copies %v", cp)
	}
	subs := colSessionSubagentFiles(e, main)
	var names []string
	for _, s := range subs {
		names = append(names, filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(s))))+"/"+filepath.Base(s))
	}
	if !reflect.DeepEqual(names, []string{"-Users-jane-projects-acme-api/agent-1.jsonl", "-Users-jane-wt/agent-2.jsonl"}) {
		t.Fatalf("subagents %v", names)
	}
	if cp := colSessionCopyFiles(e, filepath.Join(a, "Notes.JSONL")); len(cp) != 0 {
		t.Fatalf("non-uuid copies %v", cp)
	}
	if colCanonicalSessionUUID(main) != u1 || colCanonicalSessionUUID(filepath.Join(a, "Notes.JSONL")) != "" {
		t.Fatal("canonical uuid")
	}
	if colSidechainPathReason(subs[0]) != "nested_path" || colSidechainPathReason(main) != "" ||
		colSidechainPathReason(filepath.Join(a, "agent-x.jsonl")) != "nested_path" {
		t.Fatal("sidechain reason")
	}
	for raw, want := range map[string]string{"-Users-jane": "home", "-Users-jane-projects-acme-api": "acme/api",
		"-Users-jane-myproject": "myproject", "": "unknown", "C--Code-app": "Code/app", "-Users-jane-": "home"} {
		if got := colCleanProjectName(raw); got != want {
			t.Errorf("clean %q: %q want %q", raw, got, want)
		}
	}
}

func TestColParseSubagentSkills(t *testing.T) {
	e := colTestEnv(t, nil)
	p := filepath.Join(t.TempDir(), "agent-1.jsonl")
	colWrite(t, p, strings.Join([]string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","input":{"skill":"pdf"}},` +
			`{"type":"tool_use","name":"Agent","input":{"subagent_type":"Explore"}},{"type":"tool_use","name":"Task","input":{}},` +
			`{"type":"tool_use","name":"TaskCreate","input":{"subagent_type":"x"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","input":{"skill":"pdf"}}]}}`,
		`{"type":"user","message":{"content":[{"type":"tool_use","name":"Skill","input":{"skill":"no"}}]}}`,
		`not json tool_use assistant`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","input":{"skill":"esc"}}]}}`,
	}, "\n"))
	skills, agents := colExtractSkillsAndAgentsFromSubagent(e, p)
	if pyDumps(skills, true, false) != `{"pdf": 2, "esc": 1}` || pyDumps(agents, true, false) != `{"Explore": 1, "unknown": 1}` {
		t.Fatalf("skills %s agents %s", pyDumps(skills, true, false), pyDumps(agents, true, false))
	}
	s, a := colExtractSkillsAndAgentsFromSubagent(e, p+".missing")
	if len(s) != 0 || len(a) != 0 {
		t.Fatal("missing file")
	}
}

func TestColParseSkillScan(t *testing.T) {
	e := colTestEnv(t, nil)
	sk := filepath.Join(e.claudeDir, "skills")
	colWrite(t, filepath.Join(sk, "briefing", "SKILL.md"), "---\r\nname: \"daily-brief\"\r\ndescription: x\r\n---\nbody")
	colWrite(t, filepath.Join(sk, "plain", "SKILL.md"), "no frontmatter")
	colWrite(t, filepath.Join(sk, "same", "SKILL.md"), "---\nname: same\n---\n")
	colWrite(t, filepath.Join(sk, "nofile", "README.md"), "x")
	ok, names, n2d := colScanSkills(e)
	if !ok || !reflect.DeepEqual(names, []string{"briefing", "plain", "same"}) ||
		!reflect.DeepEqual(n2d, map[string]string{"daily-brief": "briefing"}) {
		t.Fatalf("ok=%v names=%v n2d=%v", ok, names, n2d)
	}
	ctx := colBuildComputeCtx(e, nil)
	for name, want := range map[string]string{"daily-brief": "briefing", "plugin:plain": "plain", "x:daily-brief": "briefing"} {
		if got, ok := ctx.resolveSkill(name); !ok || got != want {
			t.Errorf("resolve %s: %q %v", name, got, ok)
		}
	}
	if _, ok := ctx.resolveSkill("clear"); ok {
		t.Error("clear is not a skill")
	}
}

// ---- topic -----------------------------------------------------------------------------

func TestColParseTopic(t *testing.T) {
	e := colTestEnv(t, nil)
	for in, want := range map[string]string{
		"Implement the following plan:\n\n# My Plan\nsteps": "My Plan",
		"  \x1b[31mred\x1b[0m text\x07  ":                   "red text",
		"\n\nfirst line\nsecond":                            "first line",
		"## ## Title ##":                                    "Title ##",
		strings.Repeat("a", 130):                            strings.Repeat("a", 117) + "...",
	} {
		if got, ok := colExtractTopic(e, in); !ok || got != want {
			t.Errorf("%q: %q %v want %q", in, got, ok, want)
		}
	}
	if _, ok := colExtractTopic(e, ""); ok {
		t.Error("empty text must be None")
	}
	if got, _ := colExtractTopic(e, "use sk-ant-abcdefghijklmnopqrstuvwxyz0123 now"); !strings.Contains(got, "[CREDENTIAL REDACTED") {
		t.Errorf("not redacted: %q", got)
	}
	rec, _ := pyJSONLoads(`{"type":"user","message":{"content":[{"type":"text","text":"<system-reminder>x</system-reminder> real ask"},` +
		`{"type":"tool_result","content":"no"},"tail"]}}`)
	if got := colTaskUserText(e, rec.(pyObj)); got != "real ask\ntail" {
		t.Errorf("task text %q", got)
	}
	cmd, _ := pyJSONLoads(`{"message":{"content":"<command-name>/help</command-name>\n<command-args></command-args>"}}`)
	if got := colTaskUserText(e, cmd.(pyObj)); got != "" {
		t.Errorf("bare /help: %q", got)
	}
	cmd2, _ := pyJSONLoads(`{"message":{"content":"<command-name>/review</command-name><command-args>pr 5</command-args>"}}`)
	if got := colTaskUserText(e, cmd2.(pyObj)); got != "/review pr 5" {
		t.Errorf("command task %q", got)
	}
}

// ---- _parse_session_jsonl ------------------------------------------------------------------

func colGetNum(t *testing.T, o pyObj, path ...string) any {
	t.Helper()
	var v any = o
	for _, k := range path {
		obj, ok := v.(pyObj)
		if !ok {
			t.Fatalf("%v: not a dict at %s", path, k)
		}
		v = ptQGet(obj, k, nil)
	}
	return v
}

func TestColParseSession(t *testing.T) {
	e := colTestEnv(t, nil)
	p := filepath.Join(e.claudeDir, "projects", "p", "11111111-2222-3333-4444-555555555555.jsonl")
	colWrite(t, p, strings.Join([]string{
		`{"type":"user","timestamp":"2026-03-01T10:00:00.000Z","version":"2.1.0","message":{"role":"user","content":"# Fix the parser\nmore"}}`,
		`{"type":"assistant","timestamp":"2026-03-01T10:00:05.000Z","requestId":"req_1","message":{"id":"msg_1","model":"claude-opus-4-5-20251101",` +
			`"usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":100,"cache_creation_input_tokens":20},` +
			`"content":[{"type":"tool_use","name":"Skill","input":{"skill":"x"}}]}}`,
		`{"type":"assistant","timestamp":"2026-03-01T10:00:06.000Z","requestId":"req_1","message":{"id":"msg_1","model":"claude-opus-4-5-20251101",` +
			`"usage":{"input_tokens":10,"output_tokens":50,"cache_read_input_tokens":100,"cache_creation_input_tokens":20},"content":[]}}`,
		`{"type":"assistant","timestamp":"2026-03-01T10:01:00.000Z","requestId":"req_2","message":{"id":"msg_2","model":"claude-opus-4-5-20251101",` +
			`"usage":{"input_tokens":8,"output_tokens":7,"iterations":[{"type":"message","input_tokens":5,"output_tokens":5},` +
			`{"type":"advisor_message","model":"claude-haiku-4-5-20251001","input_tokens":3,"output_tokens":2}]},"content":[]}}`,
	}, "\n")+"\n")
	out := colParseSession(e, p)
	if out == nil {
		t.Fatal("nil parse")
	}
	num := func(path ...string) string {
		v := colGetNum(t, out, path...)
		return pyDumps(v, true, false)
	}
	day := time.Date(2026, 3, 1, 10, 0, 6, 0, time.UTC).In(time.Local).Format("2006-01-02")
	for path, want := range map[string]string{
		"total_input_tokens":  "138", // 10+100+20 and 8 (5 executor + 3 advisor)
		"total_output_tokens": "57",
		"total_cache_read":    "100",
		"api_calls":           "2",
		"message_count":       "3",
		"topic":               `"Fix the parser"`,
		"version":             `"2.1.0"`,
		"is_sidechain":        "false",
		"skills_used":         `{"x": 1}`,
		"tool_calls":          `{"Skill": 1}`,
		"model_usage":         `{"claude-opus-4-5-20251101": 90, "claude-haiku-4-5-20251001": 5}`,
	} {
		if got := num(path); got != want {
			t.Errorf("%s: %s want %s", path, got, want)
		}
	}
	ru, _ := colGetNum(t, out, "request_usage").(pyObj)
	var keys []string
	for _, kv := range ru {
		keys = append(keys, kv.k)
	}
	if !reflect.DeepEqual(keys, []string{"req_1", "req_2", "req_2#advisor1"}) {
		t.Fatalf("request keys %v", keys)
	}
	if got := num("request_usage", "req_1", "day"); got != `"`+day+`"` {
		t.Errorf("day %s want %s", got, day)
	}
	if got := num("request_usage", "req_2#advisor1", "advisor"); got != "true" {
		t.Errorf("advisor flag %s", got)
	}
	if _, ok := ptQGet(colGetNum(t, out, "daily_usage").(pyObj), day, nil).(pyObj); !ok {
		t.Errorf("daily_usage has no %s: %s", day, num("daily_usage"))
	}
	for _, kv := range out {
		if strings.HasPrefix(kv.k, "__topic") {
			t.Errorf("%s left in the result", kv.k)
		}
	}
	if _, ok := colCtxCur.ctx.Models["claude-haiku-4-5-20251001"]; !ok {
		t.Error("the advisor model was not added after need_models")
	}

	// The aggregate helpers agree with the parse.
	agg, days := colAggregateRequestUsage(ru)
	if pyDumps(ptQGet(agg, "model_usage", nil), true, false) != num("model_usage") ||
		ptQGet(agg, "api_calls", nil) != int64(2) || len(days) != 3 {
		t.Errorf("aggregate %s", pyDumps(agg, true, false))
	}
	if pyDumps(colDailyUsageFromMerged(ru), true, false) != num("daily_usage") {
		t.Errorf("daily usage %s vs %s", pyDumps(colDailyUsageFromMerged(ru), true, false), num("daily_usage"))
	}
	avg, mx, _ := colCallGapStats(ptQGet(agg, "api_call_timestamps", nil).([]any))
	if avg != 54.0 || mx != 54.0 {
		t.Errorf("gap stats %v %v", avg, mx)
	}

	// Memoized, and each caller gets its own copy.
	pyObjSetKey(out, "topic", "changed")
	if again := colParseSession(e, p); pyDumps(ptQGet(again, "topic", nil), true, false) != `"Fix the parser"` {
		t.Error("memo returned a mutated result")
	}
}

func TestColParseSessionEdges(t *testing.T) {
	e := colTestEnv(t, nil)
	dir := filepath.Join(e.claudeDir, "projects", "p")
	empty := filepath.Join(dir, "empty.jsonl")
	colWrite(t, empty, `{"type":"summary","summary":"x"}`+"\n")
	if out := colParseSession(e, empty); out != nil {
		t.Fatalf("no conversation records must be None: %v", out)
	}
	if out := colParseSession(e, filepath.Join(dir, "missing.jsonl")); out != nil {
		t.Fatal("missing file must be None")
	}
	// The topic sits past the 16 candidates Go keeps.
	var lines []string
	for i := 0; i < 17; i++ {
		lines = append(lines, `{"type":"user","timestamp":"2026-03-01T10:00:00Z","message":{"content":"<local-command-stdout>ok</local-command-stdout>"}}`)
	}
	lines = append(lines, `{"type":"user","timestamp":"2026-03-01T10:00:01Z","message":{"content":"Real topic here"}}`)
	late := filepath.Join(dir, "late.jsonl")
	colWrite(t, late, strings.Join(lines, "\n")+"\n")
	out := colParseSession(e, late)
	if got := pyDumps(ptQGet(out, "topic", nil), true, false); got != `"Real topic here"` {
		t.Fatalf("late topic %s", got)
	}
	// A timestamp shape the port does not reproduce hands off.
	odd := filepath.Join(dir, "odd.jsonl")
	colWrite(t, odd, `{"type":"user","timestamp":"2026-03-01 10:00:00","message":{"content":"hi"}}`+"\n")
	if why := colHandoffOf(func() { colParseSession(e, odd) }); !strings.HasPrefix(why, "parse_fallback_") {
		t.Fatalf("odd timestamp: %q", why)
	}
	var n json.Number = "3"
	if colPyInt(n) != 3 || colPyInt(nil) != 0 || colPyInt(2.9) != 2 {
		t.Fatal("colPyInt")
	}
	if !colNetRequestIsEmpty(pyObj{{"n", int64(0)}, {"inp", int64(0)}}) || colNetRequestIsEmpty(pyObj{{"inp", int64(0)}}) {
		t.Fatal("net empty")
	}
}
