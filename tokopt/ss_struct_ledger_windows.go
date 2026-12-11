//go:build windows

package main

// ss_struct_ledger_windows.go: structural_ledger.session_start_tick ->
// tick(SNAPSHOT_DIR, facade_snapshot(f), CLAUDE_DIR)
// (skills/token-optimizer/scripts/_measure/structural_ledger.py): itemize,
// snapshot_hash, capture_install_baseline (structural_baseline.json, O_EXCL,
// once), latest_view, load_trims_from, regrown / close_trim, detect_trims with
// backup_evidence, record_trim and the prefix_history.jsonl append when the
// itemized prefix changed.
//
// The tick is planned read-only first (every ptQFail happens before a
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
)

const (
	ssStructTrimsFile    = "structural_trims.jsonl"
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
func ssStructItemize(comps jsonObj, claude string) jsonObj {
	out := jsonObj{}
	tok := func(info jsonObj) int64 {
		v, _ := jsonObjGet(info, "tokens")
		n, _ := v.(int64)
		return n
	}
	str := func(info jsonObj, k string) string {
		v, _ := jsonObjGet(info, k)
		s, _ := v.(string)
		return s
	}
	for _, kv := range comps {
		info, ok := kv.v.(jsonObj)
		if !ok {
			continue
		}
		exists := ptQTruthy(ssStructObjVal(info, "exists"))
		switch {
		case kv.k == "claude_md_global" && exists:
			out = jsonObjSet(out, kv.k, jsonObj{{"scope", "global"}, {"items", jsonObj{{"CLAUDE.md", tok(info)}}}})
		case kv.k == "claude_md_home" && exists:
			out = jsonObjSet(out, kv.k, jsonObj{{"scope", "tree:" + upsEncodeProjectDir(ssStructDirname(str(info, "path")))},
				{"items", jsonObj{{"CLAUDE.md", tok(info)}}}})
		case strings.HasPrefix(kv.k, "claude_md_project_") && exists:
			p := str(info, "path")
			d := ssStructDirname(p)
			if strings.HasSuffix(kv.k, "_dotclaude") {
				d = ssStructDirname(d)
			}
			out = jsonObjSet(out, kv.k, jsonObj{{"scope", "tree:" + upsEncodeProjectDir(d)},
				{"items", jsonObj{{ssStructBasename(p), tok(info)}}}})
		case kv.k == "memory_md" && exists && str(info, "path") != "":
			proj := ssStructBasename(ssStructDirname(ssStructDirname(str(info, "path"))))
			out = jsonObjSet(out, kv.k, jsonObj{{"scope", "project:" + proj}, {"items", jsonObj{{"MEMORY.md", tok(info)}}}})
		}
	}
	names := func(comp string) []string {
		info, _ := ssStructObjVal(comps, comp).(jsonObj)
		l, _ := ssStructObjVal(info, "names").([]any)
		var outN []string
		for _, x := range l {
			outN = append(outN, x.(string))
		}
		return outN
	}
	detail, _ := ssStructObjVal(comps, "skills_detail").(jsonObj)
	skills := jsonObj{}
	for _, n := range names("skills") {
		d, _ := ssStructObjVal(detail, n).(jsonObj)
		ft, _ := ssStructObjVal(d, "frontmatter_tokens").(int64)
		skills = jsonObjSet(skills, n, ft)
	}
	out = jsonObjSet(out, "skills", jsonObj{{"scope", "global"}, {"items", skills}})
	for _, cs := range []string{"commands", "agents"} {
		items := jsonObj{}
		base := ssStructNtJoin(claude, cs)
		for _, n := range names(cs) {
			p := ssStructNtJoin(base, n+".md")
			var t int64
			if ssStructIsFile(p) {
				t = ssStructTokensFromFrontmatter(p)
			}
			items = jsonObjSet(items, n, t)
		}
		out = jsonObjSet(out, cs, jsonObj{{"scope", "global"}, {"items", items}})
	}
	rules, _ := ssStructObjVal(comps, "rules").(jsonObj)
	rItems := jsonObj{}
	files, _ := ssStructObjVal(rules, "files").([]any)
	for _, f := range files {
		fo := f.(jsonObj)
		n, _ := ssStructObjVal(fo, "name").(string)
		if n != "" {
			rItems = jsonObjSet(rItems, n, tok(fo))
		}
	}
	out = jsonObjSet(out, "rules", jsonObj{{"scope", "global"}, {"items", rItems}})
	for _, comp := range []string{"plugin_skills", "plugin_commands", "mcp_tools"} {
		info, _ := ssStructObjVal(comps, comp).(jsonObj)
		out = jsonObjSet(out, comp, jsonObj{{"scope", "global"}, {"items", jsonObj{{"*", tok(info)}}}})
	}
	return out
}

func ssStructSHA1(s string) string {
	h := sha1.Sum([]byte(s))
	return hex.EncodeToString(h[:])
}

// ssStructSnapshotHash is snapshot_hash(items_by_component).
func ssStructSnapshotHash(snap jsonObj) string {
	return ssStructSHA1(jsonDumps(snap, true, true))[:16]
}

// ssStructTrimID is trim_id(source, scope, component, item, ts) for str parts.
func ssStructTrimID(parts ...string) string {
	return ssStructSHA1(strings.Join(parts, "|"))[:20]
}

// ---- the tick plan ---------------------------------------------------------------------------

// ssStructAction is one append the tick makes (path, the record).
type ssStructAction struct {
	path   string
	record jsonObj
}

type ssStructTickPlan struct {
	ts       string
	snapshot jsonObj
	stopped  bool // only the baseline capture runs (throttled)
	actions  []ssStructAction
}

// ssStructNowISO is now_iso(): UTC, seconds, "+00:00".
func ssStructNowISO(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05") + "+00:00"
}

// ssStructView is latest_view(): (component key, scope key) -> items.
type ssStructView map[string]any

func ssStructViewKey(comp, scopeKey string) string { return comp + "\x00" + scopeKey }

// ssStructLatestView is latest_view(data_dir).
func ssStructLatestView(rows []any) ssStructView {
	view := ssStructView{}
	for _, r := range rows {
		if ssStructSchemaKey(ssStructGet(r, "schema")) != "n1" {
			continue
		}
		cv := ssStructGet(r, "components")
		if !ptQTruthy(cv) {
			continue
		}
		cd, ok := cv.(jsonObj)
		if !ok {
			ssStructRaiseNow("AttributeError: items")
		}
		for _, kv := range cd {
			scope := ssStructGet(kv.v, "scope")
			items := ssStructGet(kv.v, "items")
			if !ptQTruthy(items) {
				items = jsonObj{}
			}
			view[ssStructViewKey(kv.k, ssStructKey(scope))] = items
		}
	}
	return view
}

// ssStructSchemaKey is the equality key of a schema value (lists and dicts
// compare unequal to 1 without raising).
func ssStructSchemaKey(v any) string {
	switch v.(type) {
	case []any, jsonObj:
		return "x"
	}
	return ssStructKey(v)
}

// ssStructTrim is one load_trims entry.
type ssStructTrim struct {
	row      jsonObj
	idKey    string
	id       any
	closedAt any
	tokens   int64
}

// ssStructLoadTrims is load_trims_from(rows).
func ssStructLoadTrims(rows []any) []ssStructTrim {
	voided := map[string]bool{}
	for _, r := range rows {
		if ssStructGet(r, "kind") == "void" {
			if b := ssStructGet(r, "batch"); ptQTruthy(b) {
				voided[ssStructKey(b)] = true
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
		if ssStructGet(r, "kind") != "close" {
			continue
		}
		tid := ssStructGet(r, "trim_id")
		if !ptQTruthy(tid) {
			continue
		}
		ts := ssStructGet(r, "ts")
		e, has, _ := ssStructuralToEpoch(ts)
		if !has {
			continue
		}
		k := ssStructKey(tid)
		if c, ok := closes[k]; !ok || e < c.e {
			closes[k] = closeRec{e, ts, ssStructGet(r, "reason")}
		}
	}
	var out []ssStructTrim
	seen := map[string]bool{}
	for _, r := range rows {
		if ssStructGet(r, "kind") != "trim" {
			continue
		}
		idk := ssStructKey(ssStructGet(r, "id"))
		if seen[idk] {
			continue
		}
		seen[idk] = true
		if b := ssStructGet(r, "batch"); ptQTruthy(b) && voided[ssStructKey(b)] {
			continue
		}
		row := r.(jsonObj)
		if _, has, _ := ssStructuralToEpoch(ssStructObjVal(row, "ts")); !has {
			continue
		}
		id := ssStructItem(row, "id")
		t := ssStructTrim{row: row, idKey: ssStructKey(id), id: id}
		if c, ok := closes[t.idKey]; ok {
			t.closedAt = c.ts
		}
		before := ssStructInt(ssStructItem(row, "tokens_before"))
		after := ssStructInt(ssStructItem(row, "tokens_after"))
		t.tokens = before - after
		out = append(out, t)
	}
	return out
}

// ssStructEvidence is backup_evidence(claude_dir, component, item, scope).
func ssStructEvidence(claude, comp, item, scope string) string {
	base := ssStructNtJoin(claude, "_backups")
	dirs, ok := ssStructListDir(base)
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
		root := ssStructNtJoin(base, d)
		for _, sub := range []string{"", "skill-descriptions", "commands"} {
			for _, n := range names {
				p := ssStructNtJoin(ssStructNtJoin(root, sub), n)
				if ssStructExists(p) || ssStructIsLink(p) {
					return p
				}
			}
		}
	}
	return ""
}

var ssStructTierBySource = map[string]string{"audit_action": "measured", "detected": "unattributed"}

// ssStructMakeTrim is make_trim(..., origin="snapshot_diff").
func ssStructMakeTrim(comp, item, scope string, before, after int64, ts, src, ev string) jsonObj {
	return jsonObj{
		{"kind", "trim"}, {"schema", int64(1)}, {"component", comp}, {"item", item}, {"scope", scope},
		{"tokens_before", before}, {"tokens_after", after}, {"ts", ts}, {"source", src},
		{"tier", ssStructTierBySource[src]}, {"evidence", ev}, {"origin", "snapshot_diff"},
		{"batch", ""}, {"note", ""}, {"id", ssStructTrimID(src, scope, comp, item, ts)},
	}
}

// ssStructDetect is detect_trims(prev_view, new_snapshot, ts, claude_dir, open_keys).
func ssStructDetect(view ssStructView, snap jsonObj, ts, claude string, open map[string]bool) []jsonObj {
	var out []jsonObj
	for _, kv := range snap {
		entry := kv.v.(jsonObj)
		scope := ssStructObjVal(entry, "scope").(string)
		oldV, ok := view[ssStructViewKey(kv.k, ssStructKey(scope))]
		if !ok {
			continue
		}
		newItems := ssStructObjVal(entry, "items").(jsonObj)
		// `UNITEMIZED in old_items or UNITEMIZED in new_items`: old_items is
		// any truthy JSON value of the history line.
		oldStar := false
		switch x := oldV.(type) {
		case jsonObj:
			_, oldStar = jsonObjGet(x, "*")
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
			ssStructRaiseNow("TypeError: argument is not iterable")
		}
		if oldStar {
			continue
		}
		if _, has := jsonObjGet(newItems, "*"); has {
			continue
		}
		old, isDict := oldV.(jsonObj)
		if !isDict {
			ssStructRaiseNow("AttributeError: items") // old_items.items()
		}
		var appeared []int64
		for _, n := range newItems {
			if _, has := jsonObjGet(old, n.k); !has {
				appeared = append(appeared, n.v.(int64))
			}
		}
		for _, it := range old {
			var after int64
			nv, inNew := jsonObjGet(newItems, it.k)
			if inNew {
				after = nv.(int64)
			}
			before := ssStructInt(it.v)
			if before-after < ssStructMinTrim || open[ssStructViewKey(kv.k, it.k)+"\x00"+scope] {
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
			ev := ssStructEvidence(claude, kv.k, it.k, scope)
			src := "detected"
			if ev != "" {
				src = "audit_action"
			}
			out = append(out, ssStructMakeTrim(kv.k, it.k, scope, before, after, ts, src, ev))
		}
	}
	return out
}

// ssStructPlanTick plans tick(data_dir, snapshot, claude_dir) after the
// baseline capture. A raise stops the plan where Python stops writing.
func ssStructPlanTick(snapDir, claude string, snapshot jsonObj, now time.Time) *ssStructTickPlan {
	p := &ssStructTickPlan{ts: ssStructNowISO(now), snapshot: snapshot}
	histPath := filepath.Join(snapDir, ssStructHistoryFile)
	trimsPath := filepath.Join(snapDir, ssStructTrimsFile)
	last, has, ok := ssStructuralLastEpoch(histPath)
	if !ok {
		p.stopped = true // the UnicodeDecodeError / AttributeError tick lets escape
		return p
	}
	nowE, _, _ := ssStructuralToEpoch(p.ts)
	if has && nowE-last < ssStructuralIntervalS {
		p.stopped = true
		return p
	}
	ssStructCatch(func() {
		histRows := ssStructReadJSONL(histPath)
		view := ssStructLatestView(histRows)
		h := ssStructSnapshotHash(snapshot)
		trimRows := ssStructReadJSONL(trimsPath)
		trims := ssStructLoadTrims(trimRows)
		var openT []ssStructTrim
		for _, t := range trims {
			if !ptQTruthy(t.closedAt) {
				openT = append(openT, t)
			}
		}
		closed := map[string]bool{}
		for _, t := range openT {
			compV := ssStructItem(t.row, "component")
			ck := ssStructKey(compV)
			var entry jsonObj
			if cs, ok := compV.(string); ok && strings.HasPrefix(ck, "s") {
				entry, _ = ssStructObjVal(snapshot, cs).(jsonObj)
			}
			if len(entry) == 0 {
				continue
			}
			scopeV := ssStructItem(t.row, "scope")
			if s, ok := scopeV.(string); !ok || ssStructObjVal(entry, "scope") != s {
				continue
			}
			items := ssStructObjVal(entry, "items").(jsonObj)
			itemV := ssStructObjVal(t.row, "item")
			ik := ssStructKey(itemV)
			if itemV == "*" || !strings.HasPrefix(ik, "s") {
				continue
			}
			cur, has := jsonObjGet(items, itemV.(string))
			if !has {
				continue
			}
			after := ssStructInt(ssStructItem(t.row, "tokens_after"))
			if cur.(int64) >= after+max(int64(1), ssStructFloorDiv(t.tokens, 2)) {
				p.actions = append(p.actions, ssStructAction{trimsPath, jsonObj{{"kind", "close"}, {"trim_id", t.id},
					{"ts", p.ts}, {"reason", "item restored"}}})
				closed[t.idKey] = true
			}
		}
		open := map[string]bool{}
		for _, t := range openT {
			if closed[t.idKey] {
				continue
			}
			c := ssStructKey(ssStructItem(t.row, "component"))
			i := ssStructKey(ssStructItem(t.row, "item"))
			s := ssStructKey(ssStructItem(t.row, "scope"))
			if strings.HasPrefix(c, "s") && strings.HasPrefix(i, "s") && strings.HasPrefix(s, "s") {
				open[ssStructViewKey(c[1:], i[1:])+"\x00"+s[1:]] = true
			}
		}
		existing := map[string]bool{}
		for _, r := range trimRows {
			if ssStructGet(r, "kind") == "trim" {
				if id, ok := ssStructGet(r, "id").(string); ok {
					existing[id] = true
				}
			}
		}
		for _, t := range ssStructDetect(view, snapshot, p.ts, claude, open) {
			id := ssStructObjVal(t, "id").(string)
			if existing[id] {
				continue
			}
			existing[id] = true
			p.actions = append(p.actions, ssStructAction{trimsPath, t})
		}
		if len(histRows) == 0 || ssStructGet(histRows[len(histRows)-1], "hash") != h {
			p.actions = append(p.actions, ssStructAction{histPath, jsonObj{{"schema", int64(1)}, {"ts", p.ts},
				{"hash", h}, {"components", snapshot}}})
		}
	})
	return p
}

// ---- writes ---------------------------------------------------------------------------------

// ssStructCaptureInstallBaseline is capture_install_baseline: the file is
// written once (O_EXCL); false when it exists; an OSError raises.
func ssStructCaptureInstallBaseline(dir string, snapshot jsonObj, ts string) error {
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
	body := jsonDumps(jsonObj{{"schema", int64(1)}, {"ts", ts}, {"components", snapshot}, {"immutable", true}}, true, false)
	_, err = f.WriteString(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ssStructAppend is _append(path, record): one sort_keys line through a
// text-mode os.open descriptor.
func ssStructAppend(path string, record jsonObj) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(jsonDumps(record, true, true) + ssStructOSWriteNL)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// ssStructTick is session_start_tick() once its throttle says a tick is due
// (ssStructuralTickDue). It returns the measured components for the
// pristine capture (raised=true: measure_components raised).
func ssStructTick(c *ssCtx) (comps jsonObj, raised bool) {
	m := newSSStructM(c)
	if m == nil {
		return nil, true
	}
	if ssStructCatch(func() { comps = m.measure() }) {
		return nil, true
	}
	snapshot := ssStructItemize(comps, m.claude)
	plan := ssStructPlanTick(c.snap, m.claude, snapshot, ssMiscNow())
	if err := ssStructCaptureInstallBaseline(c.snap, snapshot, plan.ts); err != nil {
		return comps, false // the OSError ends the tick
	}
	if plan.stopped {
		return comps, false
	}
	for _, a := range plan.actions {
		if ssStructAppend(a.path, a.record) != nil {
			break
		}
	}
	return comps, false
}
