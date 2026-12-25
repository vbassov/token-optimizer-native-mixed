package keepwarm

// The keep-warm path spends the user's tokens. These tests pin the guards in
// front of the spend: the kill switches, the consent and latch gates, the
// per-pause / per-session / per-day caps and the accounting checks. None of
// them reaches kwFireHeadless (which would start the claude binary): every
// case stops at a decision.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

// snKw is a keep-warm context over a temp snapshot dir with a hermetic
// environment (the lookup only knows what the test sets).
type snKw struct {
	dk   *DkModCtx
	e    *store.ColEnv
	snap string
	env  map[string]string
}

func newSnKw(t *testing.T, env map[string]string) *snKw {
	t.Helper()
	_, claudeDir := testkit.Isolate(t, &platform.PluginRoot)
	snap := filepath.Join(t.TempDir(), "snap")
	if err := os.MkdirAll(snap, 0o755); err != nil {
		t.Fatal(err)
	}
	k := &snKw{snap: snap, env: map[string]string{
		"TOKEN_OPTIMIZER_SNAPSHOT_DIR": snap,
		// a prices file that does not exist: the built-in rate literals apply
		"TOKEN_OPTIMIZER_PRICES_FILE": filepath.Join(snap, "no-such-prices.json"),
	}}
	for key, v := range env {
		k.env[key] = v
	}
	q := &platform.Env{
		ClaudeDir: claudeDir,
		Now:       time.Now(),
		Lookup: func(key string) (string, bool) {
			v, ok := k.env[key]
			return v, ok
		},
	}
	k.e = &store.ColEnv{Env: q, Home: filepath.Dir(claudeDir), SnapDir: snap, TrendsPath: filepath.Join(snap, "trends.db")}
	k.dk = &DkModCtx{E: k.e, Snap: snap}
	return k
}

func (k *snKw) config(t *testing.T, doc string) {
	t.Helper()
	testkit.WriteFile(t, filepath.Join(k.snap, "config", "config.json"), doc)
}

