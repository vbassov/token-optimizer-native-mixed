//go:build windows

package settings

// ss_struct_ledger_windows.go: structural_ledger.session_start_tick ->
// tick(SNAPSHOT_DIR, facade_snapshot(f), CLAUDE_DIR)
// (skills/token-optimizer/scripts/_measure/structural_ledger.py): itemize,
// snapshot_hash, capture_install_baseline (structural_baseline.json, O_EXCL,
// once), latest_view, load_trims_from, regrown / close_trim, detect_trims with
// backup_evidence, record_trim and the prefix_history.jsonl append when the
// itemized prefix changed.
//
// The tick is planned read-only first (every pyx.PtQFail happens before a
// write), then its writes run in Python's order. An exception tick lets
// escape (session_start_tick swallows it) is recorded as the point where the
// writes stop.

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	SsStructTrimsFile    = "structural_trims.jsonl"
	ssStructHistoryFile  = "prefix_history.jsonl"
	ssStructBaselineFile = "structural_baseline.json"
	ssStructMinTrim      = 20
)

var ssStructBackupPrefixes = []string{"skills-archived", "skills-deduped", "skills-archive-",
	"commands-archived", "commands-archive-", "token-optimizer-"}

// ssStructOSWriteNL is what "\n" becomes when Python writes it through a
// descriptor from os.open() without O_BINARY: the MSVCRT opens it in text
// mode, so write() turns every LF into CR LF.
const ssStructOSWriteNL = "\r\n"

// ---- itemize / hash ---------------------------------------------------------------------------

// ssStructItemize is itemize(components, CLAUDE_DIR, estimate_tokens_from_frontmatter).
func ssStructItemize(comps pyx.JsonObj, claude string) pyx.JsonObj {
	out := pyx.JsonObj{}
	tok := func(info pyx.JsonObj) int64 {
		v, _ := pyx.JsonObjGet(info, "tokens")
		n, _ := v.(int64)
		return n
	}
	str := func(info pyx.JsonObj, k string) string {
		v, _ := pyx.JsonObjGet(info, k)
		s, _ := v.(string)
		return s
	}
	for _, kv := range comps {
		info, ok := kv.V.(pyx.JsonObj)
		if !ok {
			continue
		}
		exists := pyx.PtQTruthy(SsStructObjVal(info, "exists"))
		switch {
		case kv.K == "claude_md_global" && exists:
			out = quality.JsonObjSet(out, kv.K, pyx.JsonObj{{K: "scope", V: "global"}, {K: "items", V: pyx.JsonObj{{K: "CLAUDE.md", V: tok(info)}}}})
		case kv.K == "claude_md_home" && exists:
			out = quality.JsonObjSet(out, kv.K, pyx.JsonObj{{K: "scope", V: "tree:" + UpsEncodeProjectDir(SsStructDirname(str(info, "path")))},
				{K: "items", V: pyx.JsonObj{{K: "CLAUDE.md", V: tok(info)}}}})
		case strings.HasPrefix(kv.K, "claude_md_project_") && exists:
			p := str(info, "path")
			d := SsStructDirname(p)
			if strings.HasSuffix(kv.K, "_dotclaude") {
				d = SsStructDirname(d)
			}
			out = quality.JsonObjSet(out, kv.K, pyx.JsonObj{{K: "scope", V: "tree:" + UpsEncodeProjectDir(d)},
				{K: "items", V: pyx.JsonObj{{K: SsStructBasename(p), V: tok(info)}}}})
		case kv.K == "memory_md" && exists && str(info, "path") != "":
			proj := SsStructBasename(SsStructDirname(SsStructDirname(str(info, "path"))))
			out = quality.JsonObjSet(out, kv.K, pyx.JsonObj{{K: "scope", V: "project:" + proj}, {K: "items", V: pyx.JsonObj{{K: "MEMORY.md", V: tok(info)}}}})
		}
	}
	names := func(comp string) []string {
		info, _ := SsStructObjVal(comps, comp).(pyx.JsonObj)
		l, _ := SsStructObjVal(info, "names").([]any)
		var outN []string
		for _, x := range l {
			outN = append(outN, x.(string))
		}
		return outN
	}
	detail, _ := SsStructObjVal(comps, "skills_detail").(pyx.JsonObj)
	skills := pyx.JsonObj{}
	for _, n := range names("skills") {
		d, _ := SsStructObjVal(detail, n).(pyx.JsonObj)
		ft, _ := SsStructObjVal(d, "frontmatter_tokens").(int64)
		skills = quality.JsonObjSet(skills, n, ft)
	}
	out = quality.JsonObjSet(out, "skills", pyx.JsonObj{{K: "scope", V: "global"}, {K: "items", V: skills}})
	for _, cs := range []string{"commands", "agents"} {
		items := pyx.JsonObj{}
		base := SsStructNtJoin(claude, cs)
		for _, n := range names(cs) {
			p := SsStructNtJoin(base, n+".md")
			var t int64
			if SsStructIsFile(p) {
				t = SsStructTokensFromFrontmatter(p)
			}
			items = quality.JsonObjSet(items, n, t)
		}
		out = quality.JsonObjSet(out, cs, pyx.JsonObj{{K: "scope", V: "global"}, {K: "items", V: items}})
	}
	rules, _ := SsStructObjVal(comps, "rules").(pyx.JsonObj)
	rItems := pyx.JsonObj{}
	files, _ := SsStructObjVal(rules, "files").([]any)
	for _, f := range files {
		fo := f.(pyx.JsonObj)
		n, _ := SsStructObjVal(fo, "name").(string)
		if n != "" {
			rItems = quality.JsonObjSet(rItems, n, tok(fo))
		}
	}
	out = quality.JsonObjSet(out, "rules", pyx.JsonObj{{K: "scope", V: "global"}, {K: "items", V: rItems}})
	for _, comp := range []string{"plugin_skills", "plugin_commands", "mcp_tools"} {
		info, _ := SsStructObjVal(comps, comp).(pyx.JsonObj)
		out = quality.JsonObjSet(out, comp, pyx.JsonObj{{K: "scope", V: "global"}, {K: "items", V: pyx.JsonObj{{K: "*", V: tok(info)}}}})
	}
	return out
}

