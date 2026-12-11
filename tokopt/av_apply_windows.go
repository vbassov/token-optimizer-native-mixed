//go:build windows

package main

// av_apply_windows.go: `tokopt apply-safe [--json] [--yes] [--token T] [--only IDS]
// [--undo RECEIPT] [--list]` (apply_safe.main / apply / undo / _receipts /
// _append_receipt / _archive_paths / _intent / _restore_settings_format, the
// selected-items path of dashboard.plugin_cleanup, dashboard._manage_skill /
// _manage_mcp with their printed lines, daemon._backup_settings_file).
//
// Output is buffered, except that the plan is written out before the terminal
// question. Anything this port cannot judge before the first write hands off
// (exit 75). From the first write on (the settings backup, or the first
// mutation of an undo) nothing hands off: a case this port cannot judge inside
// an item's try is that item's exception, and one outside it is poc_commands'
// "failed (...)" line.

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

func runApplySafe(args []string) int { return avRun(args, avApplySafe) }

type avApplyRun struct {
	x     *avCtx
	wrote bool // the first write happened: no hand-off from here on
}

// avPanicName is the exception class a panic stands for once a hand-off is
// no longer possible.
func avPanicName(p any) string {
	switch e := p.(type) {
	case avExc:
		return e.name
	case dbcore.SsStructRaise:
		return dbcore.AvExcClass(e.What)
	}
	return "RuntimeError"
}

func avApplySafe(x *avCtx, args []string) (code int) {
	r := &avApplyRun{x: x}
	defer func() {
		if p := recover(); p != nil {
			if !r.wrote {
				panic(p) // avRun: hand off, nothing printed
			}
			x.c.Print("Token Optimizer: apply-safe failed (" + avPanicName(p) + ").")
			code = 1
		}
	}()
	return avApplyRunMain(r, args)
}

// try runs fn as `try: ... except Exception as exc:`: the class name, "" when
// fn returned. Before the first write a hand-off goes on up.
func try(r *avApplyRun, fn func()) (exc string) {
	defer func() {
		if p := recover(); p != nil {
			if !r.wrote {
				panic(p)
			}
			exc = "RuntimeError" // past the first write nothing hands off
		}
	}()
	return avCatch(fn)
}

// ---- argparse ------------------------------------------------------------------------------

type avApplyOpts struct {
	json, yes, list bool
	token, only     *string
	undo            *string
}

const (
	avApplyUsage = "usage: measure.py apply-safe [-h] [--json] [--yes] [--token TOKEN]\n" +
		"                             [--only ONLY] [--undo UNDO] [--list]"
	avApplyHelp = avApplyUsage + "\n\noptions:\n  -h, --help     show this help message and exit\n" +
		"  --json\n  --yes\n  --token TOKEN\n  --only ONLY\n  --undo UNDO\n  --list"
)

var avNegativeNumber = pyx.LazyRe(`^-(\d+|\d*\.\d+)$`)

// avApplyArgs is the argparse parser: help is -h, problem the text argparse puts
// after "error: ".
func avApplyArgs(args []string) (o avApplyOpts, help bool, problem string) {
	names := []string{"json", "yes", "token", "only", "undo", "list", "help"}
	var extra []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-h") {
			return o, true, ""
		}
		if a == "--" {
			extra = append(extra, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") {
			extra = append(extra, a)
			continue
		}
		key, val, hasVal := strings.Cut(a[2:], "=")
		var name string
		for _, n := range names {
			if key != "" && strings.HasPrefix(n, key) {
				name = n // no two names share a first letter
			}
		}
		switch name {
		case "json", "yes", "list", "help":
			if hasVal {
				return o, false, "argument --" + name + ": ignored explicit argument '" + val + "'"
			}
			if name == "help" {
				return o, true, ""
			}
			switch name {
			case "json":
				o.json = true
			case "yes":
				o.yes = true
			default:
				o.list = true
			}
		case "token", "only", "undo":
			if !hasVal {
				if i+1 >= len(args) || (len(args[i+1]) > 1 && args[i+1][0] == '-' && !avNegativeNumber().MatchString(args[i+1])) {
					return o, false, "argument --" + name + ": expected one argument"
				}
				i++
				val = args[i]
			}
			v := val
			switch name {
			case "token":
				o.token = &v
			case "only":
				o.only = &v
			default:
				o.undo = &v
			}
		default:
			extra = append(extra, a)
		}
	}
	if len(extra) > 0 {
		return o, false, "unrecognized arguments: " + strings.Join(extra, " ")
	}
	return o, false, ""
}

// ---- main ----------------------------------------------------------------------------------

