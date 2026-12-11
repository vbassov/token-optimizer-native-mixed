package settings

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
// The lock is _exclusive(<ledger>.flock, 2.0): SsResetLock (msvcrt byte-0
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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
	return pyx.Dumps([]any{e.event, e.matcher, e.typ, e.cmd}, true, false)
}

// ssHSetIterContexts is iter_contexts(settings).
func ssHSetIterContexts(settings pyx.Dict) []ssHSetEntry {
	hooks, ok := pyx.DictGetOr(settings, "hooks", nil).(pyx.Dict)
	if !ok {
		return nil
	}
	var out []ssHSetEntry
	for _, ev := range hooks {
		groups, ok := ev.V.([]any)
		if !ok {
			continue
		}
		for _, g := range groups {
			grp, ok := g.(pyx.Dict)
			if !ok {
				continue
			}
			entries, ok := pyx.DictGetOr(grp, "hooks", nil).([]any)
			if !ok {
				continue
			}
			matcher, mOK := pyx.DictGetOr(grp, "matcher", "").(string)
			for _, h := range entries {
				ho, ok := h.(pyx.Dict)
				if !ok || !mOK {
					continue
				}
				cmd, ok := pyx.DictGetOr(ho, "command", nil).(string)
				if !ok || cmd == "" {
					continue
				}
				tv := pyx.DictGetOr(ho, "type", nil)
				if _, isStr := tv.(string); tv != nil && !isStr {
					continue
				}
				out = append(out, ssHSetEntry{ev.K, matcher, tv, cmd})
			}
		}
	}
	return out
}

