//go:build windows

package main

// fa_dash_windows.go: fleet.py cmd_dashboard, _generate_dashboard_html,
// _open_in_browser and _serve_dashboard.
//
// The page is planned in full from a read-only look at fleet.db (hand-offs
// happen there); then _init_fleet_db runs, the page is written atomically
// (sibling temp file, rename), and the browser is opened or the one-page
// server started.

import (
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

func (e *faEnv) cmdDashboard(args []string) *faResult {
	serve := settings.ContainsStr(args, "--serve")
	port := int64(8080)
	host := "127.0.0.1"
	for i, a := range args {
		if a == "--port" && i+1 < len(args) {
			if n, ok := faIntArg(args[i+1]); ok {
				port = n
			}
		} else if a == "--host" && i+1 < len(args) {
			host = args[i+1]
		}
	}
	if !settings.SsStructExists(e.dbPath) {
		return &faResult{stdout: keepwarm.McCmdText(platform.PtPluginRoot, "  No fleet.db found. Run 'fleet.py scan' first.\n"), code: 1}
	}
	tz, tzSet := os.LookupEnv("TZ")
	now := platform.MtLocalNaive(time.Now(), tz, tzSet) // datetime.now(), as the CRT reads TZ
	var allowed map[string]bool
	if serve {
		allowed = map[string]bool{"127.0.0.1": true, "localhost": true, "[::1]": true, mtLower(host): true}
	}

	ro := e.faOpenRO()
	daily := ro.query("fleet_daily",
		"SELECT date, system, run_count, total_input, total_output, total_cost, empty_heartbeat_count "+
			"FROM fleet_daily ORDER BY date")
	waste := ro.query("fleet_waste",
		"SELECT system, waste_type, tier, severity, confidence, description, "+
			"monthly_waste_usd, monthly_waste_tokens, recommendation, fix_snippet "+
			"FROM fleet_waste ORDER BY monthly_waste_usd DESC")
	stats := ro.query("fleet_runs", `
        SELECT system, COUNT(*), SUM(cost_usd), SUM(input_tokens), SUM(output_tokens),
               AVG(duration_seconds), COUNT(DISTINCT date),
               SUM(CASE WHEN outcome='empty' THEN 1 ELSE 0 END),
               SUM(CASE WHEN outcome='abandoned' THEN 1 ELSE 0 END)
        FROM fleet_runs GROUP BY system
    `)
	mix := ro.query("fleet_runs", `
        SELECT system, model, COUNT(*), SUM(cost_usd)
        FROM fleet_runs WHERE model IS NOT NULL AND model != ''
        GROUP BY system, model ORDER BY SUM(cost_usd) DESC
    `)
	projects := ro.query("fleet_runs", `
        SELECT project, COUNT(*), SUM(cost_usd), SUM(input_tokens + cache_read_tokens + cache_write_tokens)
        FROM fleet_runs WHERE project IS NOT NULL AND project != ''
        GROUP BY project ORDER BY SUM(cost_usd) DESC LIMIT 10
    `)
	unpricedRows := ro.query("fleet_runs", `
        SELECT model, COUNT(*),
               SUM(COALESCE(input_tokens, 0)) + SUM(COALESCE(output_tokens, 0))
             + SUM(COALESCE(cache_read_tokens, 0)) + SUM(COALESCE(cache_write_tokens, 0))
        FROM fleet_runs
        WHERE (cost_usd = 0 OR cost_usd IS NULL) AND model IS NOT NULL AND model != ''
        GROUP BY model
    `)
	ro.close()

	unpriced := pyx.JsonObj{} // model -> sessions; GROUP BY model keeps the keys distinct
	for _, r := range unpricedRows {
		model, ok := faColStr(r[0])
		if !ok {
			continue
		}
		if pyx.GT(faOr0(r[2]), pyx.I(0)) && !e.loadPricing().isPriced(model) {
			unpriced = append(unpriced, pyx.JsonKV{K: model, V: faColInt(r[1])})
		}
	}

	page := e.faDashboardHTML(daily, waste, stats, mix, projects, unpriced, now)

	if err := e.faInitOnly(); err != nil {
		faDBFail(nil, err)
	}
	if err := faWriteAtomic(e.dashPath, page); err != nil {
		return &faResult{stderr: "  Could not write the fleet dashboard: " + err.Error() + "\n", code: 1}
	}
	res := &faResult{stdout: "  Fleet dashboard generated: " + e.dashPath + "\n"}
	path := e.dashPath
	if serve {
		res.post = func(out io.Writer) int { return faServe(out, host, port, allowed, path) }
	} else {
		res.post = func(out io.Writer) int {
			if err := faStartFile(path); err != nil {
				_, _ = io.WriteString(out, "\n  Could not auto-open browser. Open manually:\n  "+faAsURI(path)+"\n")
			}
			return 0
		}
	}
	return res
}

// faWriteAtomic writes text the way open(tmp, "w", encoding="utf-8") does
// on Windows ("\n" becomes "\r\n") and os.replace()s it onto path.
func faWriteAtomic(path, text string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	return platform.WriteStringAtomic(path, strings.ReplaceAll(text, "\n", "\r\n"), 0o666)
}

// ---- the page --------------------------------------------------------------------------

// faHTMLEscaper is html.escape(s) (quote=True).
var faHTMLEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;", "'", "&#x27;")

// faEsc is the page's esc(s): html.escape(str(s)).
func faEsc(v any) string { return faHTMLEscaper.Replace(pyx.PtQStr(v)) }

// faSysName is sys_names.get(system, system).
func faSysName(v any) any {
	if s, ok := v.(string); ok && s == "claude" {
		return "Claude Code"
	}
	return v
}

// faFmtTokens is fmt_tokens(n).
func faFmtTokens(n pyx.Num) string {
	switch {
	case pyx.GE(n, pyx.I(1_000_000_000)):
		return faF(pyx.DivN(n, pyx.Fl(1e9)).Float(), 1) + "B"
	case pyx.GE(n, pyx.I(1_000_000)):
		return faF(pyx.DivN(n, pyx.Fl(1e6)).Float(), 1) + "M"
	case pyx.GE(n, pyx.I(1_000)):
		return faF(pyx.DivN(n, pyx.Fl(1e3)).Float(), 1) + "K"
	}
	return n.Str()
}

// faFmtCost is fmt_cost(n).
func faFmtCost(n pyx.Num) string {
	if pyx.GE(n, pyx.I(1000)) {
		return "$" + faCommaF0(n.Float())
	}
	return "$" + faF(n.Float(), 2)
}

var faSeverityColors = map[string]string{
	"critical": "var(--c-danger)", "high": "var(--c-warning)",
	"medium": "var(--c-accent-cyan)", "low": "var(--c-text-dim)",
}

// faDashboardHTML is _generate_dashboard_html(...); unpriced is the
// unpriced_models dict (model -> sessions).
func (e *faEnv) faDashboardHTML(dailyRows, wasteRows, statRows, mixRows, projRows [][]any, unpriced pyx.JsonObj, now time.Time) string {
	daily := make([]any, 0, len(dailyRows))
	for _, r := range dailyRows {
		daily = append(daily, pyx.JsonObj{
			{K: "date", V: faColAny(r[0])},
			{K: "system", V: faColAny(r[1])},
			{K: "runs", V: faColAny(r[2])},
			{K: "input", V: faOr0(r[3]).Value()},
			{K: "output", V: faOr0(r[4]).Value()},
			{K: "cost", V: faOr0(r[5]).Value()},
			{K: "empty_hb", V: faOr0(r[6]).Value()},
		})
	}

	// Waste cards and the severity tally.
	sevCounts := pyx.JsonObj{{K: "critical", V: int64(0)}, {K: "high", V: int64(0)}, {K: "medium", V: int64(0)}, {K: "low", V: int64(0)}}
	usds := make([]pyx.Num, 0, len(wasteRows))
	var wasteHTML strings.Builder
	for _, r := range wasteRows {
		sev, ok := faColAny(r[3]).(string)
		if !ok {
			pyx.PtQFail("fleet_waste severity that is not text")
		}
		usd := faOr0(r[6])
		fix := faColAny(r[9])
		if !pyx.PtQTruthy(fix) {
			fix = ""
		}
		sevCounts = mtInc(sevCounts, sev, 1)
		usds = append(usds, usd)

		savings := ""
		if pyx.GT(usd, pyx.Fl(0.01)) {
			savings = `<span class="waste-savings">` + faFmtCost(usd) + `/mo</span>`
		}
		fixHTML := ""
		if pyx.PtQTruthy(fix) {
			fixHTML = `<div class="waste-fix">` + faEsc(fix) + `</div>`
		}
		es := faEsc(sev)
		wasteHTML.WriteString(`
      <div class="waste-card ` + es + `">
        <div class="waste-header">
          <div>
            <span class="waste-severity ` + es + `">` + es + `</span>
            <span class="waste-system">` + faEsc(faSysName(faColAny(r[0]))) + `</span>
          </div>
          ` + savings + `
        </div>
        <div class="waste-desc">` + faEsc(faColAny(r[5])) + `</div>
        <div class="waste-rec">` + faEsc(faColAny(r[8])) + `</div>
        ` + fixHTML + `
      </div>`)
	}

	// System cards and the totals.
	var sysHTML strings.Builder
	costs := make([]pyx.Num, 0, len(statRows))
	runs := make([]pyx.Num, 0, len(statRows))
	activeDays := pyx.I(0)
	for i, r := range statRows {
		system := faColAny(r[0])
		n := faColInt(r[1])
		cost := faOr0(r[2]) // input and output (r[3], r[4]) are not shown
		avgDur := faOr0(r[5])
		days := faOr0(r[6])
		empty := faOr0(r[7])
		abandoned := faOr0(r[8])
		costs = append(costs, cost)
		runs = append(runs, pyx.I(n))
		if i == 0 {
			activeDays = days
		} else {
			activeDays = pyx.MaxN(activeDays, days)
		}

		pctEmpty := pyx.I(0)
		if n > 0 {
			pctEmpty = pyx.MulN(pyx.DivN(empty, pyx.I(n)), pyx.I(100))
		}
		sysHTML.WriteString(`
      <div class="card">
        <div class="card-header"><span>` + faEsc(faSysName(system)) + `</span><span class="label">` + faEsc(system) + `</span></div>
        <div class="metric-large">` + faFmtCost(cost) + `</div>
        <div class="metric-sub">` + mtComma(n) + ` runs over ` + days.Str() + ` days</div>
        <div class="mini-stats">
          <div class="mini-stat-item"><span class="mini-val">` + faF(pyx.DivN(avgDur, pyx.I(60)).Float(), 0) + `m</span><span class="mini-label">avg duration</span></div>
          <div class="mini-stat-item"><span class="mini-val">` + faF(pctEmpty.Float(), 0) + `%</span><span class="mini-label">empty runs</span></div>
          <div class="mini-stat-item"><span class="mini-val">` + abandoned.Str() + `</span><span class="mini-label">abandoned</span></div>
        </div>
      </div>`)
	}

	// Model mix grouped by system, in first-seen order.
	models := pyx.JsonObj{}
	at := map[string]int{}
	for _, r := range mixRows {
		system, ok := faColAny(r[0]).(string)
		if !ok {
			pyx.PtQFail("fleet_runs system that is not text")
		}
		entry := pyx.JsonObj{{K: "model", V: faColAny(r[1])}, {K: "runs", V: faColAny(r[2])}, {K: "cost", V: faOr0(r[3]).Value()}}
		i, seen := at[system]
		if !seen {
			i = len(models)
			at[system] = i
			models = append(models, pyx.JsonKV{K: system, V: []any{}})
		}
		models[i].V = append(models[i].V.([]any), entry)
	}

	// Project rows (the first 8 of up to 10).
	var projHTML strings.Builder
	for i, r := range projRows {
		if i >= 8 {
			break
		}
		project := faColAny(r[0])
		n := faColInt(r[1])
		cost := faOr0(r[2])
		tokens := faOr0(r[3])
		projHTML.WriteString(`
        <div class="proj-row">
          <span class="proj-name">` + faEsc(project) + `</span>
          <span class="proj-stat">` + mtComma(n) + ` runs</span>
          <span class="proj-stat">` + faFmtTokens(tokens) + ` tok</span>
          <span class="proj-cost">` + faFmtCost(cost) + `</span>
        </div>`)
	}

	totalCost := pyx.SumN(costs...)
	totalWaste := pyx.SumN(usds...)
	totalRuns := pyx.SumN(runs...)

	// Unpriced banner and the Total Cost asterisk.
	banner, asterisk, understated := "", "", ""
	if len(unpriced) > 0 {
		names := faSortedKeys(unpriced)
		esc := make([]string, len(names))
		for i, m := range names {
			esc[i] = faEsc(m)
		}
		asterisk, understated = "*", " (understated)"
		banner = `
      <div class="unpriced-banner">
        <strong>&#9888; Cost is understated.</strong>
        ` + mtItoa(faSumCounts(unpriced)) + ` session(s) ran on ` + strconv.Itoa(len(unpriced)) + ` model(s) with no pricing data
        (` + strings.Join(esc, ", ") + `), counted here as <strong>$0.00 &mdash; unknown, not free</strong>.
        Add rates to <code>` + faEsc(e.dbDir+`\pricing.json`) + `</code> to price them.
      </div>`
	}

	backLink := ""
	if mainDash := e.dbDir + `\dashboard.html`; settings.SsStructExists(mainDash) {
		backLink = `<a class="nav-item nav-back" href="file://` + mainDash + `">Token Optimizer</a>`
	}

	var sevHTML strings.Builder
	for _, kv := range sevCounts {
		n := kv.V.(int64)
		if n <= 0 {
			continue
		}
		color, ok := faSeverityColors[kv.K]
		if !ok {
			color = "var(--c-text-dim)"
		}
		sevHTML.WriteString(`<div style="margin-bottom:4px;"><span style="color:` + color + `">` + mtItoa(n) + `</span> ` + kv.K + `</div>`)
	}

	or := func(s, empty string) string {
		if s == "" {
			return empty
		}
		return s
	}
	sys := sysHTML.String()
	return strings.NewReplacer(
		"@@WASTE_COUNT@@", strconv.Itoa(len(wasteRows)),
		"@@BACK_LINK@@", backLink,
		"@@GENERATED@@", now.Format("2006-01-02 15:04"),
		"@@UNPRICED_BANNER@@", banner,
		"@@TOTAL_RUNS@@", faComma(totalRuns),
		"@@TOTAL_COST@@", faFmtCost(totalCost),
		"@@COST_ASTERISK@@", asterisk,
		"@@COST_UNDERSTATED@@", understated,
		"@@SYSTEM_COUNT@@", strconv.Itoa(len(statRows)),
		"@@TOTAL_WASTE@@", faFmtCost(totalWaste),
		"@@SYS_OVERVIEW@@", or(sys, keepwarm.McCmdText(platform.PtPluginRoot, `<div class="empty-state">No systems scanned yet.<br>Run: python3 fleet.py scan</div>`)),
		"@@WASTE_HTML@@", or(wasteHTML.String(), keepwarm.McCmdText(platform.PtPluginRoot, `<div class="empty-state">No waste patterns detected.<br>Run: python3 fleet.py audit</div>`)),
		"@@SYS_SYSTEMS@@", or(sys, `<div class="empty-state">No data yet.</div>`),
		"@@PROJ_HTML@@", or(projHTML.String(), `<div class="empty-state" style="padding: var(--s-3);">No project data.</div>`),
		"@@ACTIVE_DAYS@@", activeDays.Str(),
		"@@SEV_BREAKDOWN@@", or(sevHTML.String(), `<span style="color:var(--c-success)">Clean fleet</span>`),
		"@@DAILY_JSON@@", pyx.JsonDumps(daily, true, false),
		"@@MODEL_JSON@@", pyx.JsonDumps(models, true, false),
	).Replace(keepwarm.McCmdText(platform.PtPluginRoot, faDashTpl)) // its Quick Commands
}

// ---- opening the page --------------------------------------------------------------------

// faStartFile is os.startfile(path): ShellExecuteW with the path as an
// argument (no command line, no console).
func faStartFile(path string) error {
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, p, nil, nil, windows.SW_SHOWNORMAL)
}