func avApplyRunMain(r *avApplyRun, args []string) int {
	c := r.x.c
	o, help, problem := avApplyArgs(args)
	if help {
		c.Print(keepwarm.McCmdText(c.Plan.Root, avApplyHelp))
		return 0
	}
	if problem != "" {
		c.Warn(keepwarm.McCmdText(c.Plan.Root, avApplyUsage+"\nmeasure.py apply-safe: error: ") + problem + "\n")
		return 2
	}
	if o.list {
		c.Print(quality.JsonDumpsIndent(avItemsAny(avReceipts(r.x)), true))
		return 0
	}
	if o.undo != nil && *o.undo != "" {
		result := undo(r, *o.undo)
		c.Print(quality.JsonDumpsIndent(result, true))
		if pyx.PtQTruthy(pyx.PtQGet(result, "ok", nil)) {
			return 0
		}
		return 1
	}
	var plan pyx.JsonObj
	if avCatch(func() { plan = avBuildPlan(r.x) }) != "" { // `except Exception` around build_plan
		c.Print("Could not build a safe plan from the available history.")
		return 1
	}
	items := avPlanItems(plan)
	if o.only != nil && *o.only != "" {
		requested := strings.Split(*o.only, ",")
		available := map[string]bool{}
		for _, it := range items {
			if id, ok := pyx.PtQGet(it, "id", nil).(string); ok {
				available[id] = true
			}
		}
		seen := map[string]bool{}
		bad := false
		for _, id := range requested {
			if seen[id] || !available[id] {
				bad = true
			}
			seen[id] = true
		}
		if bad {
			c.Print("One or more requested items are not in the current plan.")
			return 1
		}
		var kept []pyx.JsonObj
		for _, it := range items {
			if id, _ := pyx.PtQGet(it, "id", nil).(string); seen[id] {
				kept = append(kept, it)
			}
		}
		items = kept
		plan = quality.JsonObjSet(plan, "items", avItemsAny(items))
		plan = quality.JsonObjSet(plan, "total_net_usd_month", avTotalNet(items))
		plan = quality.JsonObjSet(plan, "token", avPlanToken(items))
	}
	if o.json {
		c.Print(quality.JsonDumpsIndent(plan, true))
	} else {
		for _, it := range items {
			value := pyx.PtQGet(it, "net_usd_month", nil)
			amount := "unpriced"
			if value != nil {
				amount = "$" + dbDetectFixed(avFloatOf(value), 2) + "/month"
			}
			c.Print(pyx.PtQStr(pyx.PtQGet(it, "id", nil)) + ": " + pyx.PtQStr(pyx.PtQGet(it, "label", nil)) + " (" + amount + ")")
			if b := pyx.PtQGet(it, "basis", nil); pyx.PtQTruthy(b) {
				c.Print("  " + pyx.PtQStr(b))
			}
		}
		if a := pyx.PtQGet(plan, "advice", nil); pyx.PtQTruthy(a) {
			c.Print(pyx.PtQStr(a))
		}
		c.Print("Plan token: " + pyx.PtQStr(pyx.PtQGet(plan, "token", nil)))
	}
	var selected []string
	for _, it := range items {
		if pyx.PtQTruthy(pyx.PtQGet(it, "default_selected", true)) {
			selected = append(selected, pyx.PtQGet(it, "id", nil).(string))
		}
	}
	if len(selected) == 0 || (o.json && !o.yes) {
		return 0
	}
	var token string
	switch {
	case !o.yes:
		var mode uint32
		if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil {
			return 0 // not sys.stdin.isatty()
		}
		// The plan has to be on screen before the question.
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), c.Out.String()+"Apply these "+strconv.Itoa(len(selected))+" changes? [y/N] ")
		c.Out.Reset()
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.ToLower(strings.TrimSpace(answer)) != "y" {
			return 0
		}
		var chosen []pyx.JsonObj
		for _, it := range items {
			if slices.Contains(selected, pyx.PtQGet(it, "id", nil).(string)) {
				chosen = append(chosen, it)
			}
		}
		token = avPlanToken(chosen)
	case o.token == nil || *o.token == "":
		c.Print("--yes requires --token from the displayed plan.")
		return 2
	default:
		token = *o.token
	}
	result := apply(r, selected, token)
	c.Print(quality.JsonDumpsIndent(result, true))
	if pyx.PtQTruthy(pyx.PtQGet(result, "ok", nil)) {
		return 0
	}
	return 1
}

// ---- receipts ------------------------------------------------------------------------------

func avReceiptsPath(x *avCtx) string { return filepath.Join(x.c.Snap, "apply_safe_receipts.jsonl") }

// avSplitLines is str.splitlines() of text already read in universal-newline mode.
func avSplitLines(s string) []string {
	var out []string
	start := 0
	rs := []rune(s)
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			if rs[i] == '\r' && i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// avReceipts is apply_safe._receipts(facade).
func avReceipts(x *avCtx) []pyx.JsonObj {
	data, err := os.ReadFile(avReceiptsPath(x))
	if err != nil {
		return nil
	}
	if !utf8.Valid(data) {
		pyx.PtQFail("receipts that do not decode")
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	var rows []pyx.JsonObj
	for _, line := range avSplitLines(text) {
		v, err := pyx.JsonLoads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("receipt line this port does not judge")
		}
		if o, ok := v.(pyx.JsonObj); err == nil && ok {
			rows = append(rows, o)
		}
	}
	return rows
}

// avAppendReceipt is apply_safe._append_receipt: one sort_keys line, binary mode, fsync.
func appendReceipt(r *avApplyRun, receipt pyx.JsonObj) {
	r.wrote = true
	path := avReceiptsPath(r.x)
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		avRaise("OSError")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		avRaise("OSError")
	}
	defer f.Close()
	if _, err := f.WriteString(pyx.JsonDumps(receipt, true, true) + "\n"); err != nil {
		avRaise("OSError")
	}
	if f.Sync() != nil {
		avRaise("OSError")
	}
}

// receiptOK is `try: _append_receipt(...) except OSError:` (false when it raised).
func receiptOK(r *avApplyRun, receipt pyx.JsonObj) bool {
	return avCatchOnly(func() { appendReceipt(r, receipt) }, "OSError") == ""
}

// avUUIDHex is uuid.uuid4().hex.
func avUUIDHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		pyx.PtQFail("no random source")
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

func avNowISO() string { return dbcore.DbISOFormat(time.Now(), time.Local) }

// avArchivePaths is apply_safe._archive_paths(facade, name).
func avArchivePaths(x *avCtx, name string) map[string]bool {
	out := map[string]bool{}
	parent := filepath.Join(x.c.Env.ClaudeDir, "_backups")
	entries, err := os.ReadDir(parent)
	if err != nil {
		return out
	}
	for _, e := range entries {
		p := filepath.Join(parent, e.Name())
		if dmIsDir(p) && dmArchivePrefix(e.Name()) && dmLexists(filepath.Join(p, name)) {
			out[filepath.Join(p, name)] = true
		}
	}
	return out
}

