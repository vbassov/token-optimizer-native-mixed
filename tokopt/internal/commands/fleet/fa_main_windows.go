//go:build windows

package fleet

// fa_main_windows.go: `tokopt fleet <detect|scan|audit|report|dashboard>`, the
// port of the Fleet Auditor CLI (skills/fleet-auditor/scripts/fleet.py with
// fleet_base.py and shared.py). Same fleet.db (schema, location, rows), same
// JSON key order, same text, same dashboard HTML.
//
// Every command plans first: it reads (fleet.db read-only, session logs,
// config files), computes its findings and its whole output, and only then
// writes. Whatever this port cannot reproduce panics with pyx.PtQUnsure (or the
// collector's store.ColHandoff) during planning; RunFleet turns that into exit 75
// with nothing printed and nothing written, and the caller runs Python.
//
// Files: fa_main (entry, arguments, formatting), fa_price (rate cards, model
// names), fa_adapter (Claude Code detect/scan/parse_config), fa_detect (the
// waste detectors), fa_db (fleet.db), fa_cmds (detect/scan/audit/report),
// fa_dash (dashboard data, HTML, browser, --serve), fa_dash_tpl (the page).

import (
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// faEnv is what fleet.py resolves at import: CLAUDE_DIR (runtime_home()),
// FLEET_DB_DIR, FLEET_DB, FLEET_DASHBOARD_PATH, plus the lazily loaded cards.
type faEnv struct {
	claudeDir string
	dbDir     string
	dbPath    string
	dashPath  string
	prices    *faPricing
	hint      *string // _with_measure_cli replacement (nil: not resolved yet)
}

func faNewEnv() *faEnv {
	home, ok := platform.ClaudeHome()
	if !ok {
		pyx.PtQFail("Claude home this port does not resolve (CLAUDE_CONFIG_DIR warning path)")
	}
	dir := filepath.Join(home, "_backups", "token-optimizer")
	return &faEnv{
		claudeDir: home,
		dbDir:     dir,
		dbPath:    filepath.Join(dir, "fleet.db"),
		dashPath:  filepath.Join(dir, "fleet-dashboard.html"),
	}
}

// faResult is what a command leaves to print once it can no longer hand off.
type faResult struct {
	stdout string
	stderr string
	code   int
	post   func(out io.Writer) int // runs after stdout is flushed (dashboard open / serve)
}

// faGuard runs plan; a hand-off panic becomes ok=false. An ledger.McFail is where
// fleet.py raises: its message on stderr and exit 1, nothing on stdout.
func faGuard(plan func() *faResult) (res *faResult, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			switch b := r.(type) {
			case pyx.PtQUnsure, store.ColHandoff:
				res, ok = nil, false
				return
			case keepwarm.McBroken:
				res, ok = &faResult{stderr: "[Token Optimizer] error: " + b.Why + "\n", code: 1}, true
				return
			}
			panic(r)
		}
	}()
	return plan(), true
}

// faInitOnRaise runs a command that calls _init_fleet_db() before the code
// that can raise (scan, audit): when the plan reproduces such a raise, the
// schema set-up Python did first is done here too (its uncommitted rows are
// gone with the crash, so there is nothing else to write).
func (e *faEnv) faInitOnRaise(cmd func() *faResult) (res *faResult) {
	if broke, raised := platform.CatchAs[keepwarm.McBroken](func() { res = cmd() }); raised {
		if err := e.faInitOnly(); err != nil {
			faDBFail(nil, err)
		}
		panic(broke) // the raise goes on to faGuard
	}
	return res
}

const faHelp = `
  Fleet Auditor: Cross-Platform Agent Token Waste Auditor

  Commands:
    detect                         Detect installed agent systems
    scan [--system X] [--days 30]  Collect agent runs into fleet.db
    audit [--system X] [--days 30] Run waste pattern detection
    report [--system X] [--json]   Full report with cost breakdown
    dashboard [--serve]            Generate and open fleet dashboard

  Flags:
    --json          Output as JSON
    --days N        Look back N days (default: 30)
    --system X      Filter to one system (claude)
    --serve         Start HTTP server for dashboard
    --quiet, -q     Suppress non-essential output

`

// RunFleet is fleet_cli(args).
func RunFleet(args []string) int {
	res, ok := faGuard(func() *faResult {
		e := faNewEnv()
		if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
			return &faResult{stdout: faHelp}
		}
		rest := args[1:]
		switch args[0] {
		case "detect":
			return e.cmdDetect(rest)
		case "scan":
			return e.faInitOnRaise(func() *faResult { return e.cmdScan(rest) })
		case "audit":
			return e.faInitOnRaise(func() *faResult { return e.cmdAudit(rest) })
		case "report":
			return e.cmdReport(rest)
		case "dashboard":
			return e.cmdDashboard(rest)
		}
		return &faResult{stdout: "  Unknown command: " + args[0] + keepwarm.McCmdText(platform.PtPluginRoot, "\n  Run 'fleet.py --help' for usage.\n"), code: 1}
	})
	if !ok {
		why := pyx.AvWhy // pyx.PtQFail / store.ColFail named the case
		if why == "" {
			why = "fleet case this port does not reproduce"
		}
		return keepwarm.AvNoPort(why)
	}
	out := checkpoint.PtTextStdout(os.Stdout)
	if res.stdout != "" {
		_, _ = io.WriteString(out, res.stdout)
	}
	if res.stderr != "" {
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), res.stderr)
	}
	if res.post != nil {
		return res.post(out)
	}
	return res.code
}

