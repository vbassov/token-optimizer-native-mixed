package sessionstart

// ss_qbar_prov.go: the provenance record setup_quality_bar writes after the
// cache hook landed (skills/token-optimizer/scripts/hook_provenance.py):
//
//	entry_context, iter_contexts, contexts_of, added_contexts, settings_key
//	record_written -> _contexts_status -> _record_entries
//	_update (OS lock, load_ledger, corrupt move-aside, _merge_pending,
//	         _write_atomic), _queue, _record_failed
//
// The lock is _exclusive (settings.SsResetLock, ss_compact_lock_*.go: msvcrt-compatible
// byte-0 lock on Windows). Everything the record needs that could hand off
// (the settings_key resolve) is planned before the settings write.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssQBarEntryContext is hook_provenance.entry_context: [event, matcher,
// type-or-nil, command], or nil.
func ssQBarEntryContext(event string, group, hook any) []any {
	g, ok1 := group.(pyx.JsonObj)
	h, ok2 := hook.(pyx.JsonObj)
	if !ok1 || !ok2 {
		return nil
	}
	matcher, mOK := pyx.PtQGet(g, "matcher", "").(string)
	command, cOK := pyx.PtQGet(h, "command", nil).(string)
	if !mOK || !cOK || command == "" {
		return nil
	}
	ht := pyx.PtQGet(h, "type", nil)
	if _, isStr := ht.(string); ht != nil && !isStr {
		return nil
	}
	return []any{event, matcher, ht, command}
}

// ssQBarIterContexts is hook_provenance.iter_contexts(settings).
func ssQBarIterContexts(settings any) [][]any {
	s, ok := settings.(pyx.JsonObj)
	if !ok {
		return nil
	}
	hooks, ok := pyx.PtQGet(s, "hooks", nil).(pyx.JsonObj)
	if !ok {
		return nil
	}
	var out [][]any
	for _, ev := range hooks {
		groups, ok := ev.V.([]any)
		if !ok {
			continue
		}
		for _, g := range groups {
			grp, ok := g.(pyx.JsonObj)
			if !ok {
				continue
			}
			entries, ok := pyx.PtQGet(grp, "hooks", nil).([]any)
			if !ok {
				continue
			}
			for _, h := range entries {
				if ctx := ssQBarEntryContext(ev.K, g, h); ctx != nil {
					out = append(out, ctx)
				}
			}
		}
	}
	return out
}

// ssQBarCtxKey is a context as a multiset key (tuple equality).
func ssQBarCtxKey(ctx []any) string { return pyx.JsonDumps(ctx, true, false) }

// SsQBarContextsOf is hook_provenance.contexts_of(settings).
func SsQBarContextsOf(settings any) map[string]int {
	counts := map[string]int{}
	for _, ctx := range ssQBarIterContexts(settings) {
		counts[ssQBarCtxKey(ctx)]++
	}
	return counts
}

// SsQBarAddedContexts is hook_provenance.added_contexts(before, after, [cmd]).
func SsQBarAddedContexts(before map[string]int, after any, cmd string) [][]any {
	remaining := map[string]int{}
	for k, v := range before {
		remaining[k] = v
	}
	var added [][]any
	for _, ctx := range ssQBarIterContexts(after) {
		if ctx[3] != cmd {
			continue
		}
		k := ssQBarCtxKey(ctx)
		if remaining[k] > 0 {
			remaining[k]--
			continue
		}
		added = append(added, ctx)
	}
	return added
}

// ssQBarRecord is a planned record_written call.
type ssQBarRecord struct {
	ledger   string  // ledger_path_for(facade)
	key      string  // settings_key(SETTINGS_PATH)
	settings string  // str(SETTINGS_PATH)
	Contexts [][]any // added_contexts(before, after, [hook_cmd])
	Source   string  // "" = setup_quality_bar
}