func avSortedSet(s map[string]bool) []any {
	keys := make([]string, 0, len(s))
	for k := range s {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

// avItemName is ident.split(':', 1)[1] if ':' in ident else ”.
func avItemName(ident string) string {
	_, after, found := strings.Cut(ident, ":")
	if !found {
		return ""
	}
	return after
}

// intent is apply_safe._intent(facade, item).
func intent(r *avApplyRun, item pyx.JsonObj) pyx.JsonObj {
	ident, _ := pyx.PtQGet(item, "id", nil).(string)
	kind, _ := pyx.PtQGet(item, "kind", nil).(string)
	row := pyx.JsonObj{{K: "id", V: ident}, {K: "kind", V: kind}, {K: "ok", V: true}}
	switch kind {
	case "duplicate_skill", "unused_skill":
		row = append(row, pyx.JsonKV{K: "undo_action", V: "restore"}, pyx.JsonKV{K: "archives_before", V: avSortedSet(avArchivePaths(r.x, avItemName(ident)))})
	case "unused_mcp":
		row = append(row, pyx.JsonKV{K: "undo_action", V: "enable"})
	case "cold_guard":
		row = append(row, pyx.JsonKV{K: "undo_action", V: "lane"}, pyx.JsonKV{K: "lane_result", V: pyx.JsonObj{{K: "before", V: avColdConfigured(r.x)}, {K: "after", V: "ask"}}})
	case "keepwarm_auto":
		row = append(row, pyx.JsonKV{K: "undo_action", V: "lane"},
			pyx.JsonKV{K: "lane_result", V: pyx.JsonObj{{K: "before", V: r.x.c.ReadConfigFlag("keepwarm_auto", false)}, {K: "after", V: true}}})
	}
	return row
}

// ---- validate / backup -----------------------------------------------------------------------

// validateToken is apply_safe.validate_token(facade, selected_ids, token).
func validateToken(r *avApplyRun, selectedIDs []string, token string) bool {
	seen := map[string]bool{}
	for _, id := range selectedIDs {
		if seen[id] {
			return false
		}
		seen[id] = true
	}
	if len(selectedIDs) == 0 {
		return false
	}
	var picked []pyx.JsonObj
	for _, it := range avPlanItems(avBuildPlan(r.x)) {
		if id, _ := pyx.PtQGet(it, "id", nil).(string); seen[id] {
			picked = append(picked, it)
		}
	}
	return len(picked) == len(selectedIDs) && subtle.ConstantTimeCompare([]byte(token), []byte(avPlanToken(picked))) == 1
}

// backupSettings is daemon._backup_settings_file(SNAPSHOT_DIR / 'apply-safe-backups'):
// "" is None. shutil.copy2 keeps the modification time.
func backupSettings(r *avApplyRun) string {
	src := settingspkg.SsSettingsPath(r.x.c)
	st, err := os.Stat(src)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	dir := filepath.Join(r.x.c.Snap, "apply-safe-backups")
	r.wrote = true
	if os.MkdirAll(dir, 0o777) != nil {
		return ""
	}
	dest := filepath.Join(dir, "settings.json")
	for i := 1; quality.PtQExists(dest); i++ {
		dest = filepath.Join(dir, "settings.json-"+pyx.Itoa64(int64(i)))
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return ""
	}
	if os.WriteFile(dest, data, 0o666) != nil {
		return ""
	}
	_ = os.Chtimes(dest, st.ModTime(), st.ModTime())
	if st.Mode().Perm()&0o200 == 0 {
		_ = os.Chmod(dest, 0o444)
	}
	return dest
}

// ---- apply ---------------------------------------------------------------------------------

var avChangedError = pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Your setup changed since the plan was shown. Run it again."}}

// apply is apply_safe.apply(facade, plan, selected_ids, token).
func apply(r *avApplyRun, selectedIDs []string, token string) pyx.JsonObj {
	x := r.x
	if !validateToken(r, selectedIDs, token) {
		return avChangedError
	}
	byID := map[string]pyx.JsonObj{}
	for _, it := range avPlanItems(avBuildPlan(x)) {
		if id, ok := pyx.PtQGet(it, "id", nil).(string); ok {
			byID[id] = it
		}
	}
	var selected []pyx.JsonObj
	for _, id := range selectedIDs {
		it, ok := byID[id]
		if !ok {
			return avChangedError
		}
		selected = append(selected, it)
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(avPlanToken(selected))) != 1 {
		return avChangedError
	}
	receiptID := avUUIDHex()
	backup := backupSettings(r)
	if backup == "" {
		return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Settings backup failed. Nothing was changed."}}
	}
	ids := make([]any, len(selectedIDs))
	for i, id := range selectedIDs {
		ids[i] = id
	}
	receipt := pyx.JsonObj{{K: "receipt_id", V: receiptID}, {K: "ts", V: avNowISO()}, {K: "items", V: []any{}}, {K: "backup_path", V: backup}}
	if !receiptOK(r, append(settingspkg.SsObjCopy(receipt), pyx.JsonKV{K: "status", V: "pending"}, pyx.JsonKV{K: "selected_ids", V: ids})) {
		return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Receipt could not be written. Nothing was changed."}}
	}
	trimsPath := filepath.Join(x.c.Snap, settingspkg.SsStructTrimsFile)
	prior := map[string]bool{}
	for _, t := range settingspkg.SsStructLoadTrims(settingspkg.SsStructReadJSONL(trimsPath)) {
		prior[t.IdKey] = true
	}
	var duplicates []pyx.JsonObj
	beforeArchives := map[string]map[string]bool{}
	for _, it := range selected {
		if pyx.PtQGet(it, "kind", nil) == "duplicate_skill" {
			duplicates = append(duplicates, it)
			id := pyx.PtQGet(it, "id", nil).(string)
			beforeArchives[id] = avArchivePaths(x, avItemName(id))
		}
	}
	dupResults := map[string]bool{}
	if len(duplicates) > 0 {
		try(r, func() {
			names := map[string]bool{}
			for _, it := range duplicates {
				appendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: receiptID}, {K: "status", V: "intent"}, {K: "item", V: intent(r, it)}})
				names[avItemName(pyx.PtQGet(it, "id", nil).(string))] = true
			}
			for _, n := range cleanupDuplicates(r, names, token, selectedIDs) {
				dupResults[n] = true
			}
		})
	}
	var rows []any
	for _, item := range selected {
		ident := pyx.PtQGet(item, "id", nil).(string)
		kind, _ := pyx.PtQGet(item, "kind", nil).(string)
		name := avItemName(ident)
		row := pyx.JsonObj{{K: "id", V: ident}, {K: "kind", V: kind}, {K: "undo_action", V: nil}, {K: "before", V: nil}, {K: "after", V: nil}, {K: "ok", V: false}}
		skill := kind == "duplicate_skill" || kind == "unused_skill"
		previous := map[string]bool{}
		if skill {
			previous = avArchivePaths(x, name)
			if b, ok := beforeArchives[ident]; ok {
				previous = b
			}
		}
		set := func(kv ...pyx.JsonKV) {
			for _, p := range kv {
				row = quality.JsonObjSet(row, p.K, p.V)
			}
		}
		if exc := try(r, func() {
			if kind != "duplicate_skill" && kind != "autocompact_window" {
				appendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: receiptID}, {K: "status", V: "intent"}, {K: "item", V: intent(r, item)}})
			}
			switch kind {
			case "duplicate_skill":
				set(pyx.JsonKV{K: "ok", V: dupResults[name]}, pyx.JsonKV{K: "undo_action", V: "restore"}, pyx.JsonKV{K: "before", V: name}, pyx.JsonKV{K: "after", V: name})
			case "unused_skill":
				set(pyx.JsonKV{K: "undo_action", V: "restore"}, pyx.JsonKV{K: "before", V: name}, pyx.JsonKV{K: "after", V: name})
				set(pyx.JsonKV{K: "ok", V: r.manageSkill("archive", name)})
			case "unused_mcp":
				ok := manageMCP(r, "disable", name)
				set(pyx.JsonKV{K: "ok", V: ok}, pyx.JsonKV{K: "undo_action", V: "enable"}, pyx.JsonKV{K: "before", V: name}, pyx.JsonKV{K: "after", V: name})
				if ok {
					set(pyx.JsonKV{K: "applied", V: true})
					tokens := avIntOf(pyx.PtQGet(item, "tokens_per_request", nil))
					if tokens <= 0 {
						avRaise("ValueError") // make_trim: a trim must shrink the item
					}
					ts := settingspkg.SsStructNowISO(time.Now())
					trim := pyx.JsonObj{
						{K: "kind", V: "trim"}, {K: "schema", V: int64(1)}, {K: "component", V: "mcp_tools"}, {K: "item", V: name},
						{K: "scope", V: "global"}, {K: "tokens_before", V: tokens}, {K: "tokens_after", V: int64(0)}, {K: "ts", V: ts},
						{K: "source", V: "apply_safe"}, {K: "tier", V: "estimated"}, {K: "evidence", V: backup}, {K: "origin", V: "apply_safe"},
						{K: "batch", V: ""}, {K: "note", V: ""}, {K: "id", V: settingspkg.SsStructTrimID("apply_safe", "global", "mcp_tools", name, ts)},
					}
					if !recordTrim(r, trimsPath, trim) {
						avRaise("RuntimeError")
					}
					set(pyx.JsonKV{K: "trim_id", V: pyx.PtQGet(trim, "id", nil)})
				}
			case "autocompact_window":
				r.wrote = true
				result := avCompactApply(x, item, func(setting pyx.JsonObj) {
					appendReceipt(r, pyx.JsonObj{{K: "receipt_id", V: receiptID}, {K: "status", V: "intent"}, {K: "item", V: pyx.JsonObj{
						{K: "id", V: ident}, {K: "kind", V: kind}, {K: "ok", V: true}, {K: "undo_action", V: "restore_window"}, {K: "setting", V: setting}}}})
				})
				set(pyx.JsonKV{K: "ok", V: pyx.PtQTruthy(pyx.PtQGet(result, "ok", nil))}, pyx.JsonKV{K: "undo_action", V: "restore_window"},
					pyx.JsonKV{K: "before", V: pyx.PtQGet(result, "before", nil)}, pyx.JsonKV{K: "after", V: pyx.PtQGet(result, "after", nil)},
					pyx.JsonKV{K: "setting", V: result}, pyx.JsonKV{K: "main_model", V: pyx.PtQGet(item, "model", nil)},
					pyx.JsonKV{K: "previous_window", V: pyx.PtQGet(item, "current", nil)}, pyx.JsonKV{K: "applied_at", V: avNowISO()})
			case "cold_guard", "keepwarm_auto":
				r.wrote = true
				var result pyx.JsonObj
				if kind == "cold_guard" {
					result = avColdApply(x)
				} else {
					result = avKwApply(x, item)
				}
				set(pyx.JsonKV{K: "ok", V: pyx.PtQTruthy(pyx.PtQGet(result, "ok", nil))}, pyx.JsonKV{K: "undo_action", V: "lane"},
					pyx.JsonKV{K: "before", V: pyx.PtQGet(result, "before", nil)}, pyx.JsonKV{K: "after", V: pyx.PtQGet(result, "after", nil)},
					pyx.JsonKV{K: "lane_result", V: result})
			}
		}); exc != "" {
			set(pyx.JsonKV{K: "ok", V: false}, pyx.JsonKV{K: "error", V: exc})
		}
		if skill {
			added := map[string]bool{}
			for p := range avArchivePaths(x, name) {
				if !previous[p] {
					added[p] = true
				}
			}
			source := filepath.Join(x.c.Env.ClaudeDir, "skills", name)
			if len(added) == 1 && !dmLexists(source) {
				var archive string
				for p := range added {
					archive = p
				}
				set(pyx.JsonKV{K: "applied", V: true}, pyx.JsonKV{K: "archive", V: archive})
				n := 0
				for _, t := range settingspkg.SsStructLoadTrims(settingspkg.SsStructReadJSONL(trimsPath)) {
					if !prior[t.IdKey] && settingspkg.SsStructObjVal(t.Row, "component") == "skills" && settingspkg.SsStructObjVal(t.Row, "item") == name {
						n++
					}
				}
				if n != 1 {
					set(pyx.JsonKV{K: "ok", V: false}, pyx.JsonKV{K: "error", V: "structural-trim-not-verified"})
				}
			} else if pyx.PtQTruthy(pyx.PtQGet(row, "ok", nil)) {
				set(pyx.JsonKV{K: "ok", V: false}, pyx.JsonKV{K: "error", V: "archive-not-verified"})
			}
		}
		if !receiptOK(r, pyx.JsonObj{{K: "receipt_id", V: receiptID}, {K: "status", V: "item"}, {K: "item", V: row}}) {
			set(pyx.JsonKV{K: "receipt_error", V: true})
			rows = append(rows, row)
			break
		}
		rows = append(rows, row)
	}
	if rows == nil {
		rows = []any{}
	}
	receipt = quality.JsonObjSet(receipt, "items", rows)
	data, err := os.ReadFile(settingspkg.SsSettingsPath(x.c))
	if err != nil {
		return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Changes were made but the receipt could not be completed."}, {K: "receipt", V: receipt}}
	}
	sum := sha256.Sum256(data)
	receipt = append(receipt, pyx.JsonKV{K: "settings_after_sha256", V: hex.EncodeToString(sum[:])})
	if !receiptOK(r, append(settingspkg.SsObjCopy(receipt), pyx.JsonKV{K: "status", V: "complete"})) {
		return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Changes were made but the receipt could not be completed."}, {K: "receipt", V: receipt}}
	}
	all := len(rows) == len(selected)
	for _, v := range rows {
		if !pyx.PtQTruthy(pyx.PtQGet(v.(pyx.JsonObj), "ok", nil)) {
			all = false
		}
	}
	return pyx.JsonObj{{K: "ok", V: all}, {K: "receipt", V: receipt}}
}