func ssStructSHA1(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// ssStructSnapshotHash is snapshot_hash(items_by_component).
func ssStructSnapshotHash(snap pyx.JsonObj) string {
	return ssStructSHA1(pyx.JsonDumps(snap, true, true))[:16]
}

// SsStructTrimID is trim_id(source, scope, component, item, ts) for str parts.
func SsStructTrimID(parts ...string) string {
	return ssStructSHA1(strings.Join(parts, "|"))[:20]
}

// ---- the tick plan ---------------------------------------------------------------------------

// ssStructAction is one append the tick makes (path, the record).
type ssStructAction struct {
	path   string
	record pyx.JsonObj
}

type ssStructTickPlan struct {
	ts       string
	snapshot pyx.JsonObj
	stopped  bool // only the baseline capture runs (throttled)
	actions  []ssStructAction
}

// SsStructNowISO is now_iso(): UTC, seconds, "+00:00".
func SsStructNowISO(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05") + "+00:00"
}

// ssStructView is latest_view(): (component key, scope key) -> items.
type ssStructView map[string]any

func ssStructViewKey(comp, scopeKey string) string { return comp + "\x00" + scopeKey }

// ssStructLatestView is latest_view(data_dir).
func ssStructLatestView(rows []any) ssStructView {
	view := ssStructView{}
	for _, r := range rows {
		if ssStructSchemaKey(SsStructGet(r, "schema")) != "n1" {
			continue
		}
		cv := SsStructGet(r, "components")
		if !pyx.PtQTruthy(cv) {
			continue
		}
		cd, ok := cv.(pyx.JsonObj)
		if !ok {
			SsStructRaiseNow("AttributeError: items")
		}
		for _, kv := range cd {
			scope := SsStructGet(kv.V, "scope")
			items := SsStructGet(kv.V, "items")
			if !pyx.PtQTruthy(items) {
				items = pyx.JsonObj{}
			}
			view[ssStructViewKey(kv.K, SsStructKey(scope))] = items
		}
	}
	return view
}

// ssStructSchemaKey is the equality key of a schema value (lists and dicts
// compare unequal to 1 without raising).
func ssStructSchemaKey(v any) string {
	switch v.(type) {
	case []any, pyx.JsonObj:
		return "x"
	}
	return SsStructKey(v)
}

// ssStructTrim is one load_trims entry.
type ssStructTrim struct {
	Row      pyx.JsonObj
	IdKey    string
	Id       any
	ClosedAt any
	tokens   int64
}

// SsStructLoadTrims is load_trims_from(rows).
func SsStructLoadTrims(rows []any) []ssStructTrim {
	voided := map[string]bool{}
	for _, r := range rows {
		if SsStructGet(r, "kind") == "void" {
			if b := SsStructGet(r, "batch"); pyx.PtQTruthy(b) {
				voided[SsStructKey(b)] = true
			}
		}
	}
	type closeRec struct {
		e      float64
		ts     any
		reason any
	}
	closes := map[string]closeRec{}
	for _, r := range rows {
		if SsStructGet(r, "kind") != "close" {
			continue
		}
		tid := SsStructGet(r, "trim_id")
		if !pyx.PtQTruthy(tid) {
			continue
		}
		ts := SsStructGet(r, "ts")
		e, has, _ := SsStructuralToEpoch(ts)
		if !has {
			continue
		}
		k := SsStructKey(tid)
		if c, ok := closes[k]; !ok || e < c.e {
			closes[k] = closeRec{e, ts, SsStructGet(r, "reason")}
		}
	}
	var out []ssStructTrim
	seen := map[string]bool{}
	for _, r := range rows {
		if SsStructGet(r, "kind") != "trim" {
			continue
		}
		idk := SsStructKey(SsStructGet(r, "id"))
		if seen[idk] {
			continue
		}
		seen[idk] = true
		if b := SsStructGet(r, "batch"); pyx.PtQTruthy(b) && voided[SsStructKey(b)] {
			continue
		}
		row := r.(pyx.JsonObj)
		if _, has, _ := SsStructuralToEpoch(SsStructObjVal(row, "ts")); !has {
			continue
		}
		id := SsStructItem(row, "id")
		t := ssStructTrim{Row: row, IdKey: SsStructKey(id), Id: id}
		if c, ok := closes[t.IdKey]; ok {
			t.ClosedAt = c.ts
		}
		before := SsStructInt(SsStructItem(row, "tokens_before"))
		after := SsStructInt(SsStructItem(row, "tokens_after"))
		t.tokens = before - after
		out = append(out, t)
	}
	return out
}

// ssStructEvidence is backup_evidence(claude_dir, component, item, scope).
func ssStructEvidence(claude, comp, item, scope string) string {
	base := SsStructNtJoin(claude, "_backups")
	dirs, ok := SsStructListDir(base)
	if !ok {
		return ""
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	names := []string{item, item + ".md", item + ".SKILL.md"}
	if comp == "memory_md" && strings.HasPrefix(scope, "project:") {
		names = []string{"MEMORY-" + scope[len("project:"):] + ".md"}
	}
	for _, d := range dirs {
		ok := false
		for _, p := range ssStructBackupPrefixes {
			if strings.HasPrefix(d, p) {
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		root := SsStructNtJoin(base, d)
		for _, sub := range []string{"", "skill-descriptions", "commands"} {
			for _, n := range names {
				p := SsStructNtJoin(SsStructNtJoin(root, sub), n)
				if SsStructExists(p) || SsStructIsLink(p) {
					return p
				}
			}
		}
	}
	return ""
}

var ssStructTierBySource = map[string]string{"audit_action": "measured", "detected": "unattributed"}

// SsStructMakeTrim is make_trim(..., origin="snapshot_diff").
func SsStructMakeTrim(comp, item, scope string, before, after int64, ts, src, ev string) pyx.JsonObj {
	return pyx.JsonObj{
		{K: "kind", V: "trim"}, {K: "schema", V: int64(1)}, {K: "component", V: comp}, {K: "item", V: item}, {K: "scope", V: scope},
		{K: "tokens_before", V: before}, {K: "tokens_after", V: after}, {K: "ts", V: ts}, {K: "source", V: src},
		{K: "tier", V: ssStructTierBySource[src]}, {K: "evidence", V: ev}, {K: "origin", V: "snapshot_diff"},
		{K: "batch", V: ""}, {K: "note", V: ""}, {K: "id", V: SsStructTrimID(src, scope, comp, item, ts)},
	}
}

// ssStructDetect is detect_trims(prev_view, new_snapshot, ts, claude_dir, open_keys).
func ssStructDetect(view ssStructView, snap pyx.JsonObj, ts, claude string, open map[string]bool) []pyx.JsonObj {
	var out []pyx.JsonObj
	for _, kv := range snap {
		entry := kv.V.(pyx.JsonObj)
		scope := SsStructObjVal(entry, "scope").(string)
		oldV, ok := view[ssStructViewKey(kv.K, SsStructKey(scope))]
		if !ok {
			continue
		}
		newItems := SsStructObjVal(entry, "items").(pyx.JsonObj)
		// `UNITEMIZED in old_items or UNITEMIZED in new_items`: old_items is
		// any truthy JSON value of the history line.
		oldStar := false
		switch x := oldV.(type) {
		case pyx.JsonObj:
			_, oldStar = pyx.JsonObjGet(x, "*")
		case string:
			oldStar = strings.Contains(x, "*")
		case []any:
			for _, e := range x {
				if e == "*" {
					oldStar = true
					break
				}
			}
		default:
			SsStructRaiseNow("TypeError: argument is not iterable")
		}
		if oldStar {
			continue
		}
		if _, has := pyx.JsonObjGet(newItems, "*"); has {
			continue
		}
		old, isDict := oldV.(pyx.JsonObj)
		if !isDict {
			SsStructRaiseNow("AttributeError: items") // old_items.items()
		}
		var appeared []int64
		for _, n := range newItems {
			if _, has := pyx.JsonObjGet(old, n.K); !has {
				appeared = append(appeared, n.V.(int64))
			}
		}
		for _, it := range old {
			var after int64
			nv, inNew := pyx.JsonObjGet(newItems, it.K)
			if inNew {
				after = nv.(int64)
			}
			before := SsStructInt(it.V)
			if before-after < ssStructMinTrim || open[ssStructViewKey(kv.K, it.K)+"\x00"+scope] {
				continue
			}
			if !inNew {
				renamed := false
				lim := max(int64(10), ssStructFloorDiv(before, 10))
				for _, v := range appeared {
					d := v - before
					if d < 0 {
						d = -d
					}
					if d <= lim {
						renamed = true
						break
					}
				}
				if renamed {
					continue // renamed, not trimmed
				}
			}
			ev := ssStructEvidence(claude, kv.K, it.K, scope)
			src := "detected"
			if ev != "" {
				src = "audit_action"
			}
			out = append(out, SsStructMakeTrim(kv.K, it.K, scope, before, after, ts, src, ev))
		}
	}
	return out
}

// ssStructPlanTick plans tick(data_dir, snapshot, claude_dir) after the
// baseline capture. A raise stops the plan where Python stops writing.
func ssStructPlanTick(snapDir, claude string, snapshot pyx.JsonObj, now time.Time) *ssStructTickPlan {
	p := &ssStructTickPlan{ts: SsStructNowISO(now), snapshot: snapshot}
	histPath := filepath.Join(snapDir, ssStructHistoryFile)
	trimsPath := filepath.Join(snapDir, SsStructTrimsFile)
	last, has, ok := SsStructuralLastEpoch(histPath)
	if !ok {
		p.stopped = true // the UnicodeDecodeError / AttributeError tick lets escape
		return p
	}
	nowE, _, _ := SsStructuralToEpoch(p.ts)
	if has && nowE-last < SsStructuralIntervalS {
		p.stopped = true
		return p
	}
	SsStructCatch(func() {
		histRows := SsStructReadJSONL(histPath)
		view := ssStructLatestView(histRows)
		h := ssStructSnapshotHash(snapshot)
		trimRows := SsStructReadJSONL(trimsPath)
		trims := SsStructLoadTrims(trimRows)
		var openT []ssStructTrim
		for _, t := range trims {
			if !pyx.PtQTruthy(t.ClosedAt) {
				openT = append(openT, t)
			}
		}
		closed := map[string]bool{}
		for _, t := range openT {
			compV := SsStructItem(t.Row, "component")
			ck := SsStructKey(compV)
			var entry pyx.JsonObj
			if cs, ok := compV.(string); ok && strings.HasPrefix(ck, "s") {
				entry, _ = SsStructObjVal(snapshot, cs).(pyx.JsonObj)
			}
			if len(entry) == 0 {
				continue
			}
			scopeV := SsStructItem(t.Row, "scope")
			if s, ok := scopeV.(string); !ok || SsStructObjVal(entry, "scope") != s {
				continue
			}
			items := SsStructObjVal(entry, "items").(pyx.JsonObj)
			itemV := SsStructObjVal(t.Row, "item")
			ik := SsStructKey(itemV)
			if itemV == "*" || !strings.HasPrefix(ik, "s") {
				continue
			}
			cur, has := pyx.JsonObjGet(items, itemV.(string))
			if !has {
				continue
			}
			after := SsStructInt(SsStructItem(t.Row, "tokens_after"))
			if cur.(int64) >= after+max(int64(1), ssStructFloorDiv(t.tokens, 2)) {
				p.actions = append(p.actions, ssStructAction{trimsPath, pyx.JsonObj{{K: "kind", V: "close"}, {K: "trim_id", V: t.Id},
					{K: "ts", V: p.ts}, {K: "reason", V: "item restored"}}})
				closed[t.IdKey] = true
			}
		}
		open := map[string]bool{}
		for _, t := range openT {
			if closed[t.IdKey] {
				continue
			}
			c := SsStructKey(SsStructItem(t.Row, "component"))
			i := SsStructKey(SsStructItem(t.Row, "item"))
			s := SsStructKey(SsStructItem(t.Row, "scope"))
			if strings.HasPrefix(c, "s") && strings.HasPrefix(i, "s") && strings.HasPrefix(s, "s") {
				open[ssStructViewKey(c[1:], i[1:])+"\x00"+s[1:]] = true
			}
		}
		existing := map[string]bool{}
		for _, r := range trimRows {
			if SsStructGet(r, "kind") == "trim" {
				if id, ok := SsStructGet(r, "id").(string); ok {
					existing[id] = true
				}
			}
		}
		for _, t := range ssStructDetect(view, snapshot, p.ts, claude, open) {
			id := SsStructObjVal(t, "id").(string)
			if existing[id] {
				continue
			}
			existing[id] = true
			p.actions = append(p.actions, ssStructAction{trimsPath, t})
		}
		if len(histRows) == 0 || SsStructGet(histRows[len(histRows)-1], "hash") != h {
			p.actions = append(p.actions, ssStructAction{histPath, pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "ts", V: p.ts},
				{K: "hash", V: h}, {K: "components", V: snapshot}}})
		}
	})
	return p
}

// ---- writes ---------------------------------------------------------------------------------

// ssStructCaptureInstallBaseline is capture_install_baseline: the file is
// written once (O_EXCL); false when it exists; an OSError raises.
func ssStructCaptureInstallBaseline(dir string, snapshot pyx.JsonObj, ts string) error {
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, ssStructBaselineFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil
		}
		return err
	}
	body := pyx.JsonDumps(pyx.JsonObj{{K: "schema", V: int64(1)}, {K: "ts", V: ts}, {K: "components", V: snapshot}, {K: "immutable", V: true}}, true, false)
	_, err = f.WriteString(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// SsStructAppend is _append(path, record): one sort_keys line through a
// text-mode os.open descriptor.
func SsStructAppend(path string, record pyx.JsonObj) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(pyx.JsonDumps(record, true, true) + ssStructOSWriteNL)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// SsStructTick is session_start_tick() once its throttle says a tick is due
// (ssStructuralTickDue). It returns the measured components for the
// pristine capture (raised=true: measure_components raised).
func SsStructTick(c *SsCtx) (comps pyx.JsonObj, raised bool) {
	m := NewSSStructM(c)
	if m == nil {
		return nil, true
	}
	if SsStructCatch(func() { comps = m.Measure() }) {
		return nil, true
	}
	snapshot := ssStructItemize(comps, m.claude)
	plan := ssStructPlanTick(c.Snap, m.claude, snapshot, SsMiscNow())
	if err := ssStructCaptureInstallBaseline(c.Snap, snapshot, plan.ts); err != nil {
		return comps, false // the OSError ends the tick
	}
	if plan.stopped {
		return comps, false
	}
	for _, a := range plan.actions {
		if SsStructAppend(a.path, a.record) != nil {
			break
		}
	}
	return comps, false
}
