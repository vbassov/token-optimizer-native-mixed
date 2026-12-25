//go:build windows

package report

import (
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

const surfacesSession = "11111111-2222-3333-4444-555555555555"

// surfacesFixture is one session two days old with one logged saving and one note of the
// plugin in its transcript, plus the savings figures an older version left behind.
func surfacesFixture(t *testing.T, savedTokens int64, savedUSD float64, noteBytes int) {
	t.Helper()
	_, claude := testkit.Isolate(t, &platform.PluginRoot)
	platform.PluginRoot = testkit.RepoDir(t)
	t.Cleanup(transcript.CloseComputeCache) // or the temp dir cannot be removed
	c := surfacesCtx(t)
	at := time.Now().Add(-48 * time.Hour)
	day, stamp := at.Format("2006-01-02"), at.Format("2006-01-02T15:04:05")

	line := func(v pyx.Dict) string { return pyx.Dumps(v, false, false) + "\n" }
	zulu := at.UTC().Format("2006-01-02T15:04:05.000Z")
	reply := func(id string) string {
		return line(pyx.Dict{{K: "type", V: "assistant"}, {K: "timestamp", V: zulu}, {K: "requestId", V: id},
			{K: "message", V: pyx.Dict{{K: "id", V: "m" + id}, {K: "model", V: "claude-opus-4-6"}, {K: "usage", V: pyx.Dict{
				{K: "input_tokens", V: int64(1000)}, {K: "output_tokens", V: int64(10)}}}}}})
	}
	path := filepath.Join(claude, "projects", "C--x", surfacesSession+".jsonl")
	testkit.WriteFile(t, path, line(pyx.Dict{{K: "type", V: "attachment"}, {K: "timestamp", V: zulu}, {K: "attachment", V: pyx.Dict{
		{K: "type", V: "hook_success"}, {K: "hookEvent", V: "SessionStart"},
		{K: "content", V: "[Token Optimizer] " + strings.Repeat("note ", noteBytes/5)}}}})+reply("r1")+reply("r2"))

	analytics.DbCountedInitDB(c)
	db, err := platform.SQLConnect(c.TrendsDB, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	usage := `{"` + day + `": {"claude-opus-4-6": {"fresh_input": 2000, "cache_read": 0, "cache_create": 0, "output": 20}}}`
	exec(`INSERT INTO session_log (jsonl_path, date, project, input_tokens, output_tokens, message_count, api_calls,
		session_uuid, daily_usage_json, collected_at) VALUES (?, ?, 'x', 2000, 20, 2, 2, ?, ?, ?)`, path, day, surfacesSession, usage, stamp)
	exec(`INSERT INTO savings_events (timestamp, event_type, tokens_saved, cost_saved_usd, session_id, session_uuid, model)
		VALUES (?, 'tool_archive', ?, ?, ?, ?, 'claude-opus-4-6')`, stamp, savedTokens, savedUSD, surfacesSession, surfacesSession)

	// What an older version stored: a gross balance.
	exec(`CREATE TABLE IF NOT EXISTS overall_day_close (day TEXT PRIMARY KEY, usd REAL NOT NULL, since TEXT NOT NULL,
		pricing_version TEXT, held_since TEXT, estimated_usd REAL, last_30d_usd REAL)`)
	exec("INSERT INTO overall_day_close (day, usd, since, pricing_version) VALUES (?, 9999, ?, '9')", day, day)
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
}

func surfacesCtx(t *testing.T) *dbcore.Ctx {
	t.Helper()
	c, err := dbcore.NewCtx(time.Now)
	if err != nil {
		t.Fatal(err)
	}
	c.PluginRoot = platform.PluginRoot
	t.Cleanup(c.Close)
	return c
}

func surfacesUnit(t *testing.T, c *dbcore.Ctx, id string) pyx.Dict {
	t.Helper()
	res, err := c.Result(id)
	if err != nil {
		t.Fatalf("%s: %v", id, err)
	}
	return res.(pyx.Dict)
}

func surfacesAt(t *testing.T, v any, keys ...string) any {
	t.Helper()
	for _, k := range keys {
		d, ok := v.(pyx.Dict)
		if !ok {
			t.Fatalf("%v: no dict at %q", keys, k)
		}
		v = pyx.DictGetOr(d, k, nil)
	}
	return v
}

// One database, one total: the dashboard, the status bar and the savings report show the same
// figure, net of the plugin's own notes, whether it is a saving or a loss, and nothing
// an older version stored.
func TestEverySurfaceShowsTheSameNetTotal(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tokens int64
		usd    float64
		note   int
		loss   bool
	}{
		{"saving", 4_000_000, 20, 400_000, false},
		{"loss", 1_000, 0.005, 4_000_000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			surfacesFixture(t, tc.tokens, tc.usd, tc.note)

			// Before any refresh the old balance is not shown.
			if v := analytics.DbSvCloseHeadline(surfacesCtx(t), true); v != nil {
				t.Errorf("the gross balance is still shown: %v", v)
			}

			page := surfacesCtx(t)
			closes := surfacesUnit(t, page, "savings-closes")
			story := surfacesUnit(t, page, "savings-story")
			report := rpSvSummary(surfacesCtx(t), 30)
			bar := analytics.DbSbarPayload(surfacesCtx(t), surfacesSession, nil, true, false)

			usd := func(v any) float64 {
				t.Helper()
				n, ok := pyx.NumOf(v)
				if !ok {
					t.Fatalf("not an amount: %v", v)
				}
				return n.Float()
			}
			same := func(what string, got, want float64) {
				t.Helper()
				if math.Abs(got-want) > 0.005 {
					t.Errorf("%s = %.4f, the dashboard shows %.4f", what, got, want)
				}
			}
			month := usd(surfacesAt(t, story, "savings.savings_headline", "usd_30d"))
			if (month < 0) != tc.loss || month == 0 {
				t.Errorf("30-day total = %.4f, loss = %v wanted", month, tc.loss)
			}
			action := surfacesAt(t, report, "action_savings").(pyx.Dict)
			if gross := usd(surfacesAt(t, action, "logged_usd")); month > gross-0.01 {
				t.Errorf("total %.4f does not subtract the notes from %.4f", month, gross)
			}
			same("status bar, 30 days", usd(surfacesAt(t, bar, "savings", "savings_headline", "usd_30d")), month)
			same("report, 30 days", analytics.DbSvStoryPeriodUSD(report, action), month)

			since := usd(surfacesAt(t, closes, "savings.overall_headline", "usd"))
			same("since install (one session, all of it in the window)", since, month)
			same("status bar, since install", usd(surfacesAt(t, bar, "counted_headline", "usd")), since)
			same("report, since install", usd(surfacesAt(t, report, "overall_headline", "usd")), since)

			tokens := surfacesAt(t, story, "savings.token_headline", "total_tokens")
			if got := surfacesAt(t, report, "token_headline", "total_tokens"); got != tokens {
				t.Errorf("report tokens = %v, the dashboard has %v", got, tokens)
			}
			if got := surfacesAt(t, bar, "savings", "total_30d_tokens"); got != tokens {
				t.Errorf("status bar tokens = %v, the dashboard has %v", got, tokens)
			}

			text := rpSvText(surfacesCtx(t), report, 30, "")
			long := surfacesAt(t, closes, "savings.overall_headline", "display", "long").(string)
			if !strings.HasPrefix(text, long) || strings.Contains(long, "net cost") != tc.loss {
				t.Errorf("headline %q, report starts %q", long, strings.SplitN(text, "\n", 2)[0])
			}
			if !strings.Contains(text, "Token Optimizer's own notes: -$") || strings.Contains(text, "ALL IN: ~-$") != tc.loss {
				t.Errorf("the report hides its own cost or the loss:\n%s", text)
			}
		})
	}
}

// Another refresh of the same database changes no figure and books no second correction.
func TestTheNetRestatementHappensOnce(t *testing.T) {
	surfacesFixture(t, 4_000_000, 20, 400_000)
	var usd [2]any
	for i := range usd {
		closes := surfacesUnit(t, surfacesCtx(t), "savings-closes")
		usd[i] = surfacesAt(t, closes, "savings.overall_headline", "usd")
	}
	if usd[0] != usd[1] {
		t.Errorf("since install moved from %v to %v", usd[0], usd[1])
	}
	db, ok := platform.SQLConnectRO(surfacesCtx(t).TrendsDB, time.Second)
	if !ok {
		t.Fatal("no database")
	}
	defer db.Close()
	rows, err := db.Query("SELECT from_usd, reason_code FROM overall_corrections")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0][0] != 9999.0 || rows[0][1] != "net_of_notes" {
		t.Errorf("corrections = %v, want the one restatement", rows)
	}
}