// recordTrim is structural_ledger.record_trim(SNAPSHOT_DIR, trim).
func recordTrim(r *avApplyRun, path string, trim pyx.JsonObj) bool {
	id := pyx.PtQGet(trim, "id", nil)
	for _, row := range settingspkg.SsStructReadJSONL(path) {
		if settingspkg.SsStructGet(row, "kind") == "trim" && settingspkg.SsStructGet(row, "id") == id {
			return false
		}
	}
	if settingspkg.SsStructAppend(path, trim) != nil {
		avRaise("OSError")
	}
	return true
}

// cleanupDuplicates is dashboard.plugin_cleanup(dry_run=False, quiet=True,
// selected_items=names, plan_token=token, selected_ids=ids): the archived names.
func cleanupDuplicates(r *avApplyRun, names map[string]bool, token string, selectedIDs []string) []string {
	x := r.x
	want := map[string]bool{}
	for _, id := range selectedIDs {
		if strings.HasPrefix(id, "duplicate_skill:") {
			want[avItemName(id)] = true
		}
	}
	if !validateToken(r, selectedIDs, token) || len(want) != len(names) {
		return nil
	}
	for n := range names {
		if !want[n] {
			return nil
		}
	}
	c := x.c
	registry := filepath.Join(c.Env.ClaudeDir, "plugins", "installed_plugins.json")
	mcInstallPaths(registry, func(string) bool { return true }) // the stale-cache read raises where Python's does
	var enabled pyx.JsonObj
	haveEnabled := false
	if settingspkg.SsIsRegular(settingspkg.SsSettingsPath(c)) {
		f := platform.PtQReadJSON(settingspkg.SsSettingsPath(c), false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			avRaise("UnicodeDecodeError")
		case platform.JsonFileOK:
			settings, isObj := f.V.(pyx.JsonObj)
			if !isObj {
				avRaise("AttributeError")
			}
			if v := pyx.PtQGet(settings, "enabledPlugins", nil); v != nil {
				o, isObj := v.(pyx.JsonObj)
				if !isObj {
					avRaise("AttributeError")
				}
				enabled, haveEnabled = o, true
			}
		}
	}
	plugin := map[string]bool{}
	for _, p := range mcInstallPaths(registry, func(key string) bool {
		return !haveEnabled || pyx.PtQTruthy(pyx.PtQGet(enabled, key, false))
	}) {
		skills := filepath.Join(p, "skills")
		if !quality.PtQExists(p) || !platform.IsDirFollow(skills) {
			continue
		}
		for _, item := range mcSubdirs(skills) {
			if quality.PtQExists(filepath.Join(item, "SKILL.md")) {
				plugin[filepath.Base(item)] = true
			}
		}
	}
	skillsDir := filepath.Join(c.Env.ClaudeDir, "skills")
	var overlaps []string
	if quality.PtQExists(skillsDir) && len(plugin) > 0 {
		for _, item := range mcSubdirs(skillsDir) {
			name := filepath.Base(item)
			if !quality.PtQExists(filepath.Join(item, "SKILL.md")) || !plugin[name] {
				continue
			}
			if dmIsLink(item) {
				overlaps = append(overlaps, item)
				continue
			}
			entries, err := os.ReadDir(item)
			if err != nil {
				avRaise("OSError")
			}
			extra := false
			for _, e := range entries {
				if e.Name() != "SKILL.md" && !strings.HasPrefix(e.Name(), ".") {
					extra = true
				}
			}
			if !extra {
				overlaps = append(overlaps, item)
			}
		}
	}
	var done []string
	archive := filepath.Join(c.Env.ClaudeDir, "_backups", "skills-deduped-"+quality.LocalNaive(c.Env, time.Now()).Format("20060102"))
	for _, item := range overlaps {
		name := filepath.Base(item)
		if !names[name] {
			continue
		}
		r.wrote = true
		if os.MkdirAll(archive, 0o777) != nil {
			continue
		}
		dest := filepath.Join(archive, name)
		if quality.PtQExists(dest) {
			continue
		}
		if mcArchiveSkill(item, dest) != nil {
			continue
		}
		dmRecordSkillArchive(c, name, dest)
		done = append(done, name)
	}
	return done
}