// ---- arguments ---------------------------------------------------------------

// faIntArg is int(s) for a flag value: ok=false is the ValueError the loop
// swallows; a value this port cannot judge hands off.
func faIntArg(s string) (int64, bool) {
	n, valid, sure := pyx.IntStr(s)
	if !sure {
		pyx.PtQFail("int() of a flag value this port does not judge")
	}
	return n, valid
}

// faDaysSystem is the --days / --system loop of cmd_scan, cmd_audit and cmd_report.
func faDaysSystem(args []string) (days int64, system string, hasSystem bool) {
	days = 30
	for i, a := range args {
		if a == "--days" && i+1 < len(args) {
			if n, ok := faIntArg(args[i+1]); ok {
				days = n
			}
		} else if a == "--system" && i+1 < len(args) {
			system, hasSystem = args[i+1], true
		}
	}
	return
}

// faUnknownSystem is _require_known_system: a result to return, or nil.
func faUnknownSystem(system string, has bool) *faResult {
	if !has || system == "claude" {
		return nil
	}
	return &faResult{stderr: "  Unknown --system " + pyx.ReprStr(system) + ". Known systems: claude.\n", code: 2}
}

// faSince is datetime.now(timezone.utc) - timedelta(days=days); a value
// outside datetime's range raises OverflowError in Python (hands off).
func faSince(now time.Time, days int64) time.Time {
	if days > 3_000_000 || days < -3_000_000 {
		pyx.PtQFail("timedelta outside datetime's range")
	}
	t := now.UTC().AddDate(0, 0, -int(days))
	if t.Year() < 1 || t.Year() > 9999 {
		pyx.PtQFail("date outside datetime's range")
	}
	return t
}

// faYMD is strftime("%Y-%m-%d") for a year this port formats like Windows' CRT.
func faYMD(t time.Time) string {
	if t.Year() < 1000 {
		pyx.PtQFail("strftime of a year below 1000")
	}
	return t.Format("2006-01-02")
}

// faUTCISO is datetime.now(timezone.utc).isoformat().
func faUTCISO(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		u := strconv.Itoa(us)
		s += "." + strings.Repeat("0", 6-len(u)) + u
	}
	return s + "+00:00"
}

// ---- formatting --------------------------------------------------------------

// faF is format(f, ".Nf") (Python spells the non-finite values nan, inf, -inf).
func faF(f float64, n int) string {
	switch {
	case math.IsNaN(f):
		return "nan"
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	}
	return strconv.FormatFloat(f, 'f', n, 64)
}

// faPct0 is format(f, ".0%").
func faPct0(f float64) string { return faF(float64(f*100), 0) + "%" }

// faCommaF0 is format(f, ",.0f").
func faCommaF0(f float64) string {
	s := faF(f, 0)
	if math.IsInf(f, 0) || math.IsNaN(f) {
		return s
	}
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// faComma is format(n, ",") for a Python number (an int, or a float: ",").
func faComma(n pyx.Num) string {
	if !n.IsF {
		return maint.MtComma(n.I)
	}
	pyx.PtQFail("format(float, ',') of a column value")
	return ""
}

// faOr0 is `v or 0` for a number read from SQLite: None and zero become the
// int 0. Text or blobs (Python would fail on them later) hand off.
func faOr0(v any) pyx.Num {
	switch x := v.(type) {
	case nil:
		return pyx.I(0)
	case int64:
		return pyx.I(x)
	case float64:
		if x == 0 {
			return pyx.I(0)
		}
		return pyx.Fl(x)
	}
	pyx.PtQFail("fleet.db column holding text where a number is read")
	return pyx.Num{}
}

// faColInt is an INTEGER column used in int arithmetic (`x or 0`).
func faColInt(v any) int64 {
	n := faOr0(v)
	if n.IsF {
		pyx.PtQFail("fleet.db integer column holding a real")
	}
	return n.I
}

// faColStr is a TEXT column read as str: valid UTF-8 (Python's decode would
// raise otherwise); nil is reported by ok=false.
func faColStr(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		if !utf8.ValidString(x) {
			pyx.PtQFail("fleet.db text that is not UTF-8")
		}
		return x, true
	}
	pyx.PtQFail("fleet.db column holding a non-text value where text is read")
	return "", false
}

// faColAny is a column value as Python holds it, for str() and json.dumps.
func faColAny(v any) any {
	switch x := v.(type) {
	case nil, int64, float64:
		return x
	case string:
		s, _ := faColStr(x)
		return s
	}
	pyx.PtQFail("fleet.db column holding a blob")
	return nil
}

// faSortedKeys is sorted(d) for a str-keyed dict.
func faSortedKeys(o pyx.JsonObj) []string {
	ks := make([]string, 0, len(o))
	for _, kv := range o {
		ks = append(ks, kv.K)
	}
	sort.Strings(ks)
	return ks
}

// faSumCounts is sum(d.values()) of an int-valued dict.
func faSumCounts(o pyx.JsonObj) int64 {
	var n int64
	for _, kv := range o {
		n += kv.V.(int64)
	}
	return n
}

// faLines collects print() output.
type faLines struct{ b strings.Builder }

func (l *faLines) p(s string) { l.b.WriteString(s + "\n") }

func (l *faLines) String() string { return l.b.String() }
