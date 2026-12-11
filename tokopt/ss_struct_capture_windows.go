//go:build windows

package main

// ss_struct_capture_windows.go: audit._auto_capture_pristine_baseline (after
// its structural_ledger.session_start_tick) and audit._build_snapshot("before"):
// the one-time snapshot_before.json, with calculate_totals,
// detect_calibration_gap, runtime.get_session_baselines(5) and
// pricing._model_mix_shares(days=14) (+ session_activity.activity_coverage).
// Called from lifecycle.run_ensure_health, which prints the capture line to
// stderr when it returns True.

import (
	"bufio"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssStructFdopenNL is "\n" as json.dump writes it through
// os.fdopen(os.open(...), "w"): the TextIOWrapper makes it "\r\n" (confirmed
// against CPython 3.12 by the command comparison).
const ssStructFdopenNL = "\r\n"

const ssStructCaptureLine = "  [Token Optimizer] Captured baseline snapshot for structural savings\n"

// ssStructCaptureReport is the run_ensure_health block around
// _auto_capture_pristine_baseline(): the stderr line when it returns True.
func ssStructCaptureReport(c *ssCtx) {
	if ssStructCapture(c) {
		c.Warn(ssStructCaptureLine)
	}
}

// ssStructCapture is the rest of _auto_capture_pristine_baseline: true when
// snapshot_before.json was written; every exception gives false.
func ssStructCapture(c *ssCtx) (written bool) {
	path := filepath.Join(c.snap, "snapshot_before.json")
	if ssMiscExists(path) {
		return false
	}
	if err := os.MkdirAll(c.snap, 0o777); err != nil {
		return false
	}
	if st, err := os.Stat(c.snap); err != nil || !st.IsDir() {
		return false
	}
	if os.Chmod(c.snap, 0o700) != nil {
		return false
	}
	var snap pyx.JsonObj
	if ssStructCatch(func() { snap = ssStructBuildSnapshot(c, "before") }) {
		return false
	}
	totals, _ := ssStructObjVal(snap, "totals").(pyx.JsonObj)
	if est, _ := ssStructObjVal(totals, "estimated_total").(int64); est <= 0 {
		return false
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false
	}
	body := strings.ReplaceAll(jsonDumpsIndent(snap, true), "\n", ssStructFdopenNL)
	_, err = f.WriteString(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err == nil
}

// ssStructBuildSnapshot is _build_snapshot(label).
func ssStructBuildSnapshot(c *ssCtx, label string) pyx.JsonObj {
	m := newSSStructM(c)
	if m == nil {
		ssStructRaiseNow("measure_components: no cwd")
	}
	comps := m.measure()
	baselines := ssStructSessionBaselines(m, 5)
	totals := ssStructTotals(comps)
	calibration := ssStructCalibration(totals, baselines)
	ts := pyx.PtPyNowISO(ssMiscNow())
	window, _ := detectContextWindow(c.env)
	mix := ssStructModelMix(c, 14)
	mix = jsonObjSet(mix, "activity_basis", int64(1))
	return pyx.JsonObj{
		{K: "label", V: label}, {K: "timestamp", V: ts}, {K: "components", V: comps}, {K: "session_baselines", V: baselines},
		{K: "totals", V: totals}, {K: "calibration", V: calibration}, {K: "context_window", V: window}, {K: "model_mix", V: mix},
	}
}

// ssStructNonTokenKeys is calculate_totals' non_token_keys.
var ssStructNonTokenKeys = map[string]bool{"file_exclusion": true, "hooks": true, "settings_env": true,
	"settings_local": true, "skill_frontmatter_quality": true, "skills_detail": true, "compact_instructions": true}

// ssStructTotals is calculate_totals(components).
func ssStructTotals(comps pyx.JsonObj) pyx.JsonObj {
	var controllable, fixed int64
	for _, kv := range comps {
		if ssStructNonTokenKeys[kv.K] {
			continue
		}
		info, ok := kv.V.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("component that is not a dict")
		}
		v, has := pyx.JsonObjGet(info, "tokens")
		var t int64
		if has {
			n, ok := v.(int64)
			if !ok {
				pyx.PtQFail("component tokens that are not an int")
			}
			t = n
		}
		if kv.K == "core_system" {
			fixed = ptQAddInt(fixed, t)
		} else {
			controllable = ptQAddInt(controllable, t)
		}
	}
	return pyx.JsonObj{{K: "controllable_tokens", V: controllable}, {K: "fixed_tokens", V: fixed},
		{K: "estimated_total", V: ptQAddInt(controllable, fixed)}}
}

// ssStructCalibration is detect_calibration_gap(components, totals, baselines).
func ssStructCalibration(totals pyx.JsonObj, baselines []any) pyx.JsonObj {
	if len(baselines) == 0 {
		return pyx.JsonObj{{K: "has_data", V: false}, {K: "note", V: "No session baselines available for calibration."}}
	}
	var sum int64
	for _, b := range baselines {
		sum = ptQAddInt(sum, ssStructObjVal(b.(pyx.JsonObj), "baseline_tokens").(int64))
	}
	n := int64(len(baselines))
	avg := pyx.I(sum).Float() / float64(n)
	est := ssStructObjVal(totals, "estimated_total").(int64)
	gap := float64(avg - pyx.I(est).Float())
	var gapPct pyx.Num = pyx.I(0)
	if est > 0 {
		q := float64(gap / float64(est))
		gapPct = pyx.Fl(float64(q * 100))
	}
	abs := gapPct.Float()
	if abs < 0 {
		abs = -abs
	}
	return pyx.JsonObj{
		{K: "has_data", V: true}, {K: "avg_real_baseline", V: pyx.TruncInt(avg)}, {K: "estimated_total", V: est},
		{K: "gap_tokens", V: pyx.TruncInt(gap)}, {K: "gap_pct", V: pyx.RoundN(gapPct, 1).Value()},
		{K: "sessions_sampled", V: n}, {K: "significant", V: abs > 15},
	}
}

// ssStructSessionBaselines is runtime.get_session_baselines(limit): the
// first usage of the newest session logs of the cwd's project dir.
func ssStructSessionBaselines(m *ssStructM, limit int) []any {
	out := []any{}
	dir, ok := m.findProjectsDir(true)
	if !ok {
		return out
	}
	type entry struct {
		path  string
		mtime float64
	}
	var files []entry
	names, ok := ssStructListDir(dir)
	if !ok {
		return out // glob.glob swallows the OSError
	}
	for _, n := range names {
		// glob "*.jsonl": hidden names skipped, matched case-insensitively
		// (no non-ASCII character lowercases into ".jsonl").
		if strings.HasPrefix(n, ".") || len(n) < 6 || strings.ToLower(n[len(n)-6:]) != ".jsonl" {
			continue
		}
		p := ssStructNtJoin(dir, n)
		st, err := os.Stat(p)
		if err != nil {
			ssStructRaiseNow("OSError: getmtime") // the sort key raises (a dangling link)
		}
		files = append(files, entry{p, ssStructMtime(st)})
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].mtime > files[j].mtime })
	if len(files) > limit {
		files = files[:limit]
	}
	for _, f := range files {
		st, err := os.Stat(f.path)
		if err != nil {
			continue
		}
		mtime := ssStructMtime(st)
		first, ok := ssStructFirstUsage(f.path)
		if !ok || first == 0 {
			continue
		}
		out = append(out, pyx.JsonObj{{K: "date", V: ptPyFromTimestampISO(mtime)}, {K: "baseline_tokens", V: first}})
	}
	return out
}