// ---- _manage_skill / _manage_mcp -------------------------------------------------------------

// avOSErrorText is str(OSError) as far as this port renders it.
func avOSErrorText(err error) string {
	var errno windows.Errno
	if pe, ok := err.(*os.PathError); ok {
		if en, ok := pe.Err.(windows.Errno); ok {
			errno = en
			return "[WinError " + pyx.Itoa64(int64(errno)) + "] " + strings.TrimSuffix(en.Error(), ".") + ": " + pyx.ReprStr(pe.Path)
		}
	}
	if le, ok := err.(*os.LinkError); ok {
		if en, ok := le.Err.(windows.Errno); ok {
			return "[WinError " + pyx.Itoa64(int64(en)) + "] " + strings.TrimSuffix(en.Error(), ".") + ": " + pyx.ReprStr(le.Old) + " -> " + pyx.ReprStr(le.New)
		}
	}
	return err.Error()
}

// manageSkill is dashboard._manage_skill(action, name) with its printed lines.
func (r *avApplyRun) manageSkill(action, name string) bool {
	c := r.x.c
	release, ok := dmSkillLock(c)
	if !ok {
		c.Print("  Another skill change is in progress; try again.")
		return false
	}
	defer release()
	r.wrote = true
	if name == "" || strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
		c.Print("  [!] Invalid skill name: " + name)
		return false
	}
	if strings.ContainsRune(name, ':') {
		pyx.PtQFail("skill name with a drive separator")
	}
	skills := filepath.Join(c.Env.ClaudeDir, "skills")
	backups := filepath.Join(c.Env.ClaudeDir, "_backups")
	if action == "archive" {
		archiveName := "skills-archived-" + time.Now().Format("20060102")
		archive := filepath.Join(backups, archiveName)
		src, dst := filepath.Join(skills, name), filepath.Join(archive, name)
		if !dmLexists(src) {
			c.Print("  Skill '" + name + "' not found in " + skills)
			return false
		}
		if dmLexists(dst) {
			c.Print("  Skill '" + name + "' already archived. Remove it first.")
			return false
		}
		err := os.MkdirAll(archive, 0o777)
		if err == nil {
			if dmIsLink(src) {
				var target string
				if target, err = os.Readlink(src); err == nil {
					if err = os.MkdirAll(dst, 0o777); err == nil {
						if err = os.WriteFile(filepath.Join(dst, dmSymlinkMarker), []byte(target), 0o666); err == nil {
							err = os.Remove(src)
						}
					}
				}
			} else {
				err = avMove(src, dst)
			}
		}
		if err != nil {
			c.Print("  [!] Failed to archive '" + name + "': " + avOSErrorText(err))
			return false
		}
		dmRecordSkillArchive(c, name, dst)
		c.Print("  Archived: " + name + " -> " + archiveName + "/")
		return true
	}
	// restore
	if quality.PtQExists(backups) {
		dirs := dmSortedNames(backups)
		for i := len(dirs) - 1; i >= 0; i-- {
			ad := filepath.Join(backups, dirs[i])
			if !dmIsDir(ad) || !dmArchivePrefix(dirs[i]) {
				continue
			}
			src := filepath.Join(ad, name)
			if !dmLexists(src) {
				continue
			}
			dst := filepath.Join(skills, name)
			if dmLexists(dst) {
				c.Print("  Skill '" + name + "' already exists in skills/. Remove it first.")
				return false
			}
			marker := filepath.Join(src, dmSymlinkMarker)
			if dmIsDir(src) && quality.PtQExists(marker) && !quality.PtQExists(filepath.Join(src, "SKILL.md")) {
				data, err := os.ReadFile(marker)
				if err != nil {
					c.Print("  [!] Failed to restore '" + name + "': " + avOSErrorText(err))
					return false
				}
				if !utf8.Valid(data) {
					avRaise("UnicodeDecodeError")
				}
				target := pyx.StripSpace(ssPyText(data))
				if target == "" {
					c.Print("  [!] Archived link target for '" + name + "' is empty; cannot restore.")
					return false
				}
				if err := os.Symlink(target, dst); err != nil {
					c.Print("  [!] Failed to restore '" + name + "': " + avOSErrorText(err))
					return false
				}
				if err := os.RemoveAll(src); err != nil {
					_ = os.Remove(dst)
					c.Print("  [!] Failed to clear archive for '" + name + "': " + avOSErrorText(err))
					return false
				}
			} else {
				// shutil.move falls back to copytree, which makes a missing skills/.
				_ = os.MkdirAll(skills, 0o777) // a failure surfaces in the rename
				if err := avMove(src, dst); err != nil {
					c.Print("  [!] Failed to restore '" + name + "': " + avOSErrorText(err))
					return false
				}
			}
			dmRecordSkillRestore(c, name)
			c.Print("  Restored: " + name + " from " + dirs[i] + "/")
			if left, err := os.ReadDir(ad); err == nil && len(left) == 0 {
				_ = os.Remove(ad)
			}
			return true
		}
	}
	c.Print("  Skill '" + name + "' not found in any archive directory.")
	return false
}

