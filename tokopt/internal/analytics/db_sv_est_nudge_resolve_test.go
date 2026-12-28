//go:build windows

package analytics

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

type nudgeBench struct {
	t    *testing.T
	c    *dbcore.Ctx
	conn *platform.SQLDB
	dir  string
	now  time.Time
}

// newNudgeBench is an empty trends.db and a clock at 2026-12-01 10:50 UTC.
func newNudgeBench(t *testing.T) *nudgeBench {
	testkit.Isolate(t, &platform.PluginRoot)
	platform.PluginRoot = testkit.RepoDir(t)
	b := &nudgeBench{t: t, dir: t.TempDir(), now: time.Date(2026, 12, 1, 10, 50, 0, 0, time.UTC)}
	c, err := dbcore.NewCtx(func() time.Time { return b.now })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	c.SnapshotDir, c.TrendsDB = b.dir, filepath.Join(b.dir, "trends.db")
	b.c = c
	if b.conn, err = store.ColConnectTrendsErr(c.TrendsDB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.conn.Close() })
	for _, q := range []string{store.TrendsNudgeEventsSQL,
		`CREATE TABLE savings_events (id INTEGER PRIMARY KEY, timestamp TEXT, event_type TEXT, tokens_saved INTEGER, cost_saved_usd REAL, session_id TEXT, session_uuid TEXT, detail TEXT, model TEXT, unjoinable INTEGER)`,
		`CREATE TABLE compression_events (id INTEGER PRIMARY KEY, timestamp TEXT, feature TEXT, session_id TEXT, session_uuid TEXT, verified INTEGER)`,
	} {
		b.exec(q)
	}
	return b
}

func (b *nudgeBench) exec(q string, args ...any) {
	b.t.Helper()
	if _, err := b.conn.Exec(q, args...); err != nil {
		b.t.Fatal(q, err)
	}
	if err := b.conn.Commit(); err != nil {
		b.t.Fatal(err)
	}
}

// file writes a transcript and returns its path; the project is its directory.
func (b *nudgeBench) file(name string, lines ...string) string {
	p := filepath.Join(b.dir, "projects", name+".jsonl")
	testkit.WriteFile(b.t, p, strings.Join(lines, "\n")+"\n")
	return p
}

func (b *nudgeBench) nudge(id int64, session, clock, path string) {
	b.t.Helper()
	b.exec(`INSERT INTO nudge_events (id,session_uuid,kind,ts,context_tokens,transcript_path) VALUES (?,?,'compact_tip',?,300000,?)`,
		id, session, "2026-12-01T"+clock+"Z", path)
}

func (b *nudgeBench) want(id int64, status string, credited bool) {
	b.t.Helper()
	r, err := b.conn.QueryRow("SELECT status,savings_event_id,action_ts FROM nudge_events WHERE id=?", id)
	if err != nil {
		b.t.Fatal(err)
	}
	if r[0] != status || (r[1] != nil) != credited {
		b.t.Errorf("nudge %d = %v, want %s, credited %v", id, r, status, credited)
	}
}

func (b *nudgeBench) credits(want int64) {
	b.t.Helper()
	r, err := b.conn.QueryRow("SELECT count(*) FROM savings_events WHERE event_type='nudge_followed' AND tokens_saved > 0")
	if err != nil {
		b.t.Fatal(err)
	}
	if r[0] != want {
		b.t.Errorf("credits = %v, want %d", r[0], want)
	}
}

func nudgeUser(clock, text string) string {
	return `{"type":"user","timestamp":"2026-12-01T` + clock + `Z","message":{"content":"` + text + `"}}`
}

func nudgeReply(clock, id string) string {
	return `{"type":"assistant","timestamp":"2026-12-01T` + clock + `Z","message":{"id":"` + id +
		`","model":"claude-sonnet-4-5","content":[{"type":"text","text":"x"}],"usage":{"input_tokens":1000}}}`
}

