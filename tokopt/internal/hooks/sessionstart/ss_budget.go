package sessionstart

// ss_budget.go: the "setup-budget observation" subcommand of the SessionStart
// runner (hooks/sessionstart_runner.py _observe_setup_budget):
// setup_budget_monitor.observe_hook(hook_input, measure.TRENDS_DB)
// (skills/token-optimizer/scripts/_measure/setup_budget_monitor.py 18-94) with
// structural_ledger.encode_project (_measure/structural_ledger.py 59).
//
// One row per SessionStart in trends.db's setup_budget_observations: the
// session, the encoded project, the transcript path, the
// SLASH_COMMAND_TOOL_CHAR_BUDGET value (int or NULL) and the UTC time. A
// missing trends.db is never created.

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() { ssStepObserveBudget = ssObserveBudget }

// ssObserveBudget is observe_hook(hook_input, TRENDS_DB) (its return value is
// not used by the runner).
func ssObserveBudget(c *settings.SsCtx) {
	e := c.Env
	remote, _ := e.Getenv("CLAUDE_CODE_REMOTE")
	switch strings.ToLower(remote) {
	case "1", "true", "yes", "on":
		return
	}
	cwd, ok1 := c.In["cwd"].(string)
	transcript, ok2 := c.In["transcript_path"].(string)
	if !ok1 || !ssPyIsAbs(cwd) || !ok2 || !ssPyIsAbs(transcript) {
		return
	}
	dbPath, ok := e.TrendsDB()
	if !ok {
		pyx.PtQFail("trends.db path this port cannot resolve")
	}
	if !platform.IsFileFollow(dbPath) {
		return
	}
	observedAt := quality.PtQUTCISO(time.Now())
	ssBudgetRecord(e, dbPath, c.In["session_id"], ssEncodeProject(cwd), transcript, observedAt)
}

// ssPyIsAbs is os.path.isabs on Windows for the shapes every Python version
// agrees on: "X:\..." / "X:/..." is absolute, a path with no leading
// separator is not, a UNC / device path ("\\...") is. A single leading
// separator (rooted, no drive) is refused: 3.13 changed that answer.
func ssPyIsAbs(s string) bool {
	var r [3]rune
	n := 0
	for _, c := range s {
		if n == 3 {
			break
		}
		if c == '/' {
			c = '\\'
		}
		r[n] = c
		n++
	}
	if n >= 2 && r[0] == '\\' && r[1] == '\\' {
		return true // UNC / device path: absolute in 3.12 and 3.13 alike
	}
	// A rooted path without a drive is not absolute (CPython 3.13+).
	return n == 3 && r[1] == ':' && r[2] == '\\'
}

// ssEncodeProject is structural_ledger.encode_project: every code point
// outside [A-Za-z0-9] becomes "-".
func ssEncodeProject(p string) string {
	var b strings.Builder
	for _, r := range p {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	return b.String()
}

// ssBudgetValue is record's budget: int(value) for a str, None when unset,
// unparseable or negative.
func ssBudgetValue(e *platform.Env) any {
	raw, set := e.Getenv("SLASH_COMMAND_TOOL_CHAR_BUDGET")
	if !set {
		return nil
	}
	n, valid, sure := pyx.IntStr(raw)
	// !sure: non-ASCII digits, or an int past int64. A damaged value is no budget.
	if !valid || !sure || n < 0 {
		return nil
	}
	return n
}

// ssBudgetRecord is record(conn, ...) inside sqlite3.connect(db, timeout=0.05);
// every sqlite3.Error is swallowed (the with block rolls back).
func ssBudgetRecord(e *platform.Env, dbPath string, sidAny any, project, transcript, observedAt string) {
	sid, isStr := sidAny.(string)
	if !isStr || sid == "" || project == "" || transcript == "" {
		return
	}
	if pyx.RuneLen(sid) > 256 || pyx.RuneLen(project) > 2048 || pyx.RuneLen(transcript) > 4096 {
		return
	}
	budget := ssBudgetValue(e)
	budgetJSON := "null"
	if n, ok := budget.(int64); ok {
		budgetJSON = pyx.Itoa64(n)
	}
	// json.dumps([...], separators=(",", ":")), ensure_ascii on.
	identity := "[" + pyx.JsonDumps(sid, true, false) + "," + pyx.JsonDumps(project, true, false) + "," +
		pyx.JsonDumps(transcript, true, false) + "," + budgetJSON + "," + pyx.JsonDumps(observedAt, true, false) + "]"
	sum := sha256.Sum256([]byte(identity))
	eventID := hex.EncodeToString(sum[:])

	row := &store.TrendsRow{Table: "setup_budget_observations", OrIgnore: true,
		Cols: []string{"event_id", "session_id", "project", "transcript_path", "budget", "observed_at"},
		Vals: []any{eventID, sid, project, transcript, budget, observedAt}}
	snap := filepath.Dir(dbPath)
	db, err := platform.SqlConnect(dbPath, 50*time.Millisecond, false)
	if err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
		return
	}
	defer db.Close()
	// A locked trends.db queues the row for collect (trends_spool.go).
	if err := store.TrendsWriteRows(db, row); err != nil {
		store.TrendsSpoolOnBusy(snap, err, row)
	}
	// The read-back SELECT only shapes the return value, which nobody reads.
}