// manageMCP is dashboard._manage_mcp(action, name) with its printed lines.
func manageMCP(r *avApplyRun, action, name string) bool {
	c := r.x.c
	settings, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		c.Print("  settings.json not found, empty, or unreadable")
		return false
	}
	active, disabled := dmServers(settings, "mcpServers"), dmServers(settings, dmDisabledMCPKey)
	r.wrote = true
	if action == "disable" {
		config, has := pyx.JsonObjGet(active, name)
		if !has {
			c.Print("  MCP server '" + name + "' not found in active servers.")
			return false
		}
		active = settingspkg.SsObjDel(active, name)
		disabled = quality.JsonObjSet(disabled, name, config)
		settings = quality.JsonObjSet(settings, dmDisabledMCPKey, disabled)
		settings = quality.JsonObjSet(settings, "mcpServers", active)
		if settingspkg.SsWriteSettingsUser(c, settings) {
			c.Print("  Disabled MCP server: " + name)
			return true
		}
		c.Warn("  Could not disable MCP server '" + name + "'; settings.json was not changed.\n")
		return false
	}
	config, has := pyx.JsonObjGet(disabled, name)
	if !has {
		c.Print("  MCP server '" + name + "' not found in disabled servers.")
		return false
	}
	disabled = settingspkg.SsObjDel(disabled, name)
	active = quality.JsonObjSet(active, name, config)
	settings = quality.JsonObjSet(settings, "mcpServers", active)
	if len(disabled) > 0 {
		settings = quality.JsonObjSet(settings, dmDisabledMCPKey, disabled)
	} else {
		settings = settingspkg.SsObjDel(settings, dmDisabledMCPKey)
	}
	if settingspkg.SsMisc2WriteRemovingAs(c, settings, dmDisabledMCPKey, true) {
		c.Print("  Enabled MCP server: " + name)
		return true
	}
	c.Warn("  Could not enable MCP server '" + name + "'; settings.json was not changed.\n")
	return false
}

// ---- undo ----------------------------------------------------------------------------------

// avJSONBytes is json.loads(raw bytes): the value, or the class of the raise.
func avJSONBytes(data []byte) (any, string) {
	s := string(data)
	s = strings.TrimPrefix(s, string(rune(0xFEFF)))
	if !utf8.ValidString(s) {
		return nil, "UnicodeDecodeError"
	}
	v, err := pyx.JsonLoads(s)
	if err != nil {
		return nil, "ValueError" // JSONDecodeError (a judged-unsure document counts the same)
	}
	return v, ""
}

