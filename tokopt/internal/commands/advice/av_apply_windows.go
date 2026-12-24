//go:build windows

package advice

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"golang.org/x/sys/windows"
)

func RunApplySafe(args []string) int { return cmdmisc.AvRun(args, avApplySafe) }

// avPanicName is the exception class a panic stands for once a hand-off is
// no longer possible.
func avPanicName(p any) string {
	switch e := p.(type) {
	case analytics.AvExc:
		return e.Name
	case dbcore.SsStructRaise:
		return dbcore.AvExcClass(e.What)
	}
	return "RuntimeError"
}

func avApplySafe(x *analytics.AvCtx, args []string) (code int) {
	r := &cmdmisc.ApplyRun{X: x}
	defer func() {
		if p := recover(); p != nil {
			if !r.Wrote {
				panic(p) // cmdmisc.AvRun: hand off, nothing printed
			}
			x.C.Print("Token Optimizer: apply-safe failed (" + avPanicName(p) + ").")
			code = 1
		}
	}()
	return avApplyRunMain(r, args)
}

// try runs fn as `try: ... except Exception as exc:`: the class name, "" when
// fn returned. Before the first write a hand-off goes on up.
func try(r *cmdmisc.ApplyRun, fn func()) (exc string) {
	defer func() {
		if p := recover(); p != nil {
			if !r.Wrote {
				panic(p)
			}
			exc = "RuntimeError" // past the first write nothing hands off
		}
	}()
	return analytics.AvCatch(fn)
}

type ApplyOpts struct {
	Json, Yes, List bool
	Token, Only     *string
	Undo            *string
}

const (
	avApplyUsage = "usage: measure.py apply-safe [-h] [--json] [--yes] [--token TOKEN]\n" +
		"                             [--only ONLY] [--undo UNDO] [--list]"
	avApplyHelp = avApplyUsage + "\n\noptions:\n  -h, --help     show this help message and exit\n" +
		"  --json\n  --yes\n  --token TOKEN\n  --only ONLY\n  --undo UNDO\n  --list"
)

var avNegativeNumber = pyx.LazyRe(`^-(\d+|\d*\.\d+)$`)