// ssHSetContextsOf is contexts_of(settings): the multiset, keyed by key().
func ssHSetContextsOf(settings pyx.Dict) map[string]int {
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
func ssHSetPrepareRecord(c *SsCtx) ssHSetRecord {
	r := ssHSetRecord{
		ledger: filepath.Join(SsHealDir(c), "hook_provenance.json"),
		key:    strings.ReplaceAll(SsPyLower(SsResolveLoose(SsSettingsPath(c))), "/", `\`),
	}
	if f := platform.ReadJSONOrSkip(r.ledger, false); f.State == platform.JsonFileOK {
		_ = ssHSetDumpLedger(f.V)
	}
	for _, p := range ssHSetQueued(r.ledger) {
		if f := platform.ReadJSONOrSkip(p, false); f.State == platform.JsonFileOK {
			_ = ssHSetDumpLedger(f.V)
		}
	}
	return r
}

// ssHSetRecordWritten is record_written(facade, before, after, commands,
// "setup_all_hooks").
func ssHSetRecordWritten(c *SsCtx, r ssHSetRecord, before map[string]int, after pyx.Dict, commands []any) {
	defer platform.SwallowAs[SsHealAbort]() // _settings_heal_log raising: swallowed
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
		if SsLedgerHasPending(r.ledger) { // an earlier run's queued record lands now
			ssHSetLedgerUpdate(r.ledger, nil)
		}
		return
	}
	status := "failed"
	if SsHealEnsureDir(c) != "" {
		status = ssHSetContextsStatus(r, added)
	}
	if status == "ok" {
		return
	}
	reason := "not recorded; a later malformed copy will be kept, never removed"
	if status == "queued" {
		reason = "queued beside the ledger; lands with the next ledger write"
	}
	SsHealLog(c, "hook_provenance_record_failed", pyx.Dict{
		{K: "source", V: "setup_all_hooks"},
		{K: "entries", V: json.Number(pyx.Itoa(len(added)))},
		{K: "queued", V: status == "queued"},
		{K: "settings", V: SsSettingsPath(c)},
		{K: "reason", V: reason},
	})
}

// ssHSetContextsStatus is _contexts_status: "ok", "queued" or "failed".
func ssHSetContextsStatus(r ssHSetRecord, added []ssHSetEntry) string {
	now := json.Number(strconv.FormatInt(ssHSetNow(), 10))
	entries := pyx.Dict{}
	for _, e := range added {
		entries = quality.JsonObjSet(entries, SsSha256Hex(e.key()), pyx.Dict{
			{K: "source", V: "setup_all_hooks"}, {K: "ts", V: now}, {K: "cmd", V: SsSha256Hex(e.cmd)}})
	}
	mutate := func(data pyx.Dict) (pyx.Dict, bool) {
		sec, _ := pyx.DictGetOr(data, "contexts", pyx.Dict{}).(pyx.Dict)
		target, _ := pyx.DictGetOr(sec, r.key, pyx.Dict{}).(pyx.Dict)
		target = SsObjCopy(target)
		changed := false
		for _, kv := range entries {
			if !SsObjHas(target, kv.K) {
				target = append(target, kv)
				changed = true
			}
		}
		return quality.JsonObjSet(data, "contexts", quality.JsonObjSet(SsObjCopy(sec), r.key, target)), changed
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

func ssHSetEmptyLedger() pyx.Dict {
	return pyx.Dict{{K: "version", V: json.Number("1")}, {K: "files", V: pyx.Dict{}}, {K: "seeded", V: pyx.Dict{}},
		{K: "reported", V: pyx.Dict{}}, {K: "contexts", V: pyx.Dict{}}, {K: "contexts_seeded", V: pyx.Dict{}}}
}

// ssHSetLoadLedger is load_ledger(path): (data, status).
func ssHSetLoadLedger(path string) (pyx.Dict, string) {
	led := ssLoadLedger(path, "")
	if led.status != "ok" {
		return ssHSetEmptyLedger(), led.status
	}
	f := platform.ReadJSONOrSkip(path, false)
	d, ok := f.V.(pyx.Dict)
	if f.State != platform.JsonFileOK || !ok {
		return ssHSetEmptyLedger(), "unreadable" // changed between the two reads
	}
	for _, s := range []string{"seeded", "reported", "contexts", "contexts_seeded"} {
		if !SsObjHas(d, s) {
			d = append(d, pyx.DictItem{K: s, V: pyx.Dict{}})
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
func ssHSetMergePending(path string, data pyx.Dict) (pyx.Dict, []string) {
	var done []string
	for _, p := range ssHSetQueued(path) {
		f := platform.ReadJSONOrSkip(p, false)
		switch f.State {
		case platform.JSONFileMissing, platform.JsonFileNotRegular, platform.JsonFileReadError:
			continue // unreadable now; retried on the next write
		case platform.JsonFileBadUTF8, platform.JsonFileBadJSON:
			done = append(done, p)
			continue
		}
		body, isObj := f.V.(pyx.Dict)
		sv, ok1 := pyx.DictGet(body, "section")
		kv, ok2 := pyx.DictGet(body, "key")
		entries, ok3 := pyx.DictGet(body, "entries")
		if !isObj || !ok1 || !ok2 || !ok3 {
			done = append(done, p) // TypeError / KeyError
			continue
		}
		section, sOK := sv.(string)
		key, kOK := kv.(string)
		if !sOK || (section != "files" && section != "contexts") || !kOK || !SsRecordsOK(pyx.Dict{{K: key, V: entries}}) {
			done = append(done, p)
			continue
		}
		sec, _ := pyx.DictGetOr(data, section, pyx.Dict{}).(pyx.Dict)
		target, _ := pyx.DictGetOr(sec, key, pyx.Dict{}).(pyx.Dict)
		target = SsObjCopy(target)
		for _, e := range entries.(pyx.Dict) {
			if !SsObjHas(target, e.K) {
				target = append(target, e)
			}
		}
		data = quality.JsonObjSet(data, section, quality.JsonObjSet(SsObjCopy(sec), key, target))
		done = append(done, p)
	}
	return data, done
}

// ssHSetLedgerUpdate is _update(path, mutate)[0] (written). mutate nil is
// `lambda data: False`.
func ssHSetLedgerUpdate(path string, mutate func(pyx.Dict) (pyx.Dict, bool)) bool {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false
	}
	release, held := SsResetLock(path+".flock", 2*time.Second)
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
func ssHSetWriteLedger(path string, data pyx.Dict) bool {
	return platform.WriteFileAtomicSyncLoose(path, []byte(strings.ReplaceAll(ssHSetDumpLedger(data), "\n", "\r\n")), 0o600) == nil
}

// ssHSetQueue is _queue(path, section, key, entries).
func ssHSetQueue(path, section, key string, entries pyx.Dict) bool {
	digests := make([]string, 0, len(entries))
	for _, kv := range entries {
		digests = append(digests, kv.K)
	}
	sort.Strings(digests)
	name := SsSha256Hex(pyx.Dumps([]any{section, key, ssStrList(digests)}, true, false))
	qdir := path + ".pending"
	if err := os.MkdirAll(qdir, 0o700); err != nil {
		return false
	}
	body := pyx.Dumps(pyx.Dict{{K: "section", V: section}, {K: "key", V: key}, {K: "entries", V: entries}}, true, false)
	// The temp stays outside the queue folder, which the merge lists.
	return platform.WriteFileAtomicVia(filepath.Join(qdir, name), platform.TempNameLike(filepath.Dir(qdir), ".hook_provenance-q-*.tmp"),
		[]byte(body), 0o600, platform.PtSyncStrict) == nil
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
	case pyx.Dict:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		kvs := append(pyx.Dict{}, x...)
		sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].K < kvs[j].K })
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyx.DumpStr(b, kv.K, true)
			b.WriteString(": ")
			ssHSetDumpSorted(b, kv.V, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyx.DumpTo(b, v, true, false)
	}
}
