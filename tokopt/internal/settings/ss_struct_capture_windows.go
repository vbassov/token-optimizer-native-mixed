//go:build windows

package settings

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// SsStructFdopenNL is "\n" as json.dump writes it through
// os.fdopen(os.open(...), "w"): the TextIOWrapper makes it "\r\n" (confirmed
// against CPython 3.12 by the command comparison).
const SsStructFdopenNL = "\r\n"

const ssStructCaptureLine = "  [Token Optimizer] Captured baseline snapshot for structural savings\n"

// SsStructCaptureReport is the run_ensure_health block around
// _auto_capture_pristine_baseline(): the stderr line when it returns True.
func SsStructCaptureReport(c *SsCtx) {
	if ssStructCapture(c) {
		c.Warn(ssStructCaptureLine)
	}
}

// ssStructCapture is the rest of _auto_capture_pristine_baseline: true when
// snapshot_before.json was written; every exception gives false.
func ssStructCapture(c *SsCtx) (written bool) {
	path := filepath.Join(c.Snap, "snapshot_before.json")
	if SsMiscExists(path) {
		return false
	}
	if err := os.MkdirAll(c.Snap, 0o777); err != nil {
		return false
	}
	if st, err := os.Stat(c.Snap); err != nil || !st.IsDir() {
		return false
	}
	if os.Chmod(c.Snap, 0o700) != nil {
		return false
	}
	var snap pyx.JsonObj
	if SsStructCatch(func() { snap = SsStructBuildSnapshot(c, "before") }) {
		return false
	}
	totals, _ := SsStructObjVal(snap, "totals").(pyx.JsonObj)
	if est, _ := SsStructObjVal(totals, "estimated_total").(int64); est <= 0 {
		return false
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return false
	}
	body := strings.ReplaceAll(quality.JsonDumpsIndent(snap, true), "\n", SsStructFdopenNL)
	_, err = f.WriteString(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err == nil
}

// SsStructBuildSnapshot is _build_snapshot(label).
func SsStructBuildSnapshot(c *SsCtx, label string) pyx.JsonObj {
	m := NewSSStructM(c)
	if m == nil {
		SsStructRaiseNow("measure_components: no cwd")
	}
	comps := m.Measure()
	baselines := SsStructSessionBaselines(m, 5)
	totals := SsStructTotals(comps)
	calibration := SsStructCalibration(totals, baselines)
	ts := pyx.PtPyNowISO(SsMiscNow())
	window, _ := quality.DetectContextWindow(c.Env)
	mix := ssStructModelMix(c, 14)
	mix = quality.JsonObjSet(mix, "activity_basis", int64(1))
	return pyx.JsonObj{
		{K: "label", V: label}, {K: "timestamp", V: ts}, {K: "components", V: comps}, {K: "session_baselines", V: baselines},
		{K: "totals", V: totals}, {K: "calibration", V: calibration}, {K: "context_window", V: window}, {K: "model_mix", V: mix},
	}
}

// ssStructNonTokenKeys is calculate_totals' non_token_keys.
var ssStructNonTokenKeys = map[string]bool{"file_exclusion": true, "hooks": true, "settings_env": true,
	"settings_local": true, "skill_frontmatter_quality": true, "skills_detail": true, "compact_instructions": true}

// SsStructTotals is calculate_totals(components).
func SsStructTotals(comps pyx.JsonObj) pyx.JsonObj {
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
			fixed = quality.PtQAddInt(fixed, t)
		} else {
			controllable = quality.PtQAddInt(controllable, t)
		}
	}
	return pyx.JsonObj{{K: "controllable_tokens", V: controllable}, {K: "fixed_tokens", V: fixed},
		{K: "estimated_total", V: quality.PtQAddInt(controllable, fixed)}}
}

// SsStructCalibration is detect_calibration_gap(components, totals, baselines).
func SsStructCalibration(totals pyx.JsonObj, baselines []any) pyx.JsonObj {
	if len(baselines) == 0 {
		return pyx.JsonObj{{K: "has_data", V: false}, {K: "note", V: "No session baselines available for calibration."}}
	}
	var sum int64
	for _, b := range baselines {
		sum = quality.PtQAddInt(sum, SsStructObjVal(b.(pyx.JsonObj), "baseline_tokens").(int64))
	}
	n := int64(len(baselines))
	avg := pyx.I(sum).Float() / float64(n)
	est := SsStructObjVal(totals, "estimated_total").(int64)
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

// SsStructSessionBaselines is runtime.get_session_baselines(limit): the
// first usage of the newest session logs of the cwd's project dir.
func SsStructSessionBaselines(m *ssStructM, limit int) []any {
	out := []any{}
	dir, ok := m.FindProjectsDir(true)
	if !ok {
		return out
	}
	type entry struct {
		path  string
		mtime float64
	}
	var files []entry
	names, ok := SsStructListDir(dir)
	if !ok {
		return out // glob.glob swallows the OSError
	}
	for _, n := range names {
		// glob "*.jsonl": hidden names skipped, matched case-insensitively
		// (no non-ASCII character lowercases into ".jsonl").
		if strings.HasPrefix(n, ".") || len(n) < 6 || strings.ToLower(n[len(n)-6:]) != ".jsonl" {
			continue
		}
		p := SsStructNtJoin(dir, n)
		st, err := os.Stat(p)
		if err != nil {
			SsStructRaiseNow("OSError: getmtime") // the sort key raises (a dangling link)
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
		out = append(out, pyx.JsonObj{{K: "date", V: PtPyFromTimestampISO(mtime)}, {K: "baseline_tokens", V: first}})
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
			line, _ := SsStructDecode(raw)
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
	msg, ok := SsStructObjVal(d, "message").(pyx.JsonObj)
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
	return quality.PtQContextTokenCount(quality.PtQContextUsage(uo)), true
}

// ssStructModelMix is pricing._model_mix_shares(days=days).
func ssStructModelMix(c *SsCtx, days int) pyx.JsonObj {
	out := pyx.JsonObj{{K: "shares", V: pyx.JsonObj{}}, {K: "total_tokens", V: int64(0)}, {K: "days", V: int64(days)}}
	path, ok := c.Env.TrendsDB()
	if !ok {
		pyx.PtQFail("trends.db path this port cannot resolve")
	}
	if !quality.PtQExists(path) {
		return out
	}
	cutoff := SsMiscNow().AddDate(0, 0, -days).Format("2006-01-02")
	if !store.TrendsReadyOr(c.Env, "_model_mix_shares would run _init_trends_db on an unmigrated trends.db",
		store.TrendsSQLite|store.TrendsOSError) {
		return out // except (sqlite3.Error, OSError): pass
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		pyx.PtQFail("trends.db unreadable")
	}
	defer db.Close()
	cov, err := dbcore.SsStructActivityCoverage(db)
	if err != nil {
		return out // sqlite3.Error
	}
	out = quality.JsonObjSet(out, "activity_coverage", cov)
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
		total = quality.PtQAddInt(total, n)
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
		shares = quality.JsonObjSet(shares, model, pyx.I(toks[i]).Float()/pyx.I(total).Float())
	}
	out = quality.JsonObjSet(out, "shares", shares)
	out = quality.JsonObjSet(out, "total_tokens", total)
	return out
}
