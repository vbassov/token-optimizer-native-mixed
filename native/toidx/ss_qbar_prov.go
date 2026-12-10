package main

// ss_qbar_prov.go: the provenance record setup_quality_bar writes after the
// cache hook landed (skills/token-optimizer/scripts/hook_provenance.py):
//
//	entry_context, iter_contexts, contexts_of, added_contexts, settings_key
//	record_written -> _contexts_status -> _record_entries
//	_update (OS lock, load_ledger, corrupt move-aside, _merge_pending,
//	         _write_atomic), _queue, _record_failed
//
// The lock is _exclusive (ssResetLock, ss_compact_lock_*.go: msvcrt-compatible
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
)

// ssQBarEntryContext is hook_provenance.entry_context: [event, matcher,
// type-or-nil, command], or nil.
func ssQBarEntryContext(event string, group, hook any) []any {
	g, ok1 := group.(jsonObj)
	h, ok2 := hook.(jsonObj)
	if !ok1 || !ok2 {
		return nil
	}
	matcher, mOK := ptQGet(g, "matcher", "").(string)
	command, cOK := ptQGet(h, "command", nil).(string)
	if !mOK || !cOK || command == "" {
		return nil
	}
	ht := ptQGet(h, "type", nil)
	if _, isStr := ht.(string); ht != nil && !isStr {
		return nil
	}
	return []any{event, matcher, ht, command}
}

// ssQBarIterContexts is hook_provenance.iter_contexts(settings).
func ssQBarIterContexts(settings any) [][]any {
	s, ok := settings.(jsonObj)
	if !ok {
		return nil
	}
	hooks, ok := ptQGet(s, "hooks", nil).(jsonObj)
	if !ok {
		return nil
	}
	var out [][]any
	for _, ev := range hooks {
		groups, ok := ev.v.([]any)
		if !ok {
			continue
		}
		for _, g := range groups {
			grp, ok := g.(jsonObj)
			if !ok {
				continue
			}
			entries, ok := ptQGet(grp, "hooks", nil).([]any)
			if !ok {
				continue
			}
			for _, h := range entries {
				if ctx := ssQBarEntryContext(ev.k, g, h); ctx != nil {
					out = append(out, ctx)
				}
			}
		}
	}
	return out
}

// ssQBarCtxKey is a context as a multiset key (tuple equality).
func ssQBarCtxKey(ctx []any) string { return jsonDumps(ctx, true, false) }

// ssQBarContextsOf is hook_provenance.contexts_of(settings).
func ssQBarContextsOf(settings any) map[string]int {
	counts := map[string]int{}
	for _, ctx := range ssQBarIterContexts(settings) {
		counts[ssQBarCtxKey(ctx)]++
	}
	return counts
}

// ssQBarAddedContexts is hook_provenance.added_contexts(before, after, [cmd]).
func ssQBarAddedContexts(before map[string]int, after any, cmd string) [][]any {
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
	contexts [][]any // added_contexts(before, after, [hook_cmd])
	source   string  // "" = setup_quality_bar
}