// restoreFormat is apply_safe._restore_settings_format(facade, backup).
func restoreFormat(r *avApplyRun, backup string) bool {
	original, err := os.ReadFile(backup)
	if err != nil {
		avRaise("OSError")
	}
	originalData, exc := avJSONBytes(original)
	if exc != "" {
		avRaise(exc)
	}
	release, ok := avSettingsLock(r.x.c)
	if !ok {
		return false
	}
	defer release()
	settings := settingspkg.SsSettingsPath(r.x.c)
	path, ok := platform.ResolveExisting(settings)
	if !ok {
		avRaise("OSError")
	}
	current, err := os.ReadFile(path)
	if err != nil {
		avRaise("OSError")
	}
	currentData, exc := avJSONBytes(current)
	if exc != "" {
		avRaise(exc)
	}
	if !settingspkg.SsPyEqual(currentData, originalData) {
		return true
	}
	r.wrote = true
	tmp, err := os.CreateTemp(filepath.Dir(path), ".apply-safe-*")
	if err != nil {
		avRaise("OSError")
	}
	name := tmp.Name()
	defer func() {
		if quality.PtQExists(name) {
			_ = os.Remove(name)
		}
	}()
	_, werr := tmp.Write(original)
	serr := tmp.Sync()
	if cerr := tmp.Close(); werr != nil || serr != nil || cerr != nil {
		avRaise("OSError")
	}
	// Checked again before every replace attempt: a retry must not land the
	// original on top of a write that happened while the target was busy.
	unchanged := func() bool {
		again, ok := platform.ResolveExisting(settings)
		if !ok {
			avRaise("OSError") // resolve(strict=True): FileNotFoundError
		}
		if !strings.EqualFold(again, path) {
			return false
		}
		now, err := os.ReadFile(path)
		if err != nil {
			avRaise("OSError")
		}
		return string(now) == string(current)
	}
	if err := platform.ReplaceFileIf(name, path, unchanged); errors.Is(err, platform.ErrReplaceTargetChanged) {
		return false
	} else if err != nil {
		avRaise("OSError")
	}
	return true
}