// A new session starts with header lines that have no timestamp. The nudge it follows is
// credited once, for the newest of the nudges it could answer, and the header stops nothing.
func TestNudgeNewSessionWithHeaderIsCreditedOnce(t *testing.T) {
	b := newNudgeBench(t)
	old := b.file("old", nudgeUser("10:00:00", "hi"), nudgeReply("10:01:00", "a"))
	other := b.file("other", nudgeUser("10:00:30", "hi"))
	b.file("next", `{"type":"tools-used"}`, `{"type":"custom-title","title":"x"}`, "\xff\xfe", "not json",
		nudgeUser("10:10:00", "go"), nudgeReply("10:10:05", "m1"), nudgeReply("10:10:09", "m2"))
	auto := b.file(`..\elsewhere\auto`, `{"type":"system","subtype":"compact_boundary","timestamp":"2026-12-01T10:05:00Z","compactMetadata":{"trigger":"auto"}}`)
	b.nudge(1, "old", "10:00:10", old)
	b.nudge(2, "old", "10:00:50", old)
	b.nudge(3, "other", "10:00:20", other)
	b.nudge(4, "auto", "10:00:00", auto)
	dbSvEstNudgeResolve(b.c)
	b.want(1, "ignored", false)
	b.want(2, "followed", true)
	b.want(3, "ignored", false)
	b.want(4, "ignored", false)
	b.credits(1)

	// A nudge of a later run cannot claim the same new session either.
	late := b.file("late", nudgeUser("10:02:00", "hi"))
	b.nudge(5, "late", "10:01:30", late)
	dbSvEstNudgeResolve(b.c)
	b.want(5, "ignored", false)
	b.credits(1)
}

// Two nudges answered by one /clear in their session are both followed, with one credit.
func TestNudgeClearIsCreditedOnce(t *testing.T) {
	b := newNudgeBench(t)
	p := b.file("s", nudgeUser("10:00:00", "hi"), nudgeUser("10:05:00", " /clear "), nudgeReply("10:06:00", "a"))
	b.nudge(1, "s", "10:01:00", p)
	b.nudge(2, "s", "10:02:00", p)
	dbSvEstNudgeResolve(b.c)
	b.want(1, "followed", false)
	b.want(2, "followed", true)
	b.credits(1)
}

// What one transcript decided stays when a later one fails, and a pending nudge is looked at
// again only after the recheck interval.
func TestNudgeKeepsProgressAndRechecksLater(t *testing.T) {
	b := newNudgeBench(t)
	good := b.file("good", nudgeUser("10:05:00", "/clear"), nudgeReply("10:06:00", "a"))
	live := b.file("live", nudgeUser("10:49:00", "hi"))
	b.nudge(1, "live", "10:48:00", live)
	b.nudge(2, "good", "10:04:00", good)
	b.nudge(3, "dir", "10:03:00", b.dir) // a directory: cannot be read
	dbSvEstNudgeResolve(b.c)
	b.want(1, "pending", false)
	b.want(2, "followed", true)
	b.want(3, "pending", false)

	b.file("live", nudgeUser("10:49:00", "hi"), nudgeUser("10:50:30", "/clear"), nudgeReply("10:50:40", "b"))
	b.now = b.now.Add(time.Minute)
	dbSvEstNudgeResolve(b.c)
	b.want(1, "pending", false)
	b.now = b.now.Add(10 * time.Minute)
	dbSvEstNudgeResolve(b.c)
	b.want(1, "followed", true)
}

// A nudge nobody answered is closed after a day, also when its transcript was deleted.
func TestNudgeGivesUpAfterADay(t *testing.T) {
	b := newNudgeBench(t)
	quiet := b.file("quiet", nudgeUser("10:00:00", "hi"))
	b.nudge(1, "quiet", "10:00:00", quiet)
	b.nudge(2, "gone", "10:00:00", filepath.Join(b.dir, "projects", "gone.jsonl"))
	dbSvEstNudgeResolve(b.c)
	b.want(1, "pending", false)
	b.want(2, "pending", false)
	b.now = b.now.Add(24 * time.Hour)
	dbSvEstNudgeResolve(b.c)
	b.want(1, "ignored", false)
	b.want(2, "ignored", false)
	b.credits(0)
}