// ApplyArgs is the argparse parser: help is -h, problem the text argparse puts
// after "error: ".
func ApplyArgs(args []string) (o ApplyOpts, help bool, problem string) {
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
				o.Json = true
			case "yes":
				o.Yes = true
			default:
				o.List = true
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
				o.Token = &v
			case "only":
				o.Only = &v
			default:
				o.Undo = &v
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

func avApplyRunMain(r *cmdmisc.ApplyRun, args []string) int {
	c := r.X.C
	o, help, problem := ApplyArgs(args)
	if help {
		c.Print(keepwarm.McCmdText(c.Plan.Root, avApplyHelp))
		return 0
	}
	if problem != "" {
		c.Warn(keepwarm.McCmdText(c.Plan.Root, avApplyUsage+"\nmeasure.py apply-safe: error: ") + problem + "\n")
		return 2
	}
	if o.List {
		c.Print(quality.JsonDumpsIndent(analytics.AvItemsAny(Receipts(r.X)), true))
		return 0
	}
	if o.Undo != nil && *o.Undo != "" {
		result := Undo(r, *o.Undo)
		c.Print(quality.JsonDumpsIndent(result, true))
		if pyx.PtQTruthy(pyx.DictGetOr(result, "ok", nil)) {
			return 0
		}
		return 1
	}
	var plan pyx.Dict
	if analytics.AvCatch(func() { plan = analytics.AvBuildPlan(r.X) }) != "" { // `except Exception` around build_plan
		c.Print("Could not build a safe plan from the available history.")
		return 1
	}
	items := avPlanItems(plan)
	if o.Only != nil && *o.Only != "" {
		requested := strings.Split(*o.Only, ",")
		available := map[string]bool{}
		for _, it := range items {
			if id, ok := pyx.DictGetOr(it, "id", nil).(string); ok {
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
		var kept []pyx.Dict
		for _, it := range items {
			if id, _ := pyx.DictGetOr(it, "id", nil).(string); seen[id] {
				kept = append(kept, it)
			}
		}
		items = kept
		plan = quality.JsonObjSet(plan, "items", analytics.AvItemsAny(items))
		plan = quality.JsonObjSet(plan, "total_net_usd_month", analytics.AvTotalNet(items))
		plan = quality.JsonObjSet(plan, "token", analytics.AvPlanToken(items))
	}
	if o.Json {
		c.Print(quality.JsonDumpsIndent(plan, true))
	} else {
		for _, it := range items {
			value := pyx.DictGetOr(it, "net_usd_month", nil)
			amount := "unpriced"
			if value != nil {
				amount = "$" + analytics.DbDetectFixed(analytics.AvFloatOf(value), 2) + "/month"
			}
			c.Print(pyx.Str(pyx.DictGetOr(it, "id", nil)) + ": " + pyx.Str(pyx.DictGetOr(it, "label", nil)) + " (" + amount + ")")
			if b := pyx.DictGetOr(it, "basis", nil); pyx.PtQTruthy(b) {
				c.Print("  " + pyx.Str(b))
			}
		}
		if a := pyx.DictGetOr(plan, "advice", nil); pyx.PtQTruthy(a) {
			c.Print(pyx.Str(a))
		}
		c.Print("Plan token: " + pyx.Str(pyx.DictGetOr(plan, "token", nil)))
	}
	var selected []string
	for _, it := range items {
		if pyx.PtQTruthy(pyx.DictGetOr(it, "default_selected", true)) {
			selected = append(selected, pyx.DictGetOr(it, "id", nil).(string))
		}
	}
	if len(selected) == 0 || (o.Json && !o.Yes) {
		return 0
	}
	var token string
	switch {
	case !o.Yes:
		var mode uint32
		if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil {
			return 0 // not sys.stdin.isatty()
		}
		// The plan has to be on screen before the question.
		_, _ = io.WriteString(platform.TextStdout(os.Stdout), c.Out.String()+"Apply these "+strconv.Itoa(len(selected))+" changes? [y/N] ")
		c.Out.Reset()
		answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.ToLower(strings.TrimSpace(answer)) != "y" {
			return 0
		}
		var chosen []pyx.Dict
		for _, it := range items {
			if slices.Contains(selected, pyx.DictGetOr(it, "id", nil).(string)) {
				chosen = append(chosen, it)
			}
		}
		token = analytics.AvPlanToken(chosen)
	case o.Token == nil || *o.Token == "":
		c.Print("--yes requires --token from the displayed plan.")
		return 2
	default:
		token = *o.Token
	}
	result := apply(r, selected, token)
	c.Print(quality.JsonDumpsIndent(result, true))
	if pyx.PtQTruthy(pyx.DictGetOr(result, "ok", nil)) {
		return 0
	}
	return 1
}

func ReceiptsPath(x *analytics.AvCtx) string {
	return filepath.Join(x.C.Snap, "apply_safe_receipts.jsonl")
}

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

// Receipts is apply_safe._receipts(facade).
func Receipts(x *analytics.AvCtx) []pyx.Dict {
	data, err := os.ReadFile(ReceiptsPath(x))
	if err != nil {
		return nil
	}
	if !utf8.Valid(data) {
		pyx.Fail("receipts that do not decode")
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	var rows []pyx.Dict
	for _, line := range avSplitLines(text) {
		v, err := pyx.Loads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.Fail("receipt line this port does not judge")
		}
		if o, ok := v.(pyx.Dict); err == nil && ok {
			rows = append(rows, o)
		}
	}
	return rows
}

// AppendReceipt is apply_safe._append_receipt: one sort_keys line, binary mode, fsync.
func AppendReceipt(r *cmdmisc.ApplyRun, receipt pyx.Dict) {
	r.Wrote = true
	path := ReceiptsPath(r.X)
	if os.MkdirAll(filepath.Dir(path), 0o777) != nil {
		analytics.AvRaise("OSError")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		analytics.AvRaise("OSError")
	}
	defer f.Close()
	if _, err := f.WriteString(pyx.Dumps(receipt, true, true) + "\n"); err != nil {
		analytics.AvRaise("OSError")
	}
	if f.Sync() != nil {
		analytics.AvRaise("OSError")
	}
}

// receiptOK is `try: _append_receipt(...) except OSError:` (false when it raised).
func receiptOK(r *cmdmisc.ApplyRun, receipt pyx.Dict) bool {
	return avCatchOnly(func() { AppendReceipt(r, receipt) }, "OSError") == ""
}

// avUUIDHex is uuid.uuid4().hex.
func avUUIDHex() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		pyx.Fail("no random source")
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return hex.EncodeToString(b[:])
}

func avNowISO() string { return dbcore.ISOFormat(time.Now(), time.Local) }

// avArchivePaths is apply_safe._archive_paths(facade, name).
func avArchivePaths(x *analytics.AvCtx, name string) map[string]bool {
	out := map[string]bool{}
	parent := filepath.Join(x.C.Env.ClaudeDir, "_backups")
	entries, err := os.ReadDir(parent)
	if err != nil {
		return out
	}
	for _, e := range entries {
		p := filepath.Join(parent, e.Name())
		if platform.DmIsDir(p) && analytics.DmArchivePrefix(e.Name()) && cmdmisc.DmLexists(filepath.Join(p, name)) {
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
func intent(r *cmdmisc.ApplyRun, item pyx.Dict) pyx.Dict {
	ident, _ := pyx.DictGetOr(item, "id", nil).(string)
	kind, _ := pyx.DictGetOr(item, "kind", nil).(string)
	row := pyx.Dict{{K: "id", V: ident}, {K: "kind", V: kind}, {K: "ok", V: true}}
	switch kind {
	case "duplicate_skill", "unused_skill":
		row = append(row, pyx.DictItem{K: "undo_action", V: "restore"}, pyx.DictItem{K: "archives_before", V: avSortedSet(avArchivePaths(r.X, avItemName(ident)))})
	case "unused_mcp":
		row = append(row, pyx.DictItem{K: "undo_action", V: "enable"})
	case "cold_guard":
		row = append(row, pyx.DictItem{K: "undo_action", V: "lane"}, pyx.DictItem{K: "lane_result", V: pyx.Dict{{K: "before", V: analytics.AvColdConfigured(r.X)}, {K: "after", V: "ask"}}})
	case "keepwarm_auto":
		row = append(row, pyx.DictItem{K: "undo_action", V: "lane"},
			pyx.DictItem{K: "lane_result", V: pyx.Dict{{K: "before", V: r.X.C.ReadConfigFlag("keepwarm_auto", false)}, {K: "after", V: true}}})
	}
	return row
}

// validateToken is apply_safe.validate_token(facade, selected_ids, token).
func validateToken(r *cmdmisc.ApplyRun, selectedIDs []string, token string) bool {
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
	var picked []pyx.Dict
	for _, it := range avPlanItems(analytics.AvBuildPlan(r.X)) {
		if id, _ := pyx.DictGetOr(it, "id", nil).(string); seen[id] {
			picked = append(picked, it)
		}
	}
	return len(picked) == len(selectedIDs) && subtle.ConstantTimeCompare([]byte(token), []byte(analytics.AvPlanToken(picked))) == 1
}

// BackupSettings is daemon._backup_settings_file(SNAPSHOT_DIR / 'apply-safe-backups'):
// "" is None. shutil.copy2 keeps the modification time.
func BackupSettings(r *cmdmisc.ApplyRun) string {
	src := settingspkg.SsSettingsPath(r.X.C)
	st, err := os.Stat(src)
	if err != nil || !st.Mode().IsRegular() {
		return ""
	}
	dir := filepath.Join(r.X.C.Snap, "apply-safe-backups")
	r.Wrote = true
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

var avChangedError = pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Your setup changed since the plan was shown. Run it again."}}

// apply is apply_safe.apply(facade, plan, selected_ids, token).
func apply(r *cmdmisc.ApplyRun, selectedIDs []string, token string) pyx.Dict {
	x := r.X
	if !validateToken(r, selectedIDs, token) {
		return avChangedError
	}
	byID := map[string]pyx.Dict{}
	for _, it := range avPlanItems(analytics.AvBuildPlan(x)) {
		if id, ok := pyx.DictGetOr(it, "id", nil).(string); ok {
			byID[id] = it
		}
	}
	var selected []pyx.Dict
	for _, id := range selectedIDs {
		it, ok := byID[id]
		if !ok {
			return avChangedError
		}
		selected = append(selected, it)
	}
	if subtle.ConstantTimeCompare([]byte(token), []byte(analytics.AvPlanToken(selected))) != 1 {
		return avChangedError
	}
	receiptID := avUUIDHex()
	backup := BackupSettings(r)
	if backup == "" {
		return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Settings backup failed. Nothing was changed."}}
	}
	ids := make([]any, len(selectedIDs))
	for i, id := range selectedIDs {
		ids[i] = id
	}
	receipt := pyx.Dict{{K: "receipt_id", V: receiptID}, {K: "ts", V: avNowISO()}, {K: "items", V: []any{}}, {K: "backup_path", V: backup}}
	if !receiptOK(r, append(settingspkg.SsObjCopy(receipt), pyx.DictItem{K: "status", V: "pending"}, pyx.DictItem{K: "selected_ids", V: ids})) {
		return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Receipt could not be written. Nothing was changed."}}
	}
	trimsPath := filepath.Join(x.C.Snap, settingspkg.SsStructTrimsFile)
	prior := map[string]bool{}
	for _, t := range settingspkg.SsStructLoadTrims(settingspkg.SsStructReadJSONL(trimsPath)) {
		prior[t.IdKey] = true
	}
	var duplicates []pyx.Dict
	beforeArchives := map[string]map[string]bool{}
	for _, it := range selected {
		if pyx.DictGetOr(it, "kind", nil) == "duplicate_skill" {
			duplicates = append(duplicates, it)
			id := pyx.DictGetOr(it, "id", nil).(string)
			beforeArchives[id] = avArchivePaths(x, avItemName(id))
		}
	}
	dupResults := map[string]bool{}
	if len(duplicates) > 0 {
		try(r, func() {
			names := map[string]string{} // skill -> the content that was offered
			for _, it := range duplicates {
				AppendReceipt(r, pyx.Dict{{K: "receipt_id", V: receiptID}, {K: "status", V: "intent"}, {K: "item", V: intent(r, it)}})
				names[avItemName(pyx.DictGetOr(it, "id", nil).(string))], _ = pyx.DictGetOr(it, "content", nil).(string)
			}
			for _, n := range cleanupDuplicates(r, names, token, selectedIDs) {
				dupResults[n] = true
			}
		})
	}
	var rows []any
	for _, item := range selected {
		ident := pyx.DictGetOr(item, "id", nil).(string)
		kind, _ := pyx.DictGetOr(item, "kind", nil).(string)
		name := avItemName(ident)
		row := pyx.Dict{{K: "id", V: ident}, {K: "kind", V: kind}, {K: "undo_action", V: nil}, {K: "before", V: nil}, {K: "after", V: nil}, {K: "ok", V: false}}
		skill := kind == "duplicate_skill" || kind == "unused_skill"
		previous := map[string]bool{}
		if skill {
			previous = avArchivePaths(x, name)
			if b, ok := beforeArchives[ident]; ok {
				previous = b
			}
		}
		set := func(kv ...pyx.DictItem) {
			for _, p := range kv {
				row = quality.JsonObjSet(row, p.K, p.V)
			}
		}
		if exc := try(r, func() {
			if kind != "duplicate_skill" && kind != "autocompact_window" {
				AppendReceipt(r, pyx.Dict{{K: "receipt_id", V: receiptID}, {K: "status", V: "intent"}, {K: "item", V: intent(r, item)}})
			}
			switch kind {
			case "duplicate_skill":
				set(pyx.DictItem{K: "ok", V: dupResults[name]}, pyx.DictItem{K: "undo_action", V: "restore"}, pyx.DictItem{K: "before", V: name}, pyx.DictItem{K: "after", V: name})
			case "unused_skill":
				set(pyx.DictItem{K: "undo_action", V: "restore"}, pyx.DictItem{K: "before", V: name}, pyx.DictItem{K: "after", V: name})
				if !skillUnchanged(x, name, pyx.DictGetOr(item, "content", nil)) {
					set(pyx.DictItem{K: "ok", V: false}, pyx.DictItem{K: "error", V: "skill-changed"})
					return
				}
				set(pyx.DictItem{K: "ok", V: r.ManageSkill("archive", name)})
			case "unused_mcp":
				ok := ManageMCP(r, "disable", name)
				set(pyx.DictItem{K: "ok", V: ok}, pyx.DictItem{K: "undo_action", V: "enable"}, pyx.DictItem{K: "before", V: name}, pyx.DictItem{K: "after", V: name})
				if ok {
					set(pyx.DictItem{K: "applied", V: true})
					tokens := analytics.AvIntOf(pyx.DictGetOr(item, "tokens_per_request", nil))
					if tokens <= 0 {
						analytics.AvRaise("ValueError") // make_trim: a trim must shrink the item
					}
					ts := settingspkg.SsStructNowISO(time.Now())
					trim := pyx.Dict{
						{K: "kind", V: "trim"}, {K: "schema", V: int64(1)}, {K: "component", V: "mcp_tools"}, {K: "item", V: name},
						{K: "scope", V: "global"}, {K: "tokens_before", V: tokens}, {K: "tokens_after", V: int64(0)}, {K: "ts", V: ts},
						{K: "source", V: "apply_safe"}, {K: "tier", V: "estimated"}, {K: "evidence", V: backup}, {K: "origin", V: "apply_safe"},
						{K: "batch", V: ""}, {K: "note", V: ""}, {K: "id", V: settingspkg.SsStructTrimID("apply_safe", "global", "mcp_tools", name, ts)},
					}
					if !recordTrim(r, trimsPath, trim) {
						analytics.AvRaise("RuntimeError")
					}
					set(pyx.DictItem{K: "trim_id", V: pyx.DictGetOr(trim, "id", nil)})
				}
			case "autocompact_window":
				r.Wrote = true
				result := avCompactApply(x, item, func(setting pyx.Dict) {
					AppendReceipt(r, pyx.Dict{{K: "receipt_id", V: receiptID}, {K: "status", V: "intent"}, {K: "item", V: pyx.Dict{
						{K: "id", V: ident}, {K: "kind", V: kind}, {K: "ok", V: true}, {K: "undo_action", V: "restore_window"}, {K: "setting", V: setting}}}})
				})
				set(pyx.DictItem{K: "ok", V: pyx.PtQTruthy(pyx.DictGetOr(result, "ok", nil))}, pyx.DictItem{K: "undo_action", V: "restore_window"},
					pyx.DictItem{K: "before", V: pyx.DictGetOr(result, "before", nil)}, pyx.DictItem{K: "after", V: pyx.DictGetOr(result, "after", nil)},
					pyx.DictItem{K: "setting", V: result}, pyx.DictItem{K: "main_model", V: pyx.DictGetOr(item, "model", nil)},
					pyx.DictItem{K: "previous_window", V: pyx.DictGetOr(item, "current", nil)}, pyx.DictItem{K: "applied_at", V: avNowISO()})
			case "cold_guard", "keepwarm_auto":
				r.Wrote = true
				var result pyx.Dict
				if kind == "cold_guard" {
					result = avColdApply(x)
				} else {
					result = avKwApply(x, item)
				}
				set(pyx.DictItem{K: "ok", V: pyx.PtQTruthy(pyx.DictGetOr(result, "ok", nil))}, pyx.DictItem{K: "undo_action", V: "lane"},
					pyx.DictItem{K: "before", V: pyx.DictGetOr(result, "before", nil)}, pyx.DictItem{K: "after", V: pyx.DictGetOr(result, "after", nil)},
					pyx.DictItem{K: "lane_result", V: result})
			}
		}); exc != "" {
			set(pyx.DictItem{K: "ok", V: false}, pyx.DictItem{K: "error", V: exc})
		}
		if skill {
			added := map[string]bool{}
			for p := range avArchivePaths(x, name) {
				if !previous[p] {
					added[p] = true
				}
			}
			source := filepath.Join(x.C.Env.ClaudeDir, "skills", name)
			if len(added) == 1 && !cmdmisc.DmLexists(source) {
				var archive string
				for p := range added {
					archive = p
				}
				set(pyx.DictItem{K: "applied", V: true}, pyx.DictItem{K: "archive", V: archive})
				n := 0
				for _, t := range settingspkg.SsStructLoadTrims(settingspkg.SsStructReadJSONL(trimsPath)) {
					if !prior[t.IdKey] && settingspkg.SsStructObjVal(t.Row, "component") == "skills" && settingspkg.SsStructObjVal(t.Row, "item") == name {
						n++
					}
				}
				if n != 1 {
					set(pyx.DictItem{K: "ok", V: false}, pyx.DictItem{K: "error", V: "structural-trim-not-verified"})
				}
			} else if pyx.PtQTruthy(pyx.DictGetOr(row, "ok", nil)) {
				set(pyx.DictItem{K: "ok", V: false}, pyx.DictItem{K: "error", V: "archive-not-verified"})
			}
		}
		if !receiptOK(r, pyx.Dict{{K: "receipt_id", V: receiptID}, {K: "status", V: "item"}, {K: "item", V: row}}) {
			set(pyx.DictItem{K: "receipt_error", V: true})
			rows = append(rows, row)
			break
		}
		rows = append(rows, row)
	}
	if rows == nil {
		rows = []any{}
	}
	receipt = quality.JsonObjSet(receipt, "items", rows)
	data, err := os.ReadFile(settingspkg.SsSettingsPath(x.C))
	if err != nil {
		return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Changes were made but the receipt could not be completed."}, {K: "receipt", V: receipt}}
	}
	sum := sha256.Sum256(data)
	receipt = append(receipt, pyx.DictItem{K: "settings_after_sha256", V: hex.EncodeToString(sum[:])})
	if !receiptOK(r, append(settingspkg.SsObjCopy(receipt), pyx.DictItem{K: "status", V: "complete"})) {
		return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Changes were made but the receipt could not be completed."}, {K: "receipt", V: receipt}}
	}
	all := len(rows) == len(selected)
	for _, v := range rows {
		if !pyx.PtQTruthy(pyx.DictGetOr(v.(pyx.Dict), "ok", nil)) {
			all = false
		}
	}
	return pyx.Dict{{K: "ok", V: all}, {K: "receipt", V: receipt}}
}

// recordTrim is structural_ledger.record_trim(SNAPSHOT_DIR, trim).
func recordTrim(r *cmdmisc.ApplyRun, path string, trim pyx.Dict) bool {
	id := pyx.DictGetOr(trim, "id", nil)
	for _, row := range settingspkg.SsStructReadJSONL(path) {
		if settingspkg.SsStructGet(row, "kind") == "trim" && settingspkg.SsStructGet(row, "id") == id {
			return false
		}
	}
	if settingspkg.SsStructAppend(path, trim) != nil {
		analytics.AvRaise("OSError")
	}
	return true
}

// skillUnchanged: the skill folder still holds what the plan offered.
func skillUnchanged(x *analytics.AvCtx, name string, planned any) bool {
	digest, ok := analytics.AvSkillDigest(filepath.Join(x.C.Env.ClaudeDir, "skills", name))
	return ok && planned == digest
}

// cleanupDuplicates is dashboard.plugin_cleanup(dry_run=False, quiet=True,
// selected_items=names, plan_token=token, selected_ids=ids): the archived names.
// names maps each skill to the content the plan offered.
func cleanupDuplicates(r *cmdmisc.ApplyRun, names map[string]string, token string, selectedIDs []string) []string {
	x := r.X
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
	c := x.C
	registry := filepath.Join(c.Env.ClaudeDir, "plugins", "installed_plugins.json")
	cmdmisc.McInstallPaths(registry, func(string) bool { return true }) // the stale-cache read raises where Python's does
	var enabled pyx.Dict
	haveEnabled := false
	if settingspkg.SsIsRegular(settingspkg.SsSettingsPath(c)) {
		f := platform.ReadJSONOrSkip(settingspkg.SsSettingsPath(c), false)
		switch f.State {
		case platform.JsonFileBadUTF8:
			analytics.AvRaise("UnicodeDecodeError")
		case platform.JsonFileOK:
			settings, isObj := f.V.(pyx.Dict)
			if !isObj {
				analytics.AvRaise("AttributeError")
			}
			if v := pyx.DictGetOr(settings, "enabledPlugins", nil); v != nil {
				o, isObj := v.(pyx.Dict)
				if !isObj {
					analytics.AvRaise("AttributeError")
				}
				enabled, haveEnabled = o, true
			}
		}
	}
	plugin := map[string][]string{}
	for _, p := range cmdmisc.McInstallPaths(registry, func(key string) bool {
		return !haveEnabled || pyx.PtQTruthy(pyx.DictGetOr(enabled, key, false))
	}) {
		skills := filepath.Join(p, "skills")
		if !quality.PtQExists(p) || !platform.IsDirFollow(skills) {
			continue
		}
		for _, item := range cmdmisc.McSubdirs(skills) {
			if quality.PtQExists(filepath.Join(item, "SKILL.md")) {
				plugin[filepath.Base(item)] = append(plugin[filepath.Base(item)], item)
			}
		}
	}
	skillsDir := filepath.Join(c.Env.ClaudeDir, "skills")
	var overlaps []string
	if quality.PtQExists(skillsDir) && len(plugin) > 0 {
		for _, item := range cmdmisc.McSubdirs(skillsDir) {
			name := filepath.Base(item)
			if !quality.PtQExists(filepath.Join(item, "SKILL.md")) {
				continue
			}
			if dup, _ := analytics.AvSkillDuplicate(item, plugin[name]); dup {
				overlaps = append(overlaps, item)
			}
		}
	}
	var done []string
	archive := filepath.Join(c.Env.ClaudeDir, "_backups", "skills-deduped-"+quality.LocalNaive(c.Env, time.Now()).Format("20060102"))
	for _, item := range overlaps {
		name := filepath.Base(item)
		if planned, ok := names[name]; !ok || !skillUnchanged(x, name, planned) {
			continue
		}
		r.Wrote = true
		if os.MkdirAll(archive, 0o777) != nil {
			continue
		}
		dest := filepath.Join(archive, name)
		if quality.PtQExists(dest) {
			continue
		}
		if cmdmisc.McArchiveSkill(item, dest) != nil {
			continue
		}
		cmdmisc.DmRecordSkillArchive(c, name, dest)
		done = append(done, name)
	}
	return done
}

// ManageMCP is dashboard._manage_mcp(action, name) with its printed lines.
func ManageMCP(r *cmdmisc.ApplyRun, action, name string) bool {
	c := r.X.C
	settings, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		c.Print("  settings.json not found, empty, or unreadable")
		return false
	}
	active, disabled := analytics.DmServers(settings, "mcpServers"), analytics.DmServers(settings, analytics.DmDisabledMCPKey)
	r.Wrote = true
	if action == "disable" {
		config, has := pyx.DictGet(active, name)
		if !has {
			c.Print("  MCP server '" + name + "' not found in active servers.")
			return false
		}
		active = settingspkg.SsObjDel(active, name)
		disabled = quality.JsonObjSet(disabled, name, config)
		settings = quality.JsonObjSet(settings, analytics.DmDisabledMCPKey, disabled)
		settings = quality.JsonObjSet(settings, "mcpServers", active)
		if settingspkg.SsWriteSettingsUser(c, settings) {
			c.Print("  Disabled MCP server: " + name)
			return true
		}
		c.Warn("  Could not disable MCP server '" + name + "'; settings.json was not changed.\n")
		return false
	}
	config, has := pyx.DictGet(disabled, name)
	if !has {
		c.Print("  MCP server '" + name + "' not found in disabled servers.")
		return false
	}
	disabled = settingspkg.SsObjDel(disabled, name)
	active = quality.JsonObjSet(active, name, config)
	settings = quality.JsonObjSet(settings, "mcpServers", active)
	if len(disabled) > 0 {
		settings = quality.JsonObjSet(settings, analytics.DmDisabledMCPKey, disabled)
	} else {
		settings = settingspkg.SsObjDel(settings, analytics.DmDisabledMCPKey)
	}
	if settingspkg.SsMisc2WriteRemovingAs(c, settings, analytics.DmDisabledMCPKey, true) {
		c.Print("  Enabled MCP server: " + name)
		return true
	}
	c.Warn("  Could not enable MCP server '" + name + "'; settings.json was not changed.\n")
	return false
}

// avJSONBytes is json.loads(raw bytes): the value, or the class of the raise.
func avJSONBytes(data []byte) (any, string) {
	s := string(data)
	s = strings.TrimPrefix(s, string(rune(0xFEFF)))
	if !utf8.ValidString(s) {
		return nil, "UnicodeDecodeError"
	}
	v, err := pyx.Loads(s)
	if err != nil {
		return nil, "ValueError" // JSONDecodeError (a judged-unsure document counts the same)
	}
	return v, ""
}

// RestoreFormat is apply_safe._restore_settings_format(facade, backup).
func RestoreFormat(r *cmdmisc.ApplyRun, backup string) bool {
	original, err := os.ReadFile(backup)
	if err != nil {
		analytics.AvRaise("OSError")
	}
	originalData, exc := avJSONBytes(original)
	if exc != "" {
		analytics.AvRaise(exc)
	}
	release, ok := avSettingsLock(r.X.C)
	if !ok {
		return false
	}
	defer release()
	settings := settingspkg.SsSettingsPath(r.X.C)
	path, ok := platform.ResolveExisting(settings)
	if !ok {
		analytics.AvRaise("OSError")
	}
	current, err := os.ReadFile(path)
	if err != nil {
		analytics.AvRaise("OSError")
	}
	currentData, exc := avJSONBytes(current)
	if exc != "" {
		analytics.AvRaise(exc)
	}
	if !settingspkg.SsPyEqual(currentData, originalData) {
		return true
	}
	r.Wrote = true
	tmp, err := os.CreateTemp(filepath.Dir(path), ".apply-safe-*")
	if err != nil {
		analytics.AvRaise("OSError")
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
		analytics.AvRaise("OSError")
	}
	// Checked again before every replace attempt: a retry must not land the
	// original on top of a write that happened while the target was busy.
	unchanged := func() bool {
		again, ok := platform.ResolveExisting(settings)
		if !ok {
			analytics.AvRaise("OSError") // resolve(strict=True): FileNotFoundError
		}
		if !strings.EqualFold(again, path) {
			return false
		}
		now, err := os.ReadFile(path)
		if err != nil {
			analytics.AvRaise("OSError")
		}
		return string(now) == string(current)
	}
	if err := platform.ReplaceFileIf(name, path, unchanged); errors.Is(err, platform.ErrReplaceTargetChanged) {
		return false
	} else if err != nil {
		analytics.AvRaise("OSError")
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

// Undo is apply_safe.undo(facade, receipt_id).
func Undo(r *cmdmisc.ApplyRun, receiptID string) pyx.Dict {
	x := r.X
	rows := Receipts(x)
	strOf := func(o pyx.Dict, k string) string { s, _ := pyx.DictGetOr(o, k, nil).(string); return s }
	listOf := func(o pyx.Dict, k string, def any) []any {
		v := pyx.DictGetOr(o, k, def)
		l, ok := v.([]any)
		if !ok {
			pyx.Fail("receipt list that is not a list")
		}
		return l
	}
	itemDict := func(v any) pyx.Dict {
		o, ok := v.(pyx.Dict)
		if !ok {
			pyx.Fail("receipt item that is not a dict")
		}
		return o
	}
	itemID := func(o pyx.Dict) string {
		v, has := pyx.DictGet(o, "id")
		s, ok := v.(string)
		if !has || !ok {
			pyx.Fail("receipt item without a str id")
		}
		return s
	}
	var previous []pyx.Dict
	for _, row := range rows {
		if v, ok := pyx.DictGetOr(row, "undo_of", nil).(string); ok && v == receiptID {
			previous = append(previous, row)
		}
	}
	for _, row := range previous {
		if pyx.PtQTruthy(pyx.DictGetOr(row, "ok", nil)) {
			return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "This receipt was already undone."}}
		}
	}
	restored := map[string]bool{}
	for _, row := range previous {
		for _, v := range listOf(row, "items", []any{}) {
			it := itemDict(v)
			if pyx.PtQTruthy(pyx.DictGetOr(it, "ok", nil)) {
				restored[itemID(it)] = true
			}
		}
	}
	var receipt pyx.Dict
	for i := len(rows) - 1; i >= 0; i-- {
		if strOf(rows[i], "receipt_id") == receiptID && pyx.DictGetOr(rows[i], "status", nil) == "complete" {
			receipt = rows[i]
			break
		}
	}
	if receipt == nil {
		var pending pyx.Dict
		for i := len(rows) - 1; i >= 0; i-- {
			if strOf(rows[i], "receipt_id") == receiptID && pyx.DictGetOr(rows[i], "status", nil) == "pending" {
				pending = rows[i]
				break
			}
		}
		if pending == nil {
			return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Receipt not found."}}
		}
		byID := pyx.Dict{}
		for _, row := range rows {
			st := pyx.DictGetOr(row, "status", nil)
			if strOf(row, "receipt_id") != receiptID || (st != "intent" && st != "item") {
				continue
			}
			v := pyx.DictGetOr(row, "item", nil)
			if !pyx.PtQTruthy(v) {
				continue
			}
			it := itemDict(v)
			if id := pyx.DictGetOr(it, "id", nil); pyx.PtQTruthy(id) {
				s, ok := id.(string)
				if !ok {
					pyx.Fail("receipt item id that is not a str")
				}
				byID = quality.JsonObjSet(byID, s, settingspkg.SsObjCopy(it))
			}
		}
		items := make([]any, 0, len(byID))
		for _, kv := range byID {
			it := kv.V.(pyx.Dict)
			if before, has := pyx.DictGet(it, "archives_before"); has {
				id := itemID(it)
				if !strings.Contains(id, ":") {
					pyx.Fail("archived item id without a name")
				}
				list, ok := before.([]any)
				if !ok {
					pyx.Fail("archives_before that is not a list")
				}
				had := map[string]bool{}
				for _, p := range list {
					s, ok := p.(string)
					if !ok {
						pyx.Fail("archive path that is not a str")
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
	bp, has := pyx.DictGet(receipt, "backup_path")
	backup, isStr := bp.(string)
	if !has || !isStr {
		pyx.Fail("receipt without a str backup_path")
	}
	unavailable := pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Settings backup is unavailable."}}
	resolvedBackup := settingspkg.SsResolveLoose(backup)
	backupsDir := settingspkg.SsResolveLoose(filepath.Join(x.C.Snap, "apply-safe-backups"))
	if !avWithin(resolvedBackup, backupsDir) {
		return unavailable
	}
	raw, err := os.ReadFile(backup)
	if err != nil || !utf8.Valid(raw) {
		return unavailable
	}
	text := strings.ReplaceAll(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\r", "\n")
	original, jerr := pyx.Loads(text)
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.Fail("backup JSON this port does not judge")
	}
	if jerr != nil {
		return unavailable
	}
	var results []any
	items := listOf(receipt, "items", nil)
	for i := len(items) - 1; i >= 0; i-- {
		it := itemDict(items[i])
		if !(pyx.PtQTruthy(pyx.DictGetOr(it, "ok", nil)) || pyx.PtQTruthy(pyx.DictGetOr(it, "applied", nil))) || restored[itemID(it)] {
			continue
		}
		ident := itemID(it)
		action := pyx.DictGetOr(it, "undo_action", nil)
		name := avItemName(ident)
		ok := false
		if try(r, func() {
			switch action {
			case "restore":
				parent := filepath.Join(x.C.Env.ClaudeDir, "_backups")
				entries, err := os.ReadDir(parent)
				if err != nil {
					analytics.AvRaise("OSError")
				}
				var cands []string
				for _, e := range entries {
					p := filepath.Join(parent, e.Name())
					if platform.DmIsDir(p) && analytics.DmArchivePrefix(e.Name()) && quality.PtQExists(filepath.Join(p, name)) {
						cands = append(cands, filepath.Join(p, name))
					}
				}
				// sorted(Path, reverse=True): same parent and leaf, so the archive
				// directory decides, compared case-folded like PureWindowsPath.
				dirKey := func(p string) string { return strings.ToLower(filepath.Base(filepath.Dir(p))) }
				sort.SliceStable(cands, func(a, b int) bool { return dirKey(cands[a]) > dirKey(cands[b]) })
				if len(cands) > 0 && pyx.DictGetOr(it, "archive", nil) == cands[0] {
					ok = r.ManageSkill("restore", name)
				}
			case "enable":
				current, valid := settingspkg.SsSettingsReadForWrite(x.C)
				orig, isObj := original.(pyx.Dict)
				if !isObj {
					analytics.AvRaise("AttributeError")
				}
				servers := pyx.DictGetOr(orig, "mcpServers", nil)
				if !pyx.PtQTruthy(servers) {
					servers = pyx.Dict{}
				}
				so, isObj := servers.(pyx.Dict)
				if !isObj {
					analytics.AvRaise("AttributeError")
				}
				oldConfig := pyx.DictGetOr(so, name, nil)
				dis := pyx.DictGetOr(current, analytics.DmDisabledMCPKey, nil)
				if !pyx.PtQTruthy(dis) {
					dis = pyx.Dict{}
				}
				do, isObj := dis.(pyx.Dict)
				if !isObj {
					analytics.AvRaise("AttributeError")
				}
				if valid && oldConfig != nil && settingspkg.SsPyEqual(pyx.DictGetOr(do, name, nil), oldConfig) {
					act := pyx.DictGetOr(current, "mcpServers", nil)
					if !pyx.PtQTruthy(act) {
						act = pyx.Dict{}
					}
					ao, isObj := act.(pyx.Dict)
					if !isObj {
						pyx.Fail("mcpServers that is not a dict")
					}
					if _, inActive := pyx.DictGet(ao, name); !inActive {
						ok = ManageMCP(r, "enable", name)
					}
				}
			case "restore_window":
				setting := pyx.DictGetOr(it, "setting", nil)
				if !pyx.PtQTruthy(setting) {
					setting = pyx.Dict{}
				}
				so, isObj := setting.(pyx.Dict)
				if !isObj {
					analytics.AvRaise("AttributeError")
				}
				r.Wrote = true
				ok = avCompactUndo(x, so)
			case "lane":
				lane := pyx.DictGetOr(it, "lane_result", nil)
				if !pyx.PtQTruthy(lane) {
					lane = pyx.Dict{}
				}
				lo, isObj := lane.(pyx.Dict)
				if !isObj {
					analytics.AvRaise("AttributeError")
				}
				kind, _ := pyx.DictGet(it, "kind")
				switch kind {
				case "cold_guard":
					r.Wrote = true
					ok = avColdUndo(x, lo)
				case "keepwarm_auto":
					r.Wrote = true
					ok = avKwUndo(x, lo)
				default:
					analytics.AvRaise("ModuleNotFoundError")
				}
			}
			if tid := pyx.DictGetOr(it, "trim_id", nil); ok && pyx.PtQTruthy(tid) {
				r.Wrote = true
				close := pyx.Dict{{K: "kind", V: "close"}, {K: "trim_id", V: tid}, {K: "ts", V: settingspkg.SsStructNowISO(time.Now())}, {K: "reason", V: "apply-safe undo"}}
				if settingspkg.SsStructAppend(filepath.Join(x.C.Snap, settingspkg.SsStructTrimsFile), close) != nil {
					analytics.AvRaise("OSError")
				}
			}
		}) != "" {
			ok = false
		}
		results = append(results, pyx.Dict{{K: "id", V: ident}, {K: "ok", V: ok}})
	}
	if results == nil {
		results = []any{}
	}
	allOK := true
	for _, v := range results {
		if !pyx.PtQTruthy(pyx.DictGetOr(v.(pyx.Dict), "ok", nil)) {
			allOK = false
		}
	}
	var result pyx.Dict
	failed := avCatchOnly(func() {
		formatOK := false
		if allOK {
			formatOK = RestoreFormat(r, backup)
		}
		result = pyx.Dict{{K: "receipt_id", V: avUUIDHex()}, {K: "undo_of", V: receiptID}, {K: "ts", V: avNowISO()},
			{K: "items", V: results}, {K: "ok", V: allOK && formatOK}}
		AppendReceipt(r, result)
	}, "OSError", "ValueError", "UnicodeDecodeError", "TypeError")
	if failed != "" {
		return pyx.Dict{{K: "ok", V: false}, {K: "error", V: "Undo could not be fully recorded."}, {K: "items", V: results}}
	}
	return result
}
