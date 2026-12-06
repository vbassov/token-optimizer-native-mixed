package main

// ss_hset_ledger.go: the provenance record setup_all_hooks makes after its
// settings write (skills/token-optimizer/scripts/hook_provenance.py):
//
//	entry_context / iter_contexts / contexts_of   ssHSetIterContexts / ssHSetContextsOf
//	added_contexts + record_written               ssHSetRecordWritten
//	_contexts_status + _record_entries            ssHSetContextsStatus
//	_update (+ load_ledger, _merge_pending, _write_atomic)  ssHSetLedgerUpdate
//	_queue                                        ssHSetQueue
//	_record_failed                                (the heal-log line in ssHSetRecordWritten)
//
// The lock is _exclusive(<ledger>.flock, 2.0): ssResetLock (msvcrt byte-0
// lock, ss_compact_lock_*.go). The ledger is json.dump(sort_keys=True,
// indent=1) in text mode (CRLF). record_written never raises: every failure
// is a False the caller ignores.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ssHSetNow is int(time.time()) (a seam for the tests).
var ssHSetNow = func() int64 { return time.Now().Unix() }

// ssHSetEntry is one hook entry's context (event, matcher, type, command);
// typ is nil (None) or a string.
type ssHSetEntry struct {
	event, matcher string
	typ            any
	cmd            string
}

// key is json.dumps(list(context)): the tuple's identity and context_digest's input.
func (e ssHSetEntry) key() string {
	return pyDumps([]any{e.event, e.matcher, e.typ, e.cmd}, true, false)
}

// ssHSetIterContexts is iter_contexts(settings).
func ssHSetIterContexts(settings pyObj) []ssHSetEntry {
	hooks, ok := ptQGet(settings, "hooks", nil).(pyObj)
	if !ok {
		return nil
	}
	var out []ssHSetEntry
	for _, ev := range hooks {
		groups, ok := ev.v.([]any)
		if !ok {
			continue
		}
		for _, g := range groups {
			grp, ok := g.(pyObj)
			if !ok {
				continue
			}
			entries, ok := ptQGet(grp, "hooks", nil).([]any)
			if !ok {
				continue
			}
			matcher, mOK := ptQGet(grp, "matcher", "").(string)
			for _, h := range entries {
				ho, ok := h.(pyObj)
				if !ok || !mOK {
					continue
				}
				cmd, ok := ptQGet(ho, "command", nil).(string)
				if !ok || cmd == "" {
					continue
				}
				tv := ptQGet(ho, "type", nil)
				if _, isStr := tv.(string); tv != nil && !isStr {
					continue
				}
				out = append(out, ssHSetEntry{ev.k, matcher, tv, cmd})
			}
		}
	}
	return out
}

// ssHSetContextsOf is contexts_of(settings): the multiset, keyed by key().
func ssHSetContextsOf(settings pyObj) map[string]int {
	out := map[string]int{}
	for _, e := range ssHSetIterContexts(settings) {
		out[e.key()]++
	}
	return out
}

// ssHSetRecord is what record_written needs that could hand off: computed
// before the settings write.
type ssHSetRecord struct {
	ledger string // ledger_path_for(facade)
	key    string // settings_key(SETTINGS_PATH)
}