// ssQBarPlanRecord plans record_written(facade, before, after, [cmd],
// "setup_quality_bar") before the settings write.
func ssQBarPlanRecord(c *ssCtx, before map[string]int, after jsonObj, cmd string) *ssQBarRecord {
	sp := ssSettingsPath(c)
	return &ssQBarRecord{
		ledger:   filepath.Join(ssHealDir(c), "hook_provenance.json"),
		key:      strings.ReplaceAll(ssPyLower(ssResolveLoose(sp)), "/", `\`),
		settings: sp,
		contexts: ssQBarAddedContexts(before, after, cmd),
	}
}

// ssQBarRecordWritten is hook_provenance.record_written after a landed
// write. It never raises (an aborted heal-log line is swallowed).
func ssQBarRecordWritten(c *ssCtx, r *ssQBarRecord) {
	defer swallowAs[ssHealAbort]()
	if r == nil {
		return
	}
	if len(r.contexts) == 0 {
		if ssLedgerHasPending(r.ledger) { // an earlier run's queued record lands now
			ssQBarLedgerUpdate(r.ledger, nil)
		}
		return
	}
	source := r.source
	if source == "" {
		source = ssQBarSource
	}
	status := "failed"
	if ssHealEnsureDir(c) != "" {
		now := json.Number(strconv.FormatInt(time.Now().Unix(), 10))
		entries := jsonObj{}
		for _, ctx := range r.contexts {
			entries = jsonObjSet(entries, ssSha256Hex(jsonDumps(ctx, true, false)),
				jsonObj{{"source", source}, {"ts", now}, {"cmd", ssSha256Hex(ctx[3].(string))}})
		}
		status = ssQBarRecordEntries(r.ledger, "contexts", r.key, entries)
	}
	if status != "ok" {
		reason := "not recorded; a later malformed copy will be kept, never removed"
		if status == "queued" {
			reason = "queued beside the ledger; lands with the next ledger write"
		}
		ssHealLog(c, "hook_provenance_record_failed", jsonObj{
			{"source", source}, {"entries", len(r.contexts)}, {"queued", status == "queued"},
			{"settings", r.settings}, {"reason", reason}})
	}
}

// ssQBarRecordEntries is _record_entries: "ok", "queued" or "failed".
func ssQBarRecordEntries(ledger, section, key string, entries jsonObj) string {
	mutate := func(data jsonObj) (jsonObj, bool) {
		sec, _ := ptQGet(data, section, nil).(jsonObj)
		target, ok := ptQGet(sec, key, nil).(jsonObj)
		if !ok {
			target = jsonObj{}
		}
		changed := false
		for _, kv := range entries {
			if !ssObjHas(target, kv.k) {
				target = jsonObjSet(target, kv.k, kv.v)
				changed = true
			}
		}
		return jsonObjSet(data, section, jsonObjSet(sec, key, target)), changed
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
func ssQBarEmptyLedger() jsonObj {
	return jsonObj{{"version", json.Number("1")}, {"files", jsonObj{}}, {"seeded", jsonObj{}},
		{"reported", jsonObj{}}, {"contexts", jsonObj{}}, {"contexts_seeded", jsonObj{}}}
}

// ssQBarIsOne is `v == 1` (True and 1.0 included).
func ssQBarIsOne(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case json.Number:
		if pyNumberIsInt(x) {
			return pyIntRepr(x) == "1"
		}
		return pyFloatOf(x) == 1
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
	if st.Size() > ptQMaxJSONFile {
		ptQFail("qbar_ledger_too_large")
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
	v, err := jsonLoads(string(raw))
	if err != nil {
		if errors.Is(err, errPyJSONDecode) {
			return nil, false
		}
		ptQFail("qbar_ledger_json_unjudged")
	}
	return v, true
}

// ssQBarLoadLedger is hook_provenance.load_ledger: the whole ledger and its
// status (ok, missing, unreadable, corrupt).
func ssQBarLoadLedger(path string) (jsonObj, string) {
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
	data, isObj := v.(jsonObj)
	if isObj {
		if n, isNum := ptQGet(data, "version", nil).(json.Number); isNum && pyNumberIsInt(n) && pyIntRepr(n) != "1" {
			return ssQBarEmptyLedger(), "unreadable" // another version's ledger
		}
	}
	valid := isObj && ssQBarIsOne(ptQGet(data, "version", nil)) &&
		ssRecordsOK(ptQGet(data, "files", nil)) && ssRecordsOK(ptQGet(data, "contexts", jsonObj{}))
	if valid {
		_, ok1 := ptQGet(data, "contexts_seeded", jsonObj{}).(jsonObj)
		_, ok2 := ptQGet(data, "seeded", jsonObj{}).(jsonObj)
		rep, ok3 := ptQGet(data, "reported", jsonObj{}).(jsonObj)
		valid = ok1 && ok2 && ok3
		for _, kv := range rep {
			list, isList := kv.v.([]any)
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
	data = ssObjCopy(data)
	for _, s := range []string{"seeded", "reported", "contexts", "contexts_seeded"} {
		if !ssObjHas(data, s) {
			data = jsonObjSet(data, s, jsonObj{})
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
func ssQBarMergePending(path string, data jsonObj) (jsonObj, []string) {
	qdir := path + ".pending"
	var merged []string
	for _, name := range ssQBarQueued(qdir) {
		p := filepath.Join(qdir, name)
		raw, _, err := ssQBarReadRegular(p)
		if err != nil {
			continue // unreadable now; retried on the next write
		}
		v, ok := ssQBarLoads(raw)
		body, isObj := v.(jsonObj)
		if !ok || !isObj {
			merged = append(merged, p)
			continue
		}
		section, ok1 := jsonObjGet(body, "section")
		key, ok2 := jsonObjGet(body, "key")
		entries, ok3 := jsonObjGet(body, "entries")
		if !ok1 || !ok2 || !ok3 {
			merged = append(merged, p) // KeyError
			continue
		}
		sec, sOK := section.(string)
		k, kOK := key.(string)
		if !sOK || (sec != "files" && sec != "contexts") || !kOK || !ssRecordsOK(jsonObj{{k, entries}}) {
			merged = append(merged, p)
			continue
		}
		secObj, _ := ptQGet(data, sec, nil).(jsonObj)
		target, isObj := ptQGet(secObj, k, nil).(jsonObj)
		if !isObj {
			target = jsonObj{}
		}
		for _, kv := range entries.(jsonObj) {
			if !ssObjHas(target, kv.k) {
				target = jsonObjSet(target, kv.k, kv.v)
			}
		}
		data = jsonObjSet(data, sec, jsonObjSet(secObj, k, target))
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
	case jsonObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		kvs := append(jsonObj{}, x...)
		sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].k < kvs[j].k })
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			jsonDumpStr(b, kv.k, true)
			b.WriteString(": ")
			ssQBarDumpLedger(b, kv.v, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		jsonDumpTo(b, v, true, true)
	}
}

// ssQBarAtomicText is mkstemp(dir, prefix, suffix) + a text-mode write
// (CRLF) + fsync + os.replace onto dest. A dest in dir goes through
// writeFileAtomicSyncLoose; a queue record keeps its temp outside the queue
// folder (the merge lists that folder) and only shares the retried replace.
// A failed fsync is ignored on both paths.
func ssQBarAtomicText(dir, pattern, dest, text string) bool {
	data := strings.ReplaceAll(text, "\n", "\r\n")
	if samePath(dir, filepath.Dir(dest)) {
		return writeFileAtomicSyncLoose(dest, []byte(data), 0o600) == nil
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(data)
	_ = tmp.Sync()
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		if replaceFile(name, dest) == nil {
			return true
		}
	}
	_ = os.Remove(name)
	return false
}

// ssQBarLedgerUpdate is hook_provenance._update(path, mutate): (written,
// reset). mutate nil is `lambda data: False`. It runs after the settings
// write, so a ledger this port cannot judge is "not written" (the caller then
// queues the record), never a hand-off.
func ssQBarLedgerUpdate(path string, mutate func(jsonObj) (jsonObj, bool)) (written, reset bool) {
	if catchSkip(func() { written, reset = ssQBarLedgerUpdateRaw(path, mutate) }) != nil {
		return false, false
	}
	return written, reset
}

func ssQBarLedgerUpdateRaw(path string, mutate func(jsonObj) (jsonObj, bool)) (written, reset bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false, false
	}
	release, held := ssResetLock(path+".flock", 2*time.Second)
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
func ssQBarQueue(path, section, key string, entries jsonObj) bool {
	digests := make([]string, 0, len(entries))
	for _, kv := range entries {
		digests = append(digests, kv.k)
	}
	sort.Strings(digests)
	name := ssSha256Hex(jsonDumps([]any{section, key, digests}, true, false))
	qdir := path + ".pending"
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return false
	}
	body := jsonDumps(jsonObj{{"section", section}, {"key", key}, {"entries", entries}}, true, false)
	return ssQBarAtomicText(filepath.Dir(qdir), ".hook_provenance-q-*.tmp", filepath.Join(qdir, name), body)
}