// faAsURI is Path(path).as_uri() for an absolute Windows path.
func faAsURI(path string) string {
	posix := strings.ReplaceAll(path, `\`, "/")
	var prefix, rest string
	switch {
	case len(path) >= 2 && path[1] == ':':
		prefix, rest = "file:///"+path[:2], posix[2:]
	case strings.HasPrefix(posix, "//"):
		prefix, rest = "file:", posix
	default:
		prefix, rest = "file://", path
	}
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~/", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&0xF])
	}
	return b.String()
}

// ---- --serve -------------------------------------------------------------------------------

// faServe is _serve_dashboard(host, port): that one page and nothing else,
// refused when the Host header names another server.
func faServe(out io.Writer, host string, port int64, allowed map[string]bool, page string) int {
	errOut := checkpoint.PtTextStdout(os.Stderr)
	portS := strconv.FormatInt(port, 10)
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, portS))
	if err != nil {
		_, _ = io.WriteString(errOut, "  Could not serve the fleet dashboard: "+err.Error()+"\n")
		return 1
	}
	_, _ = io.WriteString(out, "  Serving fleet dashboard at http://"+host+":"+portS+"/fleet-dashboard.html\n  Press Ctrl+C to stop.\n")

	srv := &http.Server{
		Handler:                      faDashHandler{allowed: allowed, page: page},
		DisableGeneralOptionsHandler: true,
		ErrorLog:                     log.New(io.Discard, "", 0), // keep the terminal quiet
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	defer signal.Stop(stop)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ln) }()
	select {
	case <-stop:
		_ = srv.Close()
		_, _ = io.WriteString(out, "\n  Server stopped.\n")
		return 0
	case err := <-done:
		_, _ = io.WriteString(errOut, "  Fleet dashboard server failed: "+err.Error()+"\n")
		return 1
	}
}

type faDashHandler struct {
	allowed map[string]bool
	page    string
}

// faErrorPage is http.server's DEFAULT_ERROR_MESSAGE.
const faErrorPage = `<!DOCTYPE HTML>
<html lang="en">
    <head>
        <meta charset="utf-8">
        <title>Error response</title>
    </head>
    <body>
        <h1>Error response</h1>
        <p>Error code: @@CODE@@</p>
        <p>Message: @@MESSAGE@@.</p>
        <p>Error code explanation: @@CODE@@ - @@EXPLAIN@@.</p>
    </body>
</html>
`

// faSendError is BaseHTTPRequestHandler.send_error(code, message) with the
// default explanation.
func faSendError(w http.ResponseWriter, code int, message, explain string) {
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;") // html.escape(quote=False)
	body := strings.NewReplacer("@@CODE@@", strconv.Itoa(code),
		"@@MESSAGE@@", esc.Replace(message), "@@EXPLAIN@@", esc.Replace(explain)).Replace(faErrorPage)
	h := w.Header()
	h.Set("Connection", "close")
	h.Set("Content-Type", "text/html;charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func (h faDashHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "GET" {
		faSendError(w, http.StatusNotImplemented, "Unsupported method ("+pyx.ReprStr(r.Method)+")",
			"Server does not support this operation")
		return
	}
	raw := strings.ToLower(strings.TrimSpace(r.Host))
	name := raw
	if strings.HasPrefix(raw, "[") {
		name = raw[:strings.Index(raw, "]")+1]
	} else if i := strings.Index(raw, ":"); i >= 0 {
		name = raw[:i]
	}
	if !h.allowed[name] {
		faSendError(w, http.StatusForbidden, "Forbidden host", "Request forbidden -- authorization will not help")
		return
	}
	if p, _, _ := strings.Cut(r.RequestURI, "?"); p != "/" && p != "/fleet-dashboard.html" {
		faSendError(w, http.StatusNotFound, "Not Found", "Nothing matches the given URI")
		return
	}
	body, err := os.ReadFile(h.page)
	if err != nil {
		faSendError(w, http.StatusNotFound, "Not Found", "Nothing matches the given URI")
		return
	}
	hd := w.Header()
	hd.Set("Content-Type", "text/html; charset=utf-8")
	hd.Set("Content-Length", strconv.Itoa(len(body)))
	hd.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