// avWithin is Path(p).resolve().relative_to(dir.resolve()) succeeding (Windows paths
// compare case-insensitively).
func avWithin(p, dir string) bool {
	if len(p) < len(dir) || !strings.EqualFold(p[:len(dir)], dir) {
		return false
	}
	return len(p) == len(dir) || p[len(dir)] == '\\' || strings.HasSuffix(dir, `\`)
}

// undo is apply_safe.undo(facade, receipt_id).
func undo(r *avApplyRun, receiptID string) pyx.JsonObj {
	x := r.x
	rows := avReceipts(x)
	strOf := func(o pyx.JsonObj, k string) string { s, _ := pyx.PtQGet(o, k, nil).(string); return s }
	listOf := func(o pyx.JsonObj, k string, def any) []any {
		v := pyx.PtQGet(o, k, def)
		l, ok := v.([]any)
		if !ok {
			pyx.PtQFail("receipt list that is not a list")
		}
		return l
	}
	itemDict := func(v any) pyx.JsonObj {
		o, ok := v.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("receipt item that is not a dict")
		}
		return o
	}
	itemID := func(o pyx.JsonObj) string {
		v, has := pyx.JsonObjGet(o, "id")
		s, ok := v.(string)
		if !has || !ok {
			pyx.PtQFail("receipt item without a str id")
		}
		return s
	}
	var previous []pyx.JsonObj
	for _, row := range rows {
		if v, ok := pyx.PtQGet(row, "undo_of", nil).(string); ok && v == receiptID {
			previous = append(previous, row)
		}
	}
	for _, row := range previous {
		if pyx.PtQTruthy(pyx.PtQGet(row, "ok", nil)) {
			return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "This receipt was already undone."}}
		}
	}
	restored := map[string]bool{}
	for _, row := range previous {
		for _, v := range listOf(row, "items", []any{}) {
			it := itemDict(v)
			if pyx.PtQTruthy(pyx.PtQGet(it, "ok", nil)) {
				restored[itemID(it)] = true
			}
		}
	}
	var receipt pyx.JsonObj
	for i := len(rows) - 1; i >= 0; i-- {
		if strOf(rows[i], "receipt_id") == receiptID && pyx.PtQGet(rows[i], "status", nil) == "complete" {
			receipt = rows[i]
			break
		}
	}
	if receipt == nil {
		var pending pyx.JsonObj
		for i := len(rows) - 1; i >= 0; i-- {
			if strOf(rows[i], "receipt_id") == receiptID && pyx.PtQGet(rows[i], "status", nil) == "pending" {
				pending = rows[i]
				break
			}
		}
		if pending == nil {
			return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Receipt not found."}}
		}
		byID := pyx.JsonObj{}
		for _, row := range rows {
			st := pyx.PtQGet(row, "status", nil)
			if strOf(row, "receipt_id") != receiptID || (st != "intent" && st != "item") {
				continue
			}
			v := pyx.PtQGet(row, "item", nil)
			if !pyx.PtQTruthy(v) {
				continue
			}
			it := itemDict(v)
			if id := pyx.PtQGet(it, "id", nil); pyx.PtQTruthy(id) {
				s, ok := id.(string)
				if !ok {
					pyx.PtQFail("receipt item id that is not a str")
				}
				byID = quality.JsonObjSet(byID, s, settingspkg.SsObjCopy(it))
			}
		}
		items := make([]any, 0, len(byID))
		for _, kv := range byID {
			it := kv.V.(pyx.JsonObj)
			if before, has := pyx.JsonObjGet(it, "archives_before"); has {
				id := itemID(it)
				if !strings.Contains(id, ":") {
					pyx.PtQFail("archived item id without a name")
				}
				list, ok := before.([]any)
				if !ok {
					pyx.PtQFail("archives_before that is not a list")
				}
				had := map[string]bool{}
				for _, p := range list {
					s, ok := p.(string)
					if !ok {
						pyx.PtQFail("archive path that is not a str")
					}
					had[s] = true
				}
				it = settingspkg.SsObjDel(it, "archives_before")
				var added []string
				for p := range avArchivePaths(x, avItemName(id)) {
					if !had[p] {
						added = append(added, p)
					}
				}
				if len(added) == 1 {
					it = quality.JsonObjSet(it, "archive", added[0])
				} else {
					it = quality.JsonObjSet(it, "ok", false)
				}
			}
			items = append(items, it)
		}
		receipt = quality.JsonObjSet(settingspkg.SsObjCopy(pending), "items", items)
	}
	bp, has := pyx.JsonObjGet(receipt, "backup_path")
	backup, isStr := bp.(string)
	if !has || !isStr {
		pyx.PtQFail("receipt without a str backup_path")
	}
	unavailable := pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Settings backup is unavailable."}}
	resolvedBackup := settingspkg.SsResolveLoose(backup)
	backupsDir := settingspkg.SsResolveLoose(filepath.Join(x.c.Snap, "apply-safe-backups"))
	if !avWithin(resolvedBackup, backupsDir) {
		return unavailable
	}
	raw, err := os.ReadFile(backup)
	if err != nil || !utf8.Valid(raw) {
		return unavailable
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	original, jerr := pyx.JsonLoads(text)
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("backup JSON this port does not judge")
	}
	if jerr != nil {
		return unavailable
	}
	var results []any
	items := listOf(receipt, "items", nil)
	for i := len(items) - 1; i >= 0; i-- {
		it := itemDict(items[i])
		if !(pyx.PtQTruthy(pyx.PtQGet(it, "ok", nil)) || pyx.PtQTruthy(pyx.PtQGet(it, "applied", nil))) || restored[itemID(it)] {
			continue
		}
		ident := itemID(it)
		action := pyx.PtQGet(it, "undo_action", nil)
		name := avItemName(ident)
		ok := false
		if try(r, func() {
			switch action {
			case "restore":
				parent := filepath.Join(x.c.Env.ClaudeDir, "_backups")
				entries, err := os.ReadDir(parent)
				if err != nil {
					avRaise("OSError")
				}
				var cands []string
				for _, e := range entries {
					p := filepath.Join(parent, e.Name())
					if dmIsDir(p) && dmArchivePrefix(e.Name()) && quality.PtQExists(filepath.Join(p, name)) {
						cands = append(cands, filepath.Join(p, name))
					}
				}
				// sorted(Path, reverse=True): same parent and leaf, so the archive
				// directory decides, compared case-folded like PureWindowsPath.
				dirKey := func(p string) string { return strings.ToLower(filepath.Base(filepath.Dir(p))) }
				sort.SliceStable(cands, func(a, b int) bool { return dirKey(cands[a]) > dirKey(cands[b]) })
				if len(cands) > 0 && pyx.PtQGet(it, "archive", nil) == cands[0] {
					ok = r.manageSkill("restore", name)
				}
			case "enable":
				current, valid := settingspkg.SsSettingsReadForWrite(x.c)
				orig, isObj := original.(pyx.JsonObj)
				if !isObj {
					avRaise("AttributeError")
				}
				servers := pyx.PtQGet(orig, "mcpServers", nil)
				if !pyx.PtQTruthy(servers) {
					servers = pyx.JsonObj{}
				}
				so, isObj := servers.(pyx.JsonObj)
				if !isObj {
					avRaise("AttributeError")
				}
				oldConfig := pyx.PtQGet(so, name, nil)
				dis := pyx.PtQGet(current, dmDisabledMCPKey, nil)
				if !pyx.PtQTruthy(dis) {
					dis = pyx.JsonObj{}
				}
				do, isObj := dis.(pyx.JsonObj)
				if !isObj {
					avRaise("AttributeError")
				}
				if valid && oldConfig != nil && settingspkg.SsPyEqual(pyx.PtQGet(do, name, nil), oldConfig) {
					act := pyx.PtQGet(current, "mcpServers", nil)
					if !pyx.PtQTruthy(act) {
						act = pyx.JsonObj{}
					}
					ao, isObj := act.(pyx.JsonObj)
					if !isObj {
						pyx.PtQFail("mcpServers that is not a dict")
					}
					if _, inActive := pyx.JsonObjGet(ao, name); !inActive {
						ok = manageMCP(r, "enable", name)
					}
				}
			case "restore_window":
				setting := pyx.PtQGet(it, "setting", nil)
				if !pyx.PtQTruthy(setting) {
					setting = pyx.JsonObj{}
				}
				so, isObj := setting.(pyx.JsonObj)
				if !isObj {
					avRaise("AttributeError")
				}
				r.wrote = true
				ok = avCompactUndo(x, so)
			case "lane":
				lane := pyx.PtQGet(it, "lane_result", nil)
				if !pyx.PtQTruthy(lane) {
					lane = pyx.JsonObj{}
				}
				lo, isObj := lane.(pyx.JsonObj)
				if !isObj {
					avRaise("AttributeError")
				}
				kind, _ := pyx.JsonObjGet(it, "kind")
				switch kind {
				case "cold_guard":
					r.wrote = true
					ok = avColdUndo(x, lo)
				case "keepwarm_auto":
					r.wrote = true
					ok = avKwUndo(x, lo)
				default:
					avRaise("ModuleNotFoundError")
				}
			}
			if tid := pyx.PtQGet(it, "trim_id", nil); ok && pyx.PtQTruthy(tid) {
				r.wrote = true
				close := pyx.JsonObj{{K: "kind", V: "close"}, {K: "trim_id", V: tid}, {K: "ts", V: settingspkg.SsStructNowISO(time.Now())}, {K: "reason", V: "apply-safe undo"}}
				if settingspkg.SsStructAppend(filepath.Join(x.c.Snap, settingspkg.SsStructTrimsFile), close) != nil {
					avRaise("OSError")
				}
			}
		}) != "" {
			ok = false
		}
		results = append(results, pyx.JsonObj{{K: "id", V: ident}, {K: "ok", V: ok}})
	}
	if results == nil {
		results = []any{}
	}
	allOK := true
	for _, v := range results {
		if !pyx.PtQTruthy(pyx.PtQGet(v.(pyx.JsonObj), "ok", nil)) {
			allOK = false
		}
	}
	var result pyx.JsonObj
	failed := avCatchOnly(func() {
		formatOK := false
		if allOK {
			formatOK = restoreFormat(r, backup)
		}
		result = pyx.JsonObj{{K: "receipt_id", V: avUUIDHex()}, {K: "undo_of", V: receiptID}, {K: "ts", V: avNowISO()},
			{K: "items", V: results}, {K: "ok", V: allOK && formatOK}}
		appendReceipt(r, result)
	}, "OSError", "ValueError", "UnicodeDecodeError", "TypeError")
	if failed != "" {
		return pyx.JsonObj{{K: "ok", V: false}, {K: "error", V: "Undo could not be fully recorded."}, {K: "items", V: results}}
	}
	return result
}