// ssHSetPrepareRecord resolves the settings key and reads the ledger and its
// queue once (read-only), so a JSON shape this port cannot judge hands off
// before anything is written.
func ssHSetPrepareRecord(c *ssCtx) ssHSetRecord {
	r := ssHSetRecord{
		ledger: filepath.Join(ssHealDir(c), "hook_provenance.json"),
		key:    strings.ReplaceAll(ssPyLower(ssResolveLoose(ssSettingsPath(c))), "/", `\`),
	}
	if f := ptQReadJSON(r.ledger, false); f.state == ptQFileOK {
		_ = ssHSetDumpLedger(f.v)
	}
	for _, p := range ssHSetQueued(r.ledger) {
		if f := ptQReadJSON(p, false); f.state == ptQFileOK {
			_ = ssHSetDumpLedger(f.v)
		}
	}
	return r
}

// ssHSetRecordWritten is record_written(facade, before, after, commands,
// "setup_all_hooks").
func ssHSetRecordWritten(c *ssCtx, r ssHSetRecord, before map[string]int, after pyObj, commands []any) {
	defer func() {
		if x := recover(); x != nil {
			if _, ok := x.(ssHealAbort); !ok { // _settings_heal_log raising: swallowed
				panic(x)
			}
		}
	}()
	wanted := map[string]bool{}
	for _, cmd := range commands {
		if s, ok := cmd.(string); ok {
			wanted[s] = true
		}
	}
	remaining := make(map[string]int, len(before))
	for k, n := range before {
		remaining[k] = n
	}
	var added []ssHSetEntry
	for _, e := range ssHSetIterContexts(after) {
		if !wanted[e.cmd] {
			continue
		}
		if k := e.key(); remaining[k] > 0 {
			remaining[k]--
			continue
		}
		added = append(added, e)
	}
	if len(added) == 0 {
		if ssLedgerHasPending(r.ledger) { // an earlier run's queued record lands now
			ssHSetLedgerUpdate(r.ledger, nil)
		}
		return
	}
	status := "failed"
	if ssHealEnsureDir(c) != "" {
		status = ssHSetContextsStatus(r, added)
	}
	if status == "ok" {
		return
	}
	reason := "not recorded; a later malformed copy will be kept, never removed"
	if status == "queued" {
		reason = "queued beside the ledger; lands with the next ledger write"
	}
	ssHealLog(c, "hook_provenance_record_failed", pyObj{
		{"source", "setup_all_hooks"},
		{"entries", json.Number(itoa(len(added)))},
		{"queued", status == "queued"},
		{"settings", ssSettingsPath(c)},
		{"reason", reason},
	})
}

// ssHSetContextsStatus is _contexts_status: "ok", "queued" or "failed".
func ssHSetContextsStatus(r ssHSetRecord, added []ssHSetEntry) string {
	now := json.Number(strconv.FormatInt(ssHSetNow(), 10))
	entries := pyObj{}
	for _, e := range added {
		entries = pyObjSet(entries, ssSha256Hex(e.key()), pyObj{
			{"source", "setup_all_hooks"}, {"ts", now}, {"cmd", ssSha256Hex(e.cmd)}})
	}
	mutate := func(data pyObj) (pyObj, bool) {
		sec, _ := ptQGet(data, "contexts", pyObj{}).(pyObj)
		target, _ := ptQGet(sec, r.key, pyObj{}).(pyObj)
		target = ssObjCopy(target)
		changed := false
		for _, kv := range entries {
			if !ssObjHas(target, kv.k) {
				target = append(target, kv)
				changed = true
			}
		}
		return pyObjSet(data, "contexts", pyObjSet(ssObjCopy(sec), r.key, target)), changed
	}
	if ssHSetLedgerUpdate(r.ledger, mutate) {
		return "ok"
	}
	if ssHSetQueue(r.ledger, "contexts", r.key, entries) {
		return "queued"
	}
	return "failed"
}

// ---- the ledger ----------------------------------------------------------------------

func ssHSetEmptyLedger() pyObj {
	return pyObj{{"version", json.Number("1")}, {"files", pyObj{}}, {"seeded", pyObj{}},
		{"reported", pyObj{}}, {"contexts", pyObj{}}, {"contexts_seeded", pyObj{}}}
}

// ssHSetLoadLedger is load_ledger(path): (data, status).
func ssHSetLoadLedger(path string) (pyObj, string) {
	led := ssLoadLedger(path, "")
	if led.status != "ok" {
		return ssHSetEmptyLedger(), led.status
	}
	f := ptQReadJSON(path, false)
	d, ok := f.v.(pyObj)
	if f.state != ptQFileOK || !ok {
		return ssHSetEmptyLedger(), "unreadable" // changed between the two reads
	}
	for _, s := range []string{"seeded", "reported", "contexts", "contexts_seeded"} {
		if !ssObjHas(d, s) {
			d = append(d, pyKV{s, pyObj{}})
		}
	}
	return d, "ok"
}

// ssHSetQueued is _queued(path): the queue's record files, sorted by name.
func ssHSetQueued(path string) []string {
	qdir := path + ".pending"
	ents, err := os.ReadDir(qdir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if len(n) != 64 || strings.Trim(n, "0123456789abcdef") != "" || !e.Type().IsRegular() {
			continue
		}
		out = append(out, filepath.Join(qdir, n))
	}
	return out
}

// ssHSetMergePending is _merge_pending(path, data): data with every
// well-formed queued record folded in, and the files to delete once the
// ledger write lands (merged ones and ones that can never merge).
func ssHSetMergePending(path string, data pyObj) (pyObj, []string) {
	var done []string
	for _, p := range ssHSetQueued(path) {
		f := ptQReadJSON(p, false)
		switch f.state {
		case ptQFileMissing, ptQFileNotRegular, ptQFileReadError:
			continue // unreadable now; retried on the next write
		case ptQFileBadUTF8, ptQFileBadJSON:
			done = append(done, p)
			continue
		}
		body, isObj := f.v.(pyObj)
		sv, ok1 := pyObjGet(body, "section")
		kv, ok2 := pyObjGet(body, "key")
		entries, ok3 := pyObjGet(body, "entries")
		if !isObj || !ok1 || !ok2 || !ok3 {
			done = append(done, p) // TypeError / KeyError
			continue
		}
		section, sOK := sv.(string)
		key, kOK := kv.(string)
		if !sOK || (section != "files" && section != "contexts") || !kOK || !ssRecordsOK(pyObj{{key, entries}}) {
			done = append(done, p)
			continue
		}
		sec, _ := ptQGet(data, section, pyObj{}).(pyObj)
		target, _ := ptQGet(sec, key, pyObj{}).(pyObj)
		target = ssObjCopy(target)
		for _, e := range entries.(pyObj) {
			if !ssObjHas(target, e.k) {
				target = append(target, e)
			}
		}
		data = pyObjSet(data, section, pyObjSet(ssObjCopy(sec), key, target))
		done = append(done, p)
	}
	return data, done
}

// ssHSetLedgerUpdate is _update(path, mutate)[0] (written). mutate nil is
// `lambda data: False`.
func ssHSetLedgerUpdate(path string, mutate func(pyObj) (pyObj, bool)) bool {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false
	}
	release, held := ssResetLock(path+".flock", 2*time.Second)
	if !held {
		return false
	}
	defer release()
	data, status := ssHSetLoadLedger(path)
	if status == "unreadable" {
		return false
	}
	reset := false
	if status == "corrupt" {
		if err := os.Rename(path, path+".corrupt-"+strconv.FormatInt(ssHSetNow(), 10)); err != nil {
			return false
		}
		reset = true
	}
	changed := false
	if mutate != nil {
		data, changed = mutate(data)
	}
	data, pending := ssHSetMergePending(path, data)
	if !changed && !reset && len(pending) == 0 {
		return true
	}
	written := ssHSetWriteLedger(path, data)
	if written {
		for _, p := range pending {
			_ = os.Remove(p)
		}
	}
	return written
}

// ssHSetWriteLedger is _write_atomic(path, data).
func ssHSetWriteLedger(path string, data pyObj) bool {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hook_provenance-*.json")
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(ssHSetDumpLedger(data), "\n", "\r\n"))
	_ = tmp.Sync()
	cerr := tmp.Close()
	if werr == nil && cerr == nil {
		if err := os.Rename(name, path); err == nil {
			return true
		}
	}
	_ = os.Remove(name)
	return false
}

// ssHSetQueue is _queue(path, section, key, entries).
func ssHSetQueue(path, section, key string, entries pyObj) bool {
	digests := make([]string, 0, len(entries))
	for _, kv := range entries {
		digests = append(digests, kv.k)
	}
	sort.Strings(digests)
	name := ssSha256Hex(pyDumps([]any{section, key, ssStrList(digests)}, true, false))
	qdir := path + ".pending"
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return false
	}
	tmp, err := os.CreateTemp(filepath.Dir(qdir), ".hook_provenance-q-*.tmp")
	if err != nil {
		return false
	}
	tn := tmp.Name()
	_, werr := tmp.WriteString(pyDumps(pyObj{{"section", section}, {"key", key}, {"entries", entries}}, true, false))
	serr := tmp.Sync()
	cerr := tmp.Close()
	if werr == nil && serr == nil && cerr == nil {
		if err := os.Rename(tn, filepath.Join(qdir, name)); err == nil {
			return true
		}
	}
	_ = os.Remove(tn)
	return false
}

// ssHSetDumpLedger is json.dumps(v, sort_keys=True, indent=1).
func ssHSetDumpLedger(v any) string {
	var b strings.Builder
	ssHSetDumpSorted(&b, v, 0)
	return b.String()
}

func ssHSetDumpSorted(b *strings.Builder, v any, level int) {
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
			ssHSetDumpSorted(b, e, level+1)
		}
		pad(level)
		b.WriteByte(']')
	case pyObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		kvs := append(pyObj{}, x...)
		sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].k < kvs[j].k })
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyDumpStr(b, kv.k, true)
			b.WriteString(": ")
			ssHSetDumpSorted(b, kv.v, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyDumpTo(b, v, true, false)
	}
}