// SsQBarPlanRecord plans record_written(facade, before, after, [cmd],
// "setup_quality_bar") before the settings write.
func SsQBarPlanRecord(c *settings.SsCtx, before map[string]int, after pyx.JsonObj, cmd string) *ssQBarRecord {
	sp := settings.SsSettingsPath(c)
	return &ssQBarRecord{
		ledger:   filepath.Join(settings.SsHealDir(c), "hook_provenance.json"),
		key:      strings.ReplaceAll(settings.SsPyLower(settings.SsResolveLoose(sp)), "/", `\`),
		settings: sp,
		Contexts: SsQBarAddedContexts(before, after, cmd),
	}
}

// SsQBarRecordWritten is hook_provenance.record_written after a landed
// write. It never raises (an aborted heal-log line is swallowed).
func SsQBarRecordWritten(c *settings.SsCtx, r *ssQBarRecord) {
	defer platform.SwallowAs[settings.SsHealAbort]()
	if r == nil {
		return
	}
	if len(r.Contexts) == 0 {
		if settings.SsLedgerHasPending(r.ledger) { // an earlier run's queued record lands now
			ssQBarLedgerUpdate(r.ledger, nil)
		}
		return
	}
	source := r.Source
	if source == "" {
		source = ssQBarSource
	}
	status := "failed"
	if settings.SsHealEnsureDir(c) != "" {
		now := json.Number(strconv.FormatInt(time.Now().Unix(), 10))
		entries := pyx.JsonObj{}
		for _, ctx := range r.Contexts {
			entries = quality.JsonObjSet(entries, settings.SsSha256Hex(pyx.JsonDumps(ctx, true, false)),
				pyx.JsonObj{{K: "source", V: source}, {K: "ts", V: now}, {K: "cmd", V: settings.SsSha256Hex(ctx[3].(string))}})
		}
		status = ssQBarRecordEntries(r.ledger, "contexts", r.key, entries)
	}
	if status != "ok" {
		reason := "not recorded; a later malformed copy will be kept, never removed"
		if status == "queued" {
			reason = "queued beside the ledger; lands with the next ledger write"
		}
		settings.SsHealLog(c, "hook_provenance_record_failed", pyx.JsonObj{
			{K: "source", V: source}, {K: "entries", V: len(r.Contexts)}, {K: "queued", V: status == "queued"},
			{K: "settings", V: r.settings}, {K: "reason", V: reason}})
	}
}

// ssQBarRecordEntries is _record_entries: "ok", "queued" or "failed".
func ssQBarRecordEntries(ledger, section, key string, entries pyx.JsonObj) string {
	mutate := func(data pyx.JsonObj) (pyx.JsonObj, bool) {
		sec, _ := pyx.PtQGet(data, section, nil).(pyx.JsonObj)
		target, ok := pyx.PtQGet(sec, key, nil).(pyx.JsonObj)
		if !ok {
			target = pyx.JsonObj{}
		}
		changed := false
		for _, kv := range entries {
			if !settings.SsObjHas(target, kv.K) {
				target = quality.JsonObjSet(target, kv.K, kv.V)
				changed = true
			}
		}
		return quality.JsonObjSet(data, section, quality.JsonObjSet(sec, key, target)), changed
	}
	if written, _ := ssQBarLedgerUpdate(ledger, mutate); written {
		return "ok"
	}
	if ssQBarQueue(ledger, section, key, entries) {
		return "queued"
	}
	return "failed"
}

// ssQBarEmptyLedger is hook_provenance._empty().
func ssQBarEmptyLedger() pyx.JsonObj {
	return pyx.JsonObj{{K: "version", V: json.Number("1")}, {K: "files", V: pyx.JsonObj{}}, {K: "seeded", V: pyx.JsonObj{}},
		{K: "reported", V: pyx.JsonObj{}}, {K: "contexts", V: pyx.JsonObj{}}, {K: "contexts_seeded", V: pyx.JsonObj{}}}
}

// ssQBarIsOne is `v == 1` (True and 1.0 included).
func ssQBarIsOne(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case json.Number:
		if pyx.NumberIsInt(x) {
			return pyx.IntRepr(x) == "1"
		}
		return pyx.FloatOf(x) == 1
	case float64:
		return x == 1
	}
	return false
}

// ssQBarReadRegular is hook_provenance._read_regular: (bytes, notFound, err).
func ssQBarReadRegular(p string) ([]byte, bool, error) {
	st, err := os.Stat(p)
	if err != nil {
		return nil, errors.Is(err, os.ErrNotExist), err
	}
	if !st.Mode().IsRegular() {
		return nil, false, errors.New("not a regular file")
	}
	if st.Size() > platform.JsonFileMax {
		pyx.PtQFail("qbar_ledger_too_large")
	}
	b, err := os.ReadFile(p)
	return b, false, err
}

// ssQBarLoads is raw.decode("utf-8") + json.loads: ok=false is a
// UnicodeDecodeError / ValueError.
func ssQBarLoads(raw []byte) (any, bool) {
	if !utf8.Valid(raw) {
		return nil, false
	}
	v, err := pyx.JsonLoads(string(raw))
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONDecode) {
			return nil, false
		}
		pyx.PtQFail("qbar_ledger_json_unjudged")
	}
	return v, true
}

// ssQBarLoadLedger is hook_provenance.load_ledger: the whole ledger and its
// status (ok, missing, unreadable, corrupt).
func ssQBarLoadLedger(path string) (pyx.JsonObj, string) {
	raw, notFound, err := ssQBarReadRegular(path)
	if err != nil {
		if notFound {
			return ssQBarEmptyLedger(), "missing"
		}
		return ssQBarEmptyLedger(), "unreadable"
	}
	v, ok := ssQBarLoads(raw)
	if !ok {
		return ssQBarEmptyLedger(), "corrupt"
	}
	data, isObj := v.(pyx.JsonObj)
	if isObj {
		if n, isNum := pyx.PtQGet(data, "version", nil).(json.Number); isNum && pyx.NumberIsInt(n) && pyx.IntRepr(n) != "1" {
			return ssQBarEmptyLedger(), "unreadable" // another version's ledger
		}
	}
	valid := isObj && ssQBarIsOne(pyx.PtQGet(data, "version", nil)) &&
		settings.SsRecordsOK(pyx.PtQGet(data, "files", nil)) && settings.SsRecordsOK(pyx.PtQGet(data, "contexts", pyx.JsonObj{}))
	if valid {
		_, ok1 := pyx.PtQGet(data, "contexts_seeded", pyx.JsonObj{}).(pyx.JsonObj)
		_, ok2 := pyx.PtQGet(data, "seeded", pyx.JsonObj{}).(pyx.JsonObj)
		rep, ok3 := pyx.PtQGet(data, "reported", pyx.JsonObj{}).(pyx.JsonObj)
		valid = ok1 && ok2 && ok3
		for _, kv := range rep {
			list, isList := kv.V.([]any)
			if !isList {
				valid = false
				break
			}
			for _, d := range list {
				if _, isStr := d.(string); !isStr {
					valid = false
				}
			}
		}
	}
	if !valid {
		return ssQBarEmptyLedger(), "corrupt"
	}
	data = settings.SsObjCopy(data)
	for _, s := range []string{"seeded", "reported", "contexts", "contexts_seeded"} {
		if !settings.SsObjHas(data, s) {
			data = quality.JsonObjSet(data, s, pyx.JsonObj{})
		}
	}
	return data, "ok"
}

func ssQBarIsHex64(n string) bool {
	return len(n) == 64 && strings.Trim(n, "0123456789abcdef") == ""
}

// ssQBarQueued is hook_provenance._queued: sorted record-file names.
func ssQBarQueued(qdir string) []string {
	ents, err := os.ReadDir(qdir) // sorted by name, as sorted() is for hex names
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		if ssQBarIsHex64(e.Name()) && e.Type().IsRegular() {
			out = append(out, e.Name())
		}
	}
	return out
}

// ssQBarMergePending is hook_provenance._merge_pending: the ledger with every
// well-formed queued record folded in, and the record files to delete once
// the write lands.
func ssQBarMergePending(path string, data pyx.JsonObj) (pyx.JsonObj, []string) {
	qdir := path + ".pending"
	var merged []string
	for _, name := range ssQBarQueued(qdir) {
		p := filepath.Join(qdir, name)
		raw, _, err := ssQBarReadRegular(p)
		if err != nil {
			continue // unreadable now; retried on the next write
		}
		v, ok := ssQBarLoads(raw)
		body, isObj := v.(pyx.JsonObj)
		if !ok || !isObj {
			merged = append(merged, p)
			continue
		}
		section, ok1 := pyx.JsonObjGet(body, "section")
		key, ok2 := pyx.JsonObjGet(body, "key")
		entries, ok3 := pyx.JsonObjGet(body, "entries")
		if !ok1 || !ok2 || !ok3 {
			merged = append(merged, p) // KeyError
			continue
		}
		sec, sOK := section.(string)
		k, kOK := key.(string)
		if !sOK || (sec != "files" && sec != "contexts") || !kOK || !settings.SsRecordsOK(pyx.JsonObj{{K: k, V: entries}}) {
			merged = append(merged, p)
			continue
		}
		secObj, _ := pyx.PtQGet(data, sec, nil).(pyx.JsonObj)
		target, isObj := pyx.PtQGet(secObj, k, nil).(pyx.JsonObj)
		if !isObj {
			target = pyx.JsonObj{}
		}
		for _, kv := range entries.(pyx.JsonObj) {
			if !settings.SsObjHas(target, kv.K) {
				target = quality.JsonObjSet(target, kv.K, kv.V)
			}
		}
		data = quality.JsonObjSet(data, sec, quality.JsonObjSet(secObj, k, target))
		merged = append(merged, p)
	}
	return data, merged
}

// ssQBarDumpLedger is json.dump(data, sort_keys=True, indent=1) (ensure_ascii).
func ssQBarDumpLedger(b *strings.Builder, v any, level int) {
	pad := func(n int) { b.WriteByte('\n'); b.WriteString(strings.Repeat(" ", n)) }
	switch x := v.(type) {
	case []any:
		if len(x) == 0 {
			b.WriteString("[]")
			return
		}
		b.WriteByte('[')
		for i, e := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			ssQBarDumpLedger(b, e, level+1)
		}
		pad(level)
		b.WriteByte(']')
	case pyx.JsonObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		kvs := append(pyx.JsonObj{}, x...)
		sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].K < kvs[j].K })
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyx.JsonDumpStr(b, kv.K, true)
			b.WriteString(": ")
			ssQBarDumpLedger(b, kv.V, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyx.JsonDumpTo(b, v, true, true)
	}
}

// ssQBarAtomicText is mkstemp(dir, prefix, suffix) + a text-mode write
// (CRLF) + fsync + os.replace onto dest. A dest in dir goes through
// platform.WriteFileAtomicSyncLoose; a queue record keeps its mkstemp-named temp
// outside the queue folder (the merge lists that folder). A failed fsync is
// ignored on both paths.
func ssQBarAtomicText(dir, pattern, dest, text string) bool {
	data := strings.ReplaceAll(text, "\n", "\r\n")
	if platform.SamePath(dir, filepath.Dir(dest)) {
		return platform.WriteFileAtomicSyncLoose(dest, []byte(data), 0o600) == nil
	}
	return platform.WriteFileAtomicVia(dest, platform.TempNameLike(dir, pattern), []byte(data), 0o600, platform.PtSyncLoose) == nil
}

// ssQBarLedgerUpdate is hook_provenance._update(path, mutate): (written,
// reset). mutate nil is `lambda data: False`. It runs after the settings
// write, so a ledger this port cannot judge is "not written" (the caller then
// queues the record), never a hand-off.
func ssQBarLedgerUpdate(path string, mutate func(pyx.JsonObj) (pyx.JsonObj, bool)) (written, reset bool) {
	if platform.CatchSkip(func() { written, reset = ssQBarLedgerUpdateRaw(path, mutate) }) != nil {
		return false, false
	}
	return written, reset
}

func ssQBarLedgerUpdateRaw(path string, mutate func(pyx.JsonObj) (pyx.JsonObj, bool)) (written, reset bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false, false
	}
	release, held := settings.SsResetLock(path+".flock", 2*time.Second)
	if !held {
		return false, false
	}
	defer release()
	data, status := ssQBarLoadLedger(path)
	if status == "unreadable" {
		return false, false
	}
	if status == "corrupt" {
		if os.Rename(path, path+".corrupt-"+strconv.FormatInt(time.Now().Unix(), 10)) != nil {
			return false, false
		}
		reset = true
	}
	changed := false
	if mutate != nil {
		data, changed = mutate(data)
	}
	data, pending := ssQBarMergePending(path, data)
	if !changed && !reset && len(pending) == 0 {
		return true, false
	}
	var b strings.Builder
	ssQBarDumpLedger(&b, data, 0)
	written = ssQBarAtomicText(filepath.Dir(path), ".hook_provenance-*.json", path, b.String())
	if written {
		for _, p := range pending {
			_ = os.Remove(p)
		}
	}
	return written, reset
}

// ssQBarQueue is hook_provenance._queue: one content-named record file in
// <ledger>.pending, true when it landed.
func ssQBarQueue(path, section, key string, entries pyx.JsonObj) bool {
	digests := make([]string, 0, len(entries))
	for _, kv := range entries {
		digests = append(digests, kv.K)
	}
	sort.Strings(digests)
	name := settings.SsSha256Hex(pyx.JsonDumps([]any{section, key, digests}, true, false))
	qdir := path + ".pending"
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return false
	}
	body := pyx.JsonDumps(pyx.JsonObj{{K: "section", V: section}, {K: "key", V: key}, {K: "entries", V: entries}}, true, false)
	return ssQBarAtomicText(filepath.Dir(qdir), ".hook_provenance-q-*.tmp", filepath.Join(qdir, name), body)
}