// trendsDB creates the one table the verified-spend summary reads.
func (k *snKw) trendsDB(t *testing.T) {
	t.Helper()
	db, err := platform.SQLConnect(k.e.TrendsPath, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("CREATE TABLE savings_events (event_type TEXT, pause_key TEXT)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
}

func (k *snKw) history(t *testing.T, builtAt float64) {
	t.Helper()
	doc := map[string]any{"built_at": builtAt, "buckets": map[string]any{
		"3300":  map[string]any{"at_risk": 100, "returned": 90},
		"6900":  map[string]any{"at_risk": 100, "returned": 90},
		"10500": map[string]any{"at_risk": 100, "returned": 90},
	}}
	b, _ := json.Marshal(doc)
	testkit.WriteFile(t, filepath.Join(k.snap, "keepwarm_return_history.json"), string(b))
}

// ledger writes rows to the keep-warm ledger.
func (k *snKw) ledger(t *testing.T, rows ...map[string]any) {
	t.Helper()
	var sb strings.Builder
	for _, r := range rows {
		b, _ := json.Marshal(r)
		sb.Write(b)
		sb.WriteString("\n")
	}
	testkit.WriteFile(t, k.dk.LedgerPath(), sb.String())
}

func snAutoWarm(sid, id string, ts float64) map[string]any {
	return map[string]any{"source": "keepwarm-headless", "action": "warm", "auto": true, "status": "ok",
		"session_id": sid, "action_id": id, "ts": ts, "proof": true}
}

func TestSnKwKillSwitchesAndGates(t *testing.T) {
	cases := []struct {
		name   string
		env    map[string]string
		config string
		latch  string
		want   string
	}{
		{"no answer is a no", nil, "", "", "settings-disabled"},
		{"asked and not answered", nil, `{"keepwarm_consent": "asked"}`, "", "settings-disabled"},
		{"auto setting on", nil, `{"keepwarm_auto": true}`, "", ""},
		{"ping process marker", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM_PING": "1"}, "", "", "ping-process"},
		{"master switch 0", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM": "0"}, "", "", "kill-switch"},
		{"master switch off", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM": " OFF "}, "", "", "kill-switch"},
		{"master switch false", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM": "false"}, "", "", "kill-switch"},
		{"master switch no", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM": "no"}, "", "", "kill-switch"},
		{"disable var", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM_DISABLE": "yes"}, "", "", "kill-switch"},
		{"disable var 1", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM_DISABLE": "1"}, "", "", "kill-switch"},
		{"old llm ping switch", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM_ALLOW_LLM_PING": "0"}, "", "", "kill-switch"},
		{"headless env off", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM_HEADLESS": "off"}, "", "", "settings-disabled"},
		{"auto setting false", nil, `{"keepwarm_auto": false}`, "", "settings-disabled"},
		{"consent declined by v5 flag", nil, `{"v5_keepwarm": false}`, "", "consent-declined"},
		{"consent declined by word", nil, `{"keepwarm_consent": "declined"}`, "", "consent-declined"},
		{"consent enabled", nil, `{"v5_keepwarm": true}`, "", ""},
		{"proof failed latch", nil, `{"keepwarm_auto": true}`, "failed headless-abc", "headless-proof"},
		{"fresh pending latch", nil, `{"keepwarm_auto": true}`, "pending headless-abc 1234", "headless-busy"},
		{"switch beats consent", map[string]string{"TOKEN_OPTIMIZER_KEEPWARM": "0"}, `{"v5_keepwarm": true, "keepwarm_auto": true}`, "", "kill-switch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			k := newSnKw(t, tc.env)
			if tc.config != "" {
				k.config(t, tc.config)
			}
			if tc.latch != "" {
				testkit.WriteFile(t, k.dk.KwLatchPath(), tc.latch)
				// The file system can stamp the write a few ms after time.Now()
				// reads; a negative age is not "fresh". Age it by 5 s.
				at := time.Now().Add(-5 * time.Second)
				if err := os.Chtimes(k.dk.KwLatchPath(), at, at); err != nil {
					t.Fatal(err)
				}
			}
			if got := k.dk.KwHeadlessDisabled(); got != tc.want {
				t.Errorf("kwHeadlessDisabled = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSnKwForegroundNeedsTheSetting(t *testing.T) {
	// the non-headless decision (the desktop mod's timer) is off until the
	// user turned keepwarm_auto on, and a kill switch still wins
	k := newSnKw(t, nil)
	if k.dk.KwEnabled() {
		t.Error("enabled without the setting")
	}
	k.config(t, `{"keepwarm_auto": true}`)
	if !k.dk.KwEnabled() {
		t.Error("not enabled with the setting")
	}
	k.env["TOKEN_OPTIMIZER_KEEPWARM"] = "0"
	if k.dk.KwEnabled() {
		t.Error("kill switch ignored")
	}
	in := DkKwIn{Sid: "s1", Ctx: int64(500000), Idle: 3300, Model: "claude-sonnet-4-5", Lifetime: DkKwLifetime,
		Five: 10.0, Week: 10.0, Now: platform.Now(), HaveRows: true}
	if d := k.dk.KwDecide(in); DkKwGet(d, "action") != "stop" || DkKwGet(d, "reason") != "off" {
		t.Errorf("decision with the kill switch: %s", pyx.Dumps(d, true, true))
	}
	in.Headless = true
	if d := k.dk.KwDecide(in); DkKwGet(d, "action") != "stop" || DkKwGet(d, "reason") != "kill-switch" {
		t.Errorf("headless decision with the kill switch: %s", pyx.Dumps(d, true, true))
	}
}

func TestSnKwCapCounts(t *testing.T) {
	now := 1_000_000.0
	pauseStart := now - 3300
	row := func(sid, id string, ts float64) pyx.Dict {
		o := testkit.Parse(t, mustJSON(snAutoWarm(sid, id, ts)))
		return o
	}
	left := func(rows []pyx.Dict) (pause, session, day int64) {
		c := DkKwCapCounts(rows, "s1", pauseStart, now)
		return c[0].V.(int64), c[1].V.(int64), c[2].V.(int64)
	}
	if MaxP, MaxS, MaxD := int64(DkKwMaxPause), int64(DkKwMaxSessionDay), int64(DkKwMaxDay); MaxP != 2 || MaxS != 4 || MaxD != 8 {
		t.Fatalf("caps changed: %d %d %d (update this test only on purpose)", MaxP, MaxS, MaxD)
	}

	if p, s, d := left(nil); p != 2 || s != 4 || d != 8 {
		t.Errorf("no rows: %d %d %d", p, s, d)
	}
	// two attempts in this pause: pause cap used up, session and day count them too
	rows := []pyx.Dict{row("s1", "a", now-3000), row("s1", "b", now-2000)}
	if p, s, d := left(rows); p != 0 || s != 2 || d != 6 {
		t.Errorf("two in the pause: %d %d %d", p, s, d)
	}
	// a firing row and its ok row are one attempt
	fire := testkit.Parse(t, mustJSON(map[string]any{"source": "keepwarm-headless", "action": "warm", "auto": true,
		"status": "firing", "session_id": "s1", "action_id": "a", "ts": now - 3000}))
	if p, _, _ := left([]pyx.Dict{fire, row("s1", "a", now-2990)}); p != 1 {
		t.Errorf("firing+ok counted twice: pause_left %d", p)
	}
	// a cancelled attempt is free
	cancel := testkit.Parse(t, mustJSON(map[string]any{"source": "keepwarm-headless", "action": "warm", "auto": true,
		"status": "cancelled", "session_id": "s1", "action_id": "a", "ts": now - 2999}))
	if p, _, d := left([]pyx.Dict{row("s1", "a", now-3000), cancel}); p != 2 || d != 8 {
		t.Errorf("cancelled attempt counted: %d %d", p, d)
	}
	// four earlier attempts of the session (before this pause): session cap used up, pause not
	var earlier []pyx.Dict
	for i := 0; i < 4; i++ {
		earlier = append(earlier, row("s1", fmt.Sprint("e", i), now-5000-float64(i)))
	}
	if p, s, d := left(earlier); p != 2 || s != 0 || d != 4 {
		t.Errorf("four earlier: %d %d %d", p, s, d)
	}
	// eight attempts by other sessions: day cap used up
	var others []pyx.Dict
	for i := 0; i < 8; i++ {
		others = append(others, row(fmt.Sprint("o", i), fmt.Sprint("o", i), now-4000))
	}
	if p, s, d := left(others); p != 2 || s != 4 || d != 0 {
		t.Errorf("eight others: %d %d %d", p, s, d)
	}
	// older than a day does not count; other sources and manual warms do not count
	old := row("s1", "old", now-90000)
	manual := testkit.Parse(t, mustJSON(map[string]any{"source": "claude-code-mod", "action": "warm", "auto": false,
		"status": "ok", "session_id": "s1", "action_id": "m", "ts": now - 100}))
	if p, s, d := left([]pyx.Dict{old, manual}); p != 2 || s != 4 || d != 8 {
		t.Errorf("old and manual rows counted: %d %d %d", p, s, d)
	}
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// A decision that is allowed to ping, then the same one with each guard
// tripped. The first case is the control: without it the "stop" cases would
// prove nothing.
func TestSnKwDecideSpendGuards(t *testing.T) {
	now := platform.Now()
	newCtx := func(t *testing.T) *snKw {
		k := newSnKw(t, nil)
		k.config(t, `{"keepwarm_auto": true}`)
		k.trendsDB(t)
		k.history(t, now-100)
		return k
	}
	base := func() DkKwIn {
		return DkKwIn{Sid: "s1", Ctx: int64(500000), Idle: 3300, Model: "claude-sonnet-4-5", Lifetime: DkKwLifetime,
			Five: 10.0, Week: 10.0, Now: now, Headless: true, HaveRows: true}
	}
	type tc struct {
		name  string
		setup func(k *snKw, t *testing.T, in *DkKwIn)
		want  string // reason; "due" means ping
	}
	cases := []tc{
		{"control: everything in order", nil, "due"},
		{"pause cap reached", func(k *snKw, t *testing.T, in *DkKwIn) {
			in.Rows = []pyx.Dict{testkit.Parse(t, mustJSON(snAutoWarm("s1", "a", now-3000))), testkit.Parse(t, mustJSON(snAutoWarm("s1", "b", now-2000)))}
		}, "cap-pause"},
		{"session cap reached", func(k *snKw, t *testing.T, in *DkKwIn) {
			for i := 0; i < 4; i++ {
				in.Rows = append(in.Rows, testkit.Parse(t, mustJSON(snAutoWarm("s1", fmt.Sprint("e", i), now-6000-float64(i)))))
			}
		}, "cap-session"},
		{"day cap reached", func(k *snKw, t *testing.T, in *DkKwIn) {
			for i := 0; i < 8; i++ {
				in.Rows = append(in.Rows, testkit.Parse(t, mustJSON(snAutoWarm(fmt.Sprint("o", i), fmt.Sprint("o", i), now-6000))))
			}
		}, "cap-day"},
		{"a failed proof today", func(k *snKw, t *testing.T, in *DkKwIn) {
			r := snAutoWarm("s1", "bad", now-7000)
			r["proof"] = false
			in.Rows = []pyx.Dict{testkit.Parse(t, mustJSON(r))}
		}, "failed-proof"},
		{"ledger row from the future", func(k *snKw, t *testing.T, in *DkKwIn) {
			in.Rows = []pyx.Dict{testkit.Parse(t, mustJSON(snAutoWarm("s1", "f", now+500)))}
		}, "accounting-unavailable"},
		{"five hour limit", func(k *snKw, t *testing.T, in *DkKwIn) { in.Five = 80.0 }, "limits"},
		{"weekly limit", func(k *snKw, t *testing.T, in *DkKwIn) { in.Week = 90.0 }, "limits"},
		{"meters nonsense", func(k *snKw, t *testing.T, in *DkKwIn) { in.Five = -1.0 }, "meters-unknown"},
		{"meters missing on a subscription", func(k *snKw, t *testing.T, in *DkKwIn) { in.Five, in.Week = nil, nil }, "meters-unknown"},
		{"small context", func(k *snKw, t *testing.T, in *DkKwIn) { in.Ctx = int64(99_999) }, "small"},
		{"five minute cache", func(k *snKw, t *testing.T, in *DkKwIn) { in.Lifetime = 300 }, "lifetime"},
		{"unpriced model", func(k *snKw, t *testing.T, in *DkKwIn) { in.Model = "some-unknown-model" }, "unpriced"},
		{"no return history", func(k *snKw, t *testing.T, in *DkKwIn) {
			if err := os.Remove(filepath.Join(k.snap, "keepwarm_return_history.json")); err != nil {
				t.Fatal(err)
			}
		}, "no-history"},
		{"stale return history", func(k *snKw, t *testing.T, in *DkKwIn) { k.history(t, now-8*86400) }, "no-history"},
		{"too little history", func(k *snKw, t *testing.T, in *DkKwIn) {
			testkit.WriteFile(t, filepath.Join(k.snap, "keepwarm_return_history.json"),
				mustJSON(map[string]any{"built_at": now - 10, "buckets": map[string]any{"3300": map[string]any{"at_risk": 19, "returned": 19}}}))
		}, "no-history"},
		{"return chance too low to pay off", func(k *snKw, t *testing.T, in *DkKwIn) {
			testkit.WriteFile(t, filepath.Join(k.snap, "keepwarm_return_history.json"),
				mustJSON(map[string]any{"built_at": now - 10, "buckets": map[string]any{"3300": map[string]any{"at_risk": 1000, "returned": 1}}}))
		}, "not-worth-it"},
		{"tripwire off", func(k *snKw, t *testing.T, in *DkKwIn) {
			testkit.WriteFile(t, filepath.Join(k.snap, "keepwarm_tripwire.json"), `{"mode": "off", "strikes": 0}`)
		}, "tripwire"},
		{"tripwire file damaged", func(k *snKw, t *testing.T, in *DkKwIn) {
			testkit.WriteFile(t, filepath.Join(k.snap, "keepwarm_tripwire.json"), `{nope`)
		}, "tripwire"},
		{"no trends database", func(k *snKw, t *testing.T, in *DkKwIn) {
			if err := os.Remove(k.e.TrendsPath); err != nil {
				t.Fatal(err)
			}
			for _, ext := range []string{"-wal", "-shm"} {
				_ = os.Remove(k.e.TrendsPath + ext)
			}
		}, "error"},
		{"proof latch", func(k *snKw, t *testing.T, in *DkKwIn) {
			testkit.WriteFile(t, k.dk.KwLatchPath(), "failed headless-x")
		}, "headless-proof"},
		{"kill switch", func(k *snKw, t *testing.T, in *DkKwIn) { k.env["TOKEN_OPTIMIZER_KEEPWARM"] = "0" }, "kill-switch"},
		{"consent declined", func(k *snKw, t *testing.T, in *DkKwIn) {
			k.config(t, `{"keepwarm_auto": true, "v5_keepwarm": false}`)
		}, "consent-declined"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			k := newCtx(t)
			in := base()
			if c.setup != nil {
				c.setup(k, t, &in)
			}
			d := k.dk.KwDecide(in)
			action, reason := DkKwGet(d, "action"), DkKwGet(d, "reason")
			if c.want == "due" {
				if action != "ping" || reason != "due" {
					t.Fatalf("control did not ping: %s", pyx.Dumps(d, true, true))
				}
				return
			}
			if action != "stop" || reason != c.want {
				t.Errorf("decision %s/%v, want stop/%s", action, reason, c.want)
			}
		})
	}
}

// What the decision allows before the ping is also bounded in time: too early
// and too late never ping.
func TestSnKwHeadlessDecisionTimingWindow(t *testing.T) {
	k := newSnKw(t, nil)
	now := 2_000_000.0
	rec := func(sinceTurn float64) pyx.Dict {
		return testkit.Parse(t, mustJSON(map[string]any{"session_id": "s1", "last_turn_ts": now - sinceTurn,
			"prefix_proxy": 500000, "model": "claude-sonnet-4-5", "ttl_kind": "1h"}))
	}
	cases := []struct {
		since  float64
		reason string
	}{
		{100, "not-due"},
		{3299, "not-due"},
		{3585, "cache-expired"},
		{9000, "cache-expired"},
	}
	for _, tc := range cases {
		d := k.dk.KwHeadlessDecision(rec(tc.since), now, 10.0, 10.0, nil)
		if DkKwGet(d, "action") != "stop" || DkKwGet(d, "reason") != tc.reason {
			t.Errorf("%.0fs after the turn: %s, want stop/%s", tc.since, pyx.Dumps(d, true, true), tc.reason)
		}
	}
	// a proven ping resets the clock: 100 s after it nothing is due although the turn is old
	ping := testkit.Parse(t, mustJSON(map[string]any{"session_id": "s1", "action": "warm", "status": "ok", "proof": true, "ts": now - 100}))
	if d := k.dk.KwHeadlessDecision(rec(3400), now, 10.0, 10.0, []pyx.Dict{ping}); DkKwGet(d, "reason") != "not-due" {
		t.Errorf("after a proven ping: %s", pyx.Dumps(d, true, true))
	}
	// 5 minute caches are never warmed
	short := testkit.Parse(t, mustJSON(map[string]any{"session_id": "s1", "last_turn_ts": now - 3400,
		"prefix_proxy": 500000, "model": "claude-sonnet-4-5", "ttl_kind": "5m"}))
	if d := k.dk.KwHeadlessDecision(short, now, 10.0, 10.0, nil); DkKwGet(d, "action") != "stop" {
		t.Errorf("5m cache pinged: %s", pyx.Dumps(d, true, true))
	}
}

// The scheduled tick with a closed gate pings nothing and writes no ledger row.
func TestSnKwTickDisabledSpendsNothing(t *testing.T) {
	k := newSnKw(t, map[string]string{"TOKEN_OPTIMIZER_KEEPWARM": "0"})
	// an armed session that would be eligible if the gate were open
	testkit.WriteFile(t, k.dk.SidecarPath(), mustJSON(map[string]any{"session_id": "s1", "state": "armed", "ts": platform.Now() - 3300,
		"last_turn_ts": platform.Now() - 3300, "model": "claude-sonnet-4-5", "prefix_proxy": 500000, "ttl_kind": "1h",
		"transcript_path": filepath.Join(t.TempDir(), "t.jsonl"), "pings_fired": []any{}})+"\n")

	c := &settings.SsCtx{Home: k.e.ClaudeDir, Snap: k.snap, Env: k.e.Env}
	x := &McScEnv{C: c, E: k.e, Dk: k.dk}

	var code int
	testkit.Capture(t, func() { code = McKwTickMain(x, []string{"--quiet"}) })
	if code != 0 {
		t.Fatalf("tick exit %d (why: %s)", code, pyx.Why())
	}
	if _, ok := testkit.ReadFile(t, k.dk.LedgerPath()); ok {
		t.Error("a ledger row was written with the gate closed")
	}
	if _, err := os.Stat(k.dk.KwLatchPath()); !os.IsNotExist(err) {
		t.Error("a ping latch was published with the gate closed")
	}
	logText, _ := testkit.ReadFile(t, filepath.Join(k.snap, McKwtLogName))
	if !strings.Contains(logText, `"allowed": false`) || !strings.Contains(logText, `"reason": "kill-switch"`) ||
		!strings.Contains(logText, `"fired": 0`) {
		t.Errorf("tick log: %q", logText)
	}
	if stamp, ok := testkit.ReadFile(t, filepath.Join(k.snap, McKwtStampName)); !ok || !strings.Contains(stamp, `"allowed": false`) {
		t.Errorf("tick stamp: %q", stamp)
	}

	// the dry run says the same and writes nothing but the lock
	c.Out.Reset()
	if code := McKwTickMain(x, []string{"--dry-run"}); code != 0 {
		t.Fatalf("dry run exit %d", code)
	}
	if out := c.Out.String(); !strings.Contains(out, `"allowed": false`) || !strings.Contains(out, `"fired": 0`) {
		t.Errorf("dry run output: %q", out)
	}
	if _, ok := testkit.ReadFile(t, k.dk.LedgerPath()); ok {
		t.Error("dry run wrote a ledger row")
	}
}

func TestSnKwTickLogRotationKeepsTheNewestHalf(t *testing.T) {
	k := newSnKw(t, nil)
	x := &McScEnv{C: &settings.SsCtx{Snap: k.snap}, E: k.e, Dk: k.dk}
	kt := &McKwt{X: x, Dk: k.dk, Snap: k.snap}
	path := filepath.Join(k.snap, McKwtLogName)

	// under the limit: untouched
	small := strings.Repeat("{\"n\": 1}\n", 10)
	testkit.WriteFile(t, path, small)
	kt.RotateLog()
	if got, _ := testkit.ReadFile(t, path); got != small {
		t.Error("a small log was rotated")
	}

	// over the limit: keeps the tail from a line start
	var sb strings.Builder
	for i := 0; sb.Len() <= McKwtLogMaxBytes+100; i++ {
		fmt.Fprintf(&sb, "{\"line\": %08d, \"pad\": \"%s\"}\n", i, strings.Repeat("x", 50))
	}
	full := sb.String()
	testkit.WriteFile(t, path, full)
	kt.RotateLog()
	got, _ := testkit.ReadFile(t, path)
	if len(got) > McKwtLogMaxBytes/2 || len(got) < McKwtLogMaxBytes/2-200 {
		t.Errorf("rotated size %d, want about %d", len(got), McKwtLogMaxBytes/2)
	}
	if !strings.HasSuffix(full, got) || !strings.HasPrefix(got, "{\"line\": ") {
		t.Error("rotation did not keep the newest complete lines")
	}
}