// ssStructFirstUsage reads a session log as text (errors="replace", universal
// newlines) up to the first record with a message dict holding "usage".
// ok=false: the OSError the loop swallows (a directory, a read error).
func ssStructFirstUsage(path string) (int64, bool) {
	fh, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer fh.Close()
	if st, err := fh.Stat(); err != nil || st.IsDir() {
		return 0, false
	}
	r := bufio.NewReaderSize(fh, 1<<16)
	for {
		raw, err := r.ReadBytes('\n')
		if len(raw) > 0 {
			line, _ := ssStructDecode(raw)
			// universal newlines: a lone "\r" ends a line too
			for _, part := range strings.Split(line, "\r") {
				if v, found := ssStructUsageOf(part); found {
					return v, true
				}
			}
		}
		if err == io.EOF {
			return 0, true
		}
		if err != nil {
			return 0, false
		}
	}
}

// ssStructUsageOf is one iteration of the get_session_baselines loop: found
// when the record breaks the loop.
func ssStructUsageOf(line string) (int64, bool) {
	if pyx.StripSpace(line) == "" {
		return 0, false // json.loads: JSONDecodeError
	}
	data, err := pyx.JsonLoads(line)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("session log line this port cannot judge")
	}
	if err != nil {
		return 0, false
	}
	d, ok := data.(pyx.JsonObj)
	if !ok {
		return 0, false // str/list: data["message"] TypeError; numbers: `in` TypeError
	}
	msg, ok := ssStructObjVal(d, "message").(pyx.JsonObj)
	if !ok {
		return 0, false
	}
	u, has := pyx.JsonObjGet(msg, "usage")
	if !has {
		return 0, false
	}
	uo, ok := u.(pyx.JsonObj)
	if !ok {
		return 0, true // _context_token_count of a non-dict: 0
	}
	return ptQContextTokenCount(ptQContextUsage(uo)), true
}

var ssStructISODateRe = pyx.LazyRe(`^[0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// ssStructIsDay is date.fromisoformat(day).isoformat() == day.
func ssStructIsDay(day string) bool {
	if !ssStructISODateRe().MatchString(day) {
		return false
	}
	t, err := time.Parse("2006-01-02", day)
	return err == nil && t.Year() >= 1
}

// ssStructActivityCoverage is session_activity.activity_coverage(conn).
func ssStructActivityCoverage(db *platform.SqlDB) (pyx.JsonObj, error) {
	info, err := db.Query("PRAGMA table_info(session_log)")
	if err != nil {
		return nil, err
	}
	cols := map[string]bool{}
	for _, r := range info {
		if n, ok := r[1].(string); ok {
			cols[n] = true
		}
	}
	if !cols["daily_usage_json"] {
		return pyx.JsonObj{{K: "complete", V: false}, {K: "undated_sessions", V: int64(0)}}, nil
	}
	parent := "NULL"
	if cols["parent_daily_usage_json"] {
		parent = "parent_daily_usage_json"
	}
	rows, err := db.Query("SELECT daily_usage_json," + parent + " FROM session_log")
	if err != nil {
		return nil, err
	}
	var incomplete int64
	for _, r := range rows {
		var usage pyx.JsonObj
		isDict := false
		switch raw := r[0].(type) {
		case string:
			v, err := pyx.JsonLoads(raw)
			if err == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("daily_usage_json this port cannot judge")
			}
			if err == nil {
				usage, isDict = v.(pyx.JsonObj)
			}
		case []byte:
			pyx.PtQFail("daily_usage_json stored as a blob")
		}
		if !isDict || (len(usage) == 0 && r[1] == nil) {
			incomplete++
			continue
		}
		days := 0
		for _, kv := range usage {
			if _, ok := kv.V.(pyx.JsonObj); ok && ssStructIsDay(kv.K) {
				days++
			}
		}
		if days != len(usage) {
			incomplete++
		}
	}
	return pyx.JsonObj{{K: "complete", V: incomplete == 0}, {K: "undated_sessions", V: incomplete}}, nil
}

// ssStructModelMix is pricing._model_mix_shares(days=days).
func ssStructModelMix(c *ssCtx, days int) pyx.JsonObj {
	out := pyx.JsonObj{{K: "shares", V: pyx.JsonObj{}}, {K: "total_tokens", V: int64(0)}, {K: "days", V: int64(days)}}
	path, ok := c.env.TrendsDB()
	if !ok {
		pyx.PtQFail("trends.db path this port cannot resolve")
	}
	if !ptQExists(path) {
		return out
	}
	cutoff := ssMiscNow().AddDate(0, 0, -days).Format("2006-01-02")
	if !store.TrendsReadyOr(c.env, "_model_mix_shares would run _init_trends_db on an unmigrated trends.db",
		store.TrendsSQLite|store.TrendsOSError) {
		return out // except (sqlite3.Error, OSError): pass
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		pyx.PtQFail("trends.db unreadable")
	}
	defer db.Close()
	cov, err := ssStructActivityCoverage(db)
	if err != nil {
		return out // sqlite3.Error
	}
	out = jsonObjSet(out, "activity_coverage", cov)
	rows, err := db.Query("SELECT model, COALESCE(SUM(total_tokens),0) FROM model_daily "+
		"WHERE date >= ? AND (? IS NULL OR date < ?) GROUP BY model", cutoff, nil, nil)
	if err != nil {
		return out
	}
	var total int64
	toks := make([]int64, len(rows))
	for i, r := range rows {
		var n int64
		switch x := r[1].(type) {
		case int64:
			n = x
		case float64:
			n = pyx.TruncInt(x)
		case nil:
		default:
			pyx.PtQFail("model_daily total of an unexpected type")
		}
		toks[i] = n
		total = ptQAddInt(total, n)
	}
	if total <= 0 {
		return out
	}
	shares := pyx.JsonObj{}
	for i, r := range rows {
		if r[0] == nil {
			continue
		}
		model, ok := r[0].(string)
		if !ok {
			pyx.PtQFail("model_daily model that is not a str")
		}
		if model == "" {
			continue
		}
		shares = jsonObjSet(shares, model, pyx.I(toks[i]).Float()/pyx.I(total).Float())
	}
	out = jsonObjSet(out, "shares", shares)
	out = jsonObjSet(out, "total_tokens", total)
	return out
}
