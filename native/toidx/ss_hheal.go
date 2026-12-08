package main

// ss_hheal.go: the provenance core of the settings.json hook heals
// (skills/token-optimizer/scripts/hook_provenance.py):
//
//	entry_context, iter_contexts, contexts_of, context_digest   ssHHealCtx / ssHHealEntryContext / ...
//	settings_key                                                ssHHealSettingsKey
//	load_ledger, _valid, _empty, _read_regular                  ssHHealLoadLedger
//	_update, _write_atomic, _merge_pending, _queue               ssHHealUpdate / ssHHealQueue
//	_record_entries, _contexts_status, _record_failed            ssHHealRecordEntries / ...
//	added_contexts, record_written, record_rewrites, _hook_slots ssHHealRecordWritten / ssHHealRecordRewrites
//	echo_command                                                 ssHHealEchoCommand
//	Provenance (from_facade, proof, verdict, verdict_entry, finish)  ssHHealProv
//	shipped_hook_templates.SHIPPED_HOOK_CONTEXTS                 ssHHealShippedContexts (read from the
//	                                                             running install's own .py, as Python imports it)
//
// The ledger is written exactly as Python writes it: json.dump(sort_keys=True,
// indent=1) in text mode (CRLF), under the same OS byte lock
// (msvcrt.locking / LockFileEx on byte 0 of hook_provenance.json.flock).

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// ---- Python str helpers ------------------------------------------------------------

// ssHHealPyLower is str.lower(). Only characters whose class may differ between
// Go's and CPython's Unicode tables hand off.
func ssHHealPyLower(s string) string {
	if pyUnicodeRisky(s) {
		ptQFail("str_lower_unicode")
	}
	return pyLower(s)
}

// ssHHealDumpSorted1 is json.dumps(v, sort_keys=True, indent=1) (ensure_ascii).
func ssHHealDumpSorted1(v any) string {
	var b strings.Builder
	ssHHealDumpSorted1To(&b, v, 0)
	return b.String()
}

func ssHHealDumpSorted1To(b *strings.Builder, v any, level int) {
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
			ssHHealDumpSorted1To(b, e, level+1)
		}
		pad(level)
		b.WriteByte(']')
	case pyObj:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		kvs := append(pyObj(nil), x...)
		sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].k < kvs[j].k })
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyDumpStr(b, kv.k, true)
			b.WriteString(": ")
			ssHHealDumpSorted1To(b, kv.v, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyDumpTo(b, v, true, true)
	}
}

func ssHHealNum(n int64) json.Number { return json.Number(strconv.FormatInt(n, 10)) }

// ssHHealObj is d.get(k) as a dict ({} when absent or not a dict).
func ssHHealObj(o pyObj, k string) pyObj {
	v, _ := pyObjGet(o, k)
	x, _ := v.(pyObj)
	if x == nil {
		x = pyObj{}
	}
	return x
}

// ssHHealRecoverAbort swallows what a Python `except Exception` around a heal
// helper swallows (the heal log's UnicodeDecodeError, ssHealAbort).
func ssHHealRecoverAbort() {
	if r := recover(); r != nil {
		if _, ok := r.(ssHealAbort); !ok {
			panic(r)
		}
	}
}

// ---- entry contexts ------------------------------------------------------------------

// ssHHealCtx is an entry context (event, matcher, hook type, command); typNone
// is a None type. As a "head" (context[:3]) cmd is ignored.
type ssHHealCtx struct {
	event, matcher, typ string
	typNone             bool
	cmd                 string
}

func (x ssHHealCtx) list() []any {
	var t any = x.typ
	if x.typNone {
		t = nil
	}
	return []any{x.event, x.matcher, t, x.cmd}
}

// digest is context_digest: sha256 of json.dumps(list(context)).
func (x ssHHealCtx) digest() string { return ssSha256Hex(pyDumps(x.list(), true, false)) }

func (x ssHHealCtx) sameHead(y ssHHealCtx) bool {
	return x.event == y.event && x.matcher == y.matcher && x.typ == y.typ && x.typNone == y.typNone
}

// ssHHealEntryContext is entry_context(event, group, hook).
func ssHHealEntryContext(event string, group, hook any) (ssHHealCtx, bool) {
	g, ok1 := group.(pyObj)
	h, ok2 := hook.(pyObj)
	if !ok1 || !ok2 {
		return ssHHealCtx{}, false
	}
	m, ok := ptQGet(g, "matcher", "").(string)
	if !ok {
		return ssHHealCtx{}, false
	}
	cmd, ok := ptQGet(h, "command", nil).(string)
	if !ok || cmd == "" {
		return ssHHealCtx{}, false
	}
	x := ssHHealCtx{event: event, matcher: m, cmd: cmd}
	switch t := ptQGet(h, "type", nil).(type) {
	case nil:
		x.typNone = true
	case string:
		x.typ = t
	default:
		return ssHHealCtx{}, false
	}
	return x, true
}

// ssHHealIterContexts is iter_contexts(settings).
func ssHHealIterContexts(settings any) []ssHHealCtx {
	d, _ := settings.(pyObj)
	hooks, _ := ptQGet(d, "hooks", nil).(pyObj)
	var out []ssHHealCtx
	for _, ev := range hooks {
		groups, _ := ev.v.([]any)
		for _, g := range groups {
			grp, ok := g.(pyObj)
			if !ok {
				continue
			}
			entries, _ := ptQGet(grp, "hooks", nil).([]any)
			for _, h := range entries {
				if x, ok := ssHHealEntryContext(ev.k, grp, h); ok {
					out = append(out, x)
				}
			}
		}
	}
	return out
}

// ssHHealContextsOf is contexts_of(settings): the multiset.
func ssHHealContextsOf(settings pyObj) map[ssHHealCtx]int {
	out := map[ssHHealCtx]int{}
	for _, x := range ssHHealIterContexts(settings) {
		out[x]++
	}
	return out
}

// ssHHealAddedContexts is added_contexts(before, after, commands).
func ssHHealAddedContexts(before map[ssHHealCtx]int, after pyObj, commands []string) []ssHHealCtx {
	wanted := map[string]bool{}
	for _, c := range commands {
		wanted[c] = true
	}
	remaining := map[ssHHealCtx]int{}
	for k, v := range before {
		remaining[k] = v
	}
	var added []ssHHealCtx
	for _, x := range ssHHealIterContexts(after) {
		if !wanted[x.cmd] {
			continue
		}
		if remaining[x] > 0 {
			remaining[x]--
			continue
		}
		added = append(added, x)
	}
	return added
}

// ssHHealSettingsKey is settings_key(path): resolved and normcased.
func ssHHealSettingsKey(p string) string {
	return strings.ReplaceAll(ssPyLower(ssResolveLoose(p)), "/", `\`)
}

// ---- ledger ------------------------------------------------------------------------------

var errSsHHealMissing = errors.New("FileNotFoundError")

// ssHHealReadRegular is _read_regular(path).
func ssHHealReadRegular(p string) ([]byte, error) {
	st, err := os.Stat(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, errSsHHealMissing
		}
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if st.Size() > ptQMaxJSONFile {
		ptQFail("hook_provenance_file_too_large")
	}
	return os.ReadFile(p)
}

// ssHHealEmptyLedger is _empty().
func ssHHealEmptyLedger() pyObj {
	return pyObj{{"version", json.Number("1")}, {"files", pyObj{}}, {"seeded", pyObj{}},
		{"reported", pyObj{}}, {"contexts", pyObj{}}, {"contexts_seeded", pyObj{}}}
}

// ssHHealLedgerValid is _valid(data).
func ssHHealLedgerValid(v any) bool {
	d, ok := v.(pyObj)
	if !ok || !ssPyEqual(ptQGet(d, "version", nil), json.Number("1")) {
		return false
	}
	if !ssRecordsOK(ptQGet(d, "files", nil)) || !ssRecordsOK(ptQGet(d, "contexts", pyObj{})) {
		return false
	}
	if _, ok := ptQGet(d, "contexts_seeded", pyObj{}).(pyObj); !ok {
		return false
	}
	if _, ok := ptQGet(d, "seeded", pyObj{}).(pyObj); !ok {
		return false
	}
	rep, ok := ptQGet(d, "reported", pyObj{}).(pyObj)
	if !ok {
		return false
	}
	for _, kv := range rep {
		list, ok := kv.v.([]any)
		if !ok {
			return false
		}
		for _, e := range list {
			if _, ok := e.(string); !ok {
				return false
			}
		}
	}
	return true
}

// ssHHealLoadLedger is load_ledger(path): (ledger, status).
func ssHHealLoadLedger(path string) (pyObj, string) {
	raw, err := ssHHealReadRegular(path)
	if err == errSsHHealMissing {
		return ssHHealEmptyLedger(), "missing"
	}
	if err != nil {
		return ssHHealEmptyLedger(), "unreadable"
	}
	if !utf8.Valid(raw) {
		return ssHHealEmptyLedger(), "corrupt"
	}
	v, jerr := pyJSONLoads(string(raw))
	if jerr != nil {
		if errors.Is(jerr, errPyJSONDecode) {
			return ssHHealEmptyLedger(), "corrupt"
		}
		ptQFail("hook_provenance_json_unsure")
	}
	d, isObj := v.(pyObj)
	if isObj {
		if n, ok := ptQGet(d, "version", nil).(json.Number); ok && pyNumberIsInt(n) && pyIntRepr(n) != "1" {
			return ssHHealEmptyLedger(), "unreadable"
		}
	}
	if !ssHHealLedgerValid(v) {
		return ssHHealEmptyLedger(), "corrupt"
	}
	for _, s := range []string{"seeded", "reported", "contexts", "contexts_seeded"} {
		if !ssObjHas(d, s) {
			d = append(d, pyKV{s, pyObj{}})
		}
	}
	return d, "ok"
}

// ssHHealWriteLedger is _write_atomic(path, data).
func ssHHealWriteLedger(path string, data pyObj) bool {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".hook_provenance-*.json")
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(ssHHealDumpSorted1(data), "\n", "\r\n"))
	_ = tmp.Sync()
	cerr := tmp.Close()
	if werr == nil && cerr == nil && os.Rename(name, path) == nil {
		return true
	}
	_ = os.Remove(name)
	return false
}

// ssHHealQueued is _queued(path): the queue's record file names, sorted.
func ssHHealQueued(path string) []string {
	ents, err := os.ReadDir(path + ".pending")
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if len(n) == 64 && strings.Trim(n, "0123456789abcdef") == "" && e.Type().IsRegular() {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// ssHHealMergeInto is `target = data[section].setdefault(key, {}); for d, m:
// target.setdefault(d, m)` (onlyNew: report whether something was added).
func ssHHealMergeInto(data pyObj, section, key string, entries pyObj) (pyObj, bool) {
	sec := ssHHealObj(data, section)
	target := ssHHealObj(sec, key)
	added := false
	for _, e := range entries {
		if !ssObjHas(target, e.k) {
			target = append(target, e)
			added = true
		}
	}
	sec = pyObjSet(sec, key, target)
	return pyObjSet(data, section, sec), added
}

// ssHHealMergePending is _merge_pending(path, data): data and the record
// files to delete once the ledger write lands.
func ssHHealMergePending(path string, data pyObj) (pyObj, []string) {
	qdir := path + ".pending"
	var done []string
	for _, n := range ssHHealQueued(path) {
		p := filepath.Join(qdir, n)
		raw, err := ssHHealReadRegular(p)
		if err != nil {
			continue // unreadable now; retried on the next write
		}
		if !utf8.Valid(raw) {
			done = append(done, p)
			continue
		}
		v, jerr := pyJSONLoads(string(raw))
		if jerr != nil {
			if !errors.Is(jerr, errPyJSONDecode) {
				ptQFail("hook_provenance_queue_json_unsure")
			}
			done = append(done, p)
			continue
		}
		body, isObj := v.(pyObj)
		sv, ok1 := pyObjGet(body, "section")
		kv, ok2 := pyObjGet(body, "key")
		ev, ok3 := pyObjGet(body, "entries")
		if !isObj || !ok1 || !ok2 || !ok3 {
			done = append(done, p) // TypeError / KeyError
			continue
		}
		section, _ := sv.(string)
		key, keyStr := kv.(string)
		if (section != "files" && section != "contexts") || !keyStr || !ssRecordsOK(pyObj{{key, ev}}) {
			done = append(done, p)
			continue
		}
		data, _ = ssHHealMergeInto(data, section, key, ev.(pyObj))
		done = append(done, p)
	}
	return data, done
}

// ssHHealUpdate is _update(path, mutate): (written, reset).
func ssHHealUpdate(path string, mutate func(pyObj) (pyObj, bool)) (bool, bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false, false
	}
	release, held := ssResetLock(path+".flock", 2*time.Second)
	if !held {
		return false, false
	}
	defer release()
	data, status := ssHHealLoadLedger(path)
	if status == "unreadable" {
		return false, false
	}
	reset := false
	if status == "corrupt" {
		if os.Rename(path, path+".corrupt-"+strconv.FormatInt(time.Now().Unix(), 10)) != nil {
			return false, false
		}
		reset = true
	}
	data, changed := mutate(data)
	data, pending := ssHHealMergePending(path, data)
	if !changed && !reset && len(pending) == 0 {
		return true, false
	}
	written := ssHHealWriteLedger(path, data)
	if written {
		for _, p := range pending {
			_ = os.Remove(p)
		}
	}
	return written, reset
}

// ssHHealQueue is _queue(path, section, key, entries).
func ssHHealQueue(path, section, key string, entries pyObj) bool {
	digests := make([]string, len(entries))
	for i, e := range entries {
		digests[i] = e.k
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
	body := pyDumps(pyObj{{"section", section}, {"key", key}, {"entries", entries}}, true, false)
	_, werr := tmp.WriteString(strings.ReplaceAll(body, "\n", "\r\n"))
	serr := tmp.Sync()
	cerr := tmp.Close()
	if werr == nil && serr == nil && cerr == nil && os.Rename(tn, filepath.Join(qdir, name)) == nil {
		return true
	}
	_ = os.Remove(tn)
	return false
}

// ssHHealRecordEntries is _record_entries: "ok", "queued" or "failed".
func ssHHealRecordEntries(ledger, section, key string, entries pyObj) string {
	written, _ := ssHHealUpdate(ledger, func(data pyObj) (pyObj, bool) {
		return ssHHealMergeInto(data, section, key, entries)
	})
	if written {
		return "ok"
	}
	if ssHHealQueue(ledger, section, key, entries) {
		return "queued"
	}
	return "failed"
}

// ssHHealContextsStatus is _contexts_status(ledger, settings, contexts, source).
func ssHHealContextsStatus(ledger, settingsPath string, contexts []ssHHealCtx, source string) string {
	if len(contexts) == 0 {
		return "ok"
	}
	now := ssHHealNum(time.Now().Unix())
	entries := pyObj{}
	for _, x := range contexts {
		entries = pyObjSet(entries, x.digest(), pyObj{{"source", source}, {"ts", now}, {"cmd", ssSha256Hex(x.cmd)}})
	}
	return ssHHealRecordEntries(ledger, "contexts", ssHHealSettingsKey(settingsPath), entries)
}

// ssHHealRecordFailed is _record_failed (heal log, exceptions swallowed).
func ssHHealRecordFailed(c *ssCtx, source string, count int, status, settings string) {
	defer ssHHealRecoverAbort()
	reason := "not recorded; a later malformed copy will be kept, never removed"
	if status == "queued" {
		reason = "queued beside the ledger; lands with the next ledger write"
	}
	ssHealLog(c, "hook_provenance_record_failed", pyObj{{"source", source}, {"entries", ssHHealNum(int64(count))},
		{"queued", status == "queued"}, {"settings", settings}, {"reason", reason}})
}

func ssHHealLedgerPath(c *ssCtx) string { return filepath.Join(ssHealDir(c), "hook_provenance.json") }

// ssHHealRecordWritten is record_written(facade, before, after, commands, source).
func ssHHealRecordWritten(c *ssCtx, before map[ssHHealCtx]int, after pyObj, commands []string, source string) {
	defer ssHHealRecoverAbort()
	ledger := ssHHealLedgerPath(c)
	ctxs := ssHHealAddedContexts(before, after, commands)
	if len(ctxs) == 0 {
		if ssLedgerHasPending(ledger) {
			ssHHealUpdate(ledger, func(d pyObj) (pyObj, bool) { return d, false })
		}
		return
	}
	status := "failed"
	if ssHealEnsureDir(c) != "" {
		status = ssHHealContextsStatus(ledger, ssSettingsPath(c), ctxs, source)
	}
	if status != "ok" {
		ssHHealRecordFailed(c, source, len(ctxs), status, ssSettingsPath(c))
	}
}

type ssHHealSlot struct {
	event  string
	gi, hi int
	x      ssHHealCtx
	ok     bool
}

// ssHHealHookSlots is _hook_slots(settings).
func ssHHealHookSlots(settings pyObj) []ssHHealSlot {
	hooks, _ := ptQGet(settings, "hooks", nil).(pyObj)
	var out []ssHHealSlot
	for _, ev := range hooks {
		groups, _ := ev.v.([]any)
		for gi, g := range groups {
			grp, isObj := g.(pyObj)
			var entries []any
			if isObj {
				entries, _ = ptQGet(grp, "hooks", nil).([]any)
			}
			for hi, h := range entries {
				x, ok := ssHHealEntryContext(ev.k, g, h)
				out = append(out, ssHHealSlot{ev.k, gi, hi, x, ok})
			}
		}
	}
	return out
}

// ssHHealRewritesPlan is the deciding half of record_rewrites(facade,
// before, after, source): the entries to record. It reads nothing the
// settings write changes, so the caller runs it before that write (every
// hand-off happens first).
func ssHHealRewritesPlan(c *ssCtx, before, after pyObj) (*ssHHealProv, []ssHHealCtx) {
	p := ssHHealNewProv(c, ssSettingsPath(c))
	olds, news := ssHHealHookSlots(before), ssHHealHookSlots(after)
	var ctxs []ssHHealCtx
	for i := 0; i < len(olds) && i < len(news); i++ {
		o, n := olds[i], news[i]
		if o.event != n.event || o.gi != n.gi || o.hi != n.hi || !o.ok || !n.ok || o.x == n.x {
			continue
		}
		if n.x.sameHead(o.x) && p.proof(o.x.cmd, o.x) != "" {
			ctxs = append(ctxs, n.x)
		}
	}
	return p, ctxs
}

// ssHHealRewritesCommit is the recording half of record_rewrites.
func ssHHealRewritesCommit(c *ssCtx, p *ssHHealProv, ctxs []ssHHealCtx, source string) {
	defer ssHHealRecoverAbort()
	if len(ctxs) == 0 {
		return
	}
	status := "failed"
	if ssHealEnsureDir(c) != "" {
		status = ssHHealContextsStatus(p.ledgerPath, p.settingsPath, ctxs, source)
	}
	if status != "ok" {
		ssHHealRecordFailed(c, source, len(ctxs), status, p.settingsPath)
	}
}

// ssHHealEchoCommand is echo_command(command, limit): redacted, then cut. When
// redaction is unavailable nothing of the command is shown.
func ssHHealEchoCommand(c *ssCtx, cmd string, limit int) string {
	ssQRedactOnce(c.env)
	c.env.redactStatus()
	shown, ok := redactCredentials(cmd, true)
	if !ok {
		return "(command not shown)"
	}
	rs := []rune(shown)
	if len(rs) <= limit {
		return shown
	}
	return string(rs[:limit-3]) + "..."
}

// ---- shipped templates -------------------------------------------------------------------

var ssHHealShipped struct {
	sync.Mutex
	path string
	ctxs []ssHHealCtx
}

// ssHHealShippedContexts is shipped_hook_templates.SHIPPED_HOOK_CONTEXTS of
// the running install (the module beside measure.py), parsed from its
// literal tuples; once the module is gone, from the copy in
// rp_shipped_hooks.go.
func ssHHealShippedContexts(c *ssCtx) []ssHHealCtx {
	p := filepath.Join(filepath.Dir(ssMeasurePy(c)), "shipped_hook_templates.py")
	ssHHealShipped.Lock()
	defer ssHHealShipped.Unlock()
	if ssHHealShipped.path == p {
		return ssHHealShipped.ctxs
	}
	src, ok := rpScriptSource(filepath.Dir(p), filepath.Base(p), rpShippedHookContextsSrc)
	if !ok {
		ptQFail("shipped_templates_unreadable")
	}
	ctxs, ok := ssHHealParseContexts(src, "SHIPPED_HOOK_CONTEXTS")
	if !ok {
		ptQFail("shipped_templates_unparsed")
	}
	ctxs = ssHHealRenamed(ctxs)
	ssHHealShipped.path, ssHHealShipped.ctxs = p, ctxs
	return ctxs
}

// ssHHealRenamed adds, for every shipped front-door line naming toidx, the line
// naming tokopt, and keeps the old one so a copy of it in settings.json is
// still ours. The module lists both itself; the copy in rp_shipped_hooks.go was
// generated before the rename.
func ssHHealRenamed(ctxs []ssHHealCtx) []ssHHealCtx {
	have := make(map[ssHHealCtx]bool, len(ctxs))
	for _, x := range ctxs {
		have[x] = true
	}
	rename := strings.NewReplacer("hooks/toidx-launch.sh", "hooks/tokopt-launch.sh",
		"native/bin/toidx.exe", "native/bin/tokopt.exe")
	for _, x := range ctxs {
		x.cmd = rename.Replace(x.cmd)
		if !have[x] {
			have[x] = true
			ctxs = append(ctxs, x)
		}
	}
	return ctxs
}

// ssHHealParseContexts reads `NAME = frozenset((` (tuple, ...) `))` where each
// tuple is four plain string literals (the third may be None). Anything else
// is refused (ok=false).
func ssHHealParseContexts(src, name string) ([]ssHHealCtx, bool) {
	head := "\n" + name + " = frozenset(("
	at := strings.Index(src, head)
	if at < 0 {
		return nil, false
	}
	rs := []rune(src[at+len(head):])
	i := 0
	skip := func() {
		for i < len(rs) {
			switch rs[i] {
			case ' ', '\t', '\r', '\n':
				i++
			case '#':
				for i < len(rs) && rs[i] != '\n' {
					i++
				}
			default:
				return
			}
		}
	}
	expect := func(r rune) bool {
		skip()
		if i < len(rs) && rs[i] == r {
			i++
			return true
		}
		return false
	}
	var out []ssHHealCtx
	for {
		skip()
		if i+1 < len(rs) && rs[i] == ')' && rs[i+1] == ')' {
			return out, true
		}
		if !expect('(') {
			return nil, false
		}
		var f [4]string
		none := false
		for k := 0; k < 4; k++ {
			skip()
			if k == 2 && i+4 <= len(rs) && string(rs[i:i+4]) == "None" {
				none = true
				i += 4
			} else {
				s, n, ok := ssHHealPyStrLit(rs[i:])
				if !ok {
					return nil, false
				}
				f[k] = s
				i += n
			}
			if k < 3 && !expect(',') {
				return nil, false
			}
		}
		skip()
		if i < len(rs) && rs[i] == ',' {
			i++
		}
		if !expect(')') {
			return nil, false
		}
		skip()
		if i < len(rs) && rs[i] == ',' {
			i++
		}
		out = append(out, ssHHealCtx{event: f[0], matcher: f[1], typ: f[2], typNone: none, cmd: f[3]})
	}
}

// ssHHealPyStrLit decodes one plain (unprefixed, single-line) Python string
// literal at the start of rs: (value, runes consumed, ok).
func ssHHealPyStrLit(rs []rune) (string, int, bool) {
	if len(rs) < 2 || (rs[0] != '\'' && rs[0] != '"') {
		return "", 0, false
	}
	q := rs[0]
	if len(rs) >= 3 && rs[1] == q && rs[2] == q {
		return "", 0, false // triple-quoted
	}
	hexN := func(at, n int) (rune, bool) {
		if at+n > len(rs) {
			return 0, false
		}
		v, err := strconv.ParseUint(string(rs[at:at+n]), 16, 32)
		if err != nil || v > unicode.MaxRune || (v >= 0xD800 && v <= 0xDFFF) {
			return 0, false
		}
		return rune(v), true
	}
	var b strings.Builder
	for i := 1; i < len(rs); i++ {
		r := rs[i]
		switch {
		case r == q:
			return b.String(), i + 1, true
		case r == '\n' || r == '\r':
			return "", 0, false
		case r != '\\':
			b.WriteRune(r)
			continue
		}
		i++
		if i >= len(rs) {
			return "", 0, false
		}
		e := rs[i]
		switch e {
		case '\n':
		case '\\', '\'', '"':
			b.WriteRune(e)
		case 'a':
			b.WriteByte(7)
		case 'b':
			b.WriteByte(8)
		case 'f':
			b.WriteByte(12)
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 't':
			b.WriteByte('\t')
		case 'v':
			b.WriteByte(11)
		case 'x', 'u', 'U':
			n := map[rune]int{'x': 2, 'u': 4, 'U': 8}[e]
			v, ok := hexN(i+1, n)
			if !ok {
				return "", 0, false
			}
			b.WriteRune(v)
			i += n
		case '0', '1', '2', '3', '4', '5', '6', '7':
			v := e - '0'
			for k := 0; k < 2 && i+1 < len(rs) && rs[i+1] >= '0' && rs[i+1] <= '7'; k++ {
				i++
				v = v*8 + rs[i] - '0'
			}
			b.WriteRune(v)
		case 'N':
			return "", 0, false
		default:
			b.WriteByte('\\')
			b.WriteRune(e)
		}
	}
	return "", 0, false
}

// ssHHealInstantiate is instantiate((template,), roots, _resolve_hook_command).
func ssHHealInstantiate(t string, roots []string) []string {
	var out []string
	for _, r := range roots {
		plain := strings.ReplaceAll(strings.ReplaceAll(t, "${CLAUDE_PLUGIN_ROOT}", r), "$CLAUDE_PLUGIN_ROOT", r)
		out = append(out, plain, ssResolveHookCommand(t, r))
	}
	return out
}

// ---- Provenance ----------------------------------------------------------------------------

const (
	ssHHealKeep = iota
	ssHHealRemove
	ssHHealUnproven
)

// ssHHealProv is hook_provenance.Provenance.from_facade(facade, settings_path).
type ssHHealProv struct {
	c            *ssCtx
	ledgerPath   string
	settingsPath string
	key          string
	status       string
	recorded     map[string]bool
	seeded       bool
	reported     map[string]bool
	roots        []string
	current      map[string]bool
	proven       map[ssHHealCtx]bool // lazily: the shipped contexts instantiated
	echo         map[string]string
}

// ssHHealSamePath is _same_path(a, b): resolved (strict=False), normcased.
func ssHHealSamePath(a, b string) bool {
	return ssHHealSettingsKey(a) == ssHHealSettingsKey(b)
}

func ssHHealNewProv(c *ssCtx, settingsPath string) *ssHHealProv {
	p := &ssHHealProv{c: c, ledgerPath: ssHHealLedgerPath(c), settingsPath: settingsPath,
		recorded: map[string]bool{}, reported: map[string]bool{}, current: map[string]bool{}}
	install := ssInstallRoot(c)
	roots := map[string]bool{install: true}
	if hj := ssFindPluginHooksJSON(c); hj != "" {
		setup := filepath.Dir(filepath.Dir(hj))
		if ssHHealSamePath(setup, install) {
			roots[setup] = true
		}
		for _, t := range ssLiveHookCommands(hj) {
			p.current[ssResolveHookCommand(t, setup)] = true
		}
	}
	p.roots = ssSetSortedKeys(roots)
	p.key = ssHHealSettingsKey(settingsPath)
	data, status := ssHHealLoadLedger(p.ledgerPath)
	p.status = status
	if status == "ok" {
		for _, kv := range ssHHealObj(ssHHealObj(data, "contexts"), p.key) {
			p.recorded[kv.k] = true
		}
		p.seeded = ssObjHas(ssHHealObj(data, "contexts_seeded"), p.key)
		if list, ok := ptQGet(ssHHealObj(data, "reported"), p.key, []any{}).([]any); ok {
			for _, d := range list {
				if s, ok := d.(string); ok {
					p.reported[s] = true
				}
			}
		}
	}
	return p
}

func (p *ssHHealProv) provenSet() map[ssHHealCtx]bool {
	if p.proven != nil {
		return p.proven
	}
	p.proven = map[ssHHealCtx]bool{}
	for _, s := range ssHHealShippedContexts(p.c) {
		for _, cmd := range ssHHealInstantiate(s.cmd, p.roots) {
			x := s
			x.cmd = cmd
			p.proven[x] = true
		}
	}
	return p.proven
}

// proof is Provenance.proof(command, head[:3]): "template", "ledger" or "".
func (p *ssHHealProv) proof(cmd string, head ssHHealCtx) string {
	full := head
	full.cmd = cmd
	if p.provenSet()[full] {
		return "template"
	}
	if p.recorded[full.digest()] {
		return "ledger"
	}
	return ""
}

// verdictEntry is Provenance.verdict_entry(event, group, hook).
func (p *ssHHealProv) verdictEntry(event string, group, hook pyObj) int {
	x, ok := ssHHealEntryContext(event, group, hook)
	if !ok {
		cmd, isStr := ptQGet(hook, "command", "").(string)
		if !isStr || cmd == "" || p.current[cmd] || !ssLooksMalformed(cmd) {
			return ssHHealKeep
		}
		return ssHHealUnproven
	}
	if !ssLooksMalformed(x.cmd) || p.current[x.cmd] {
		return ssHHealKeep
	}
	if p.proof(x.cmd, x) != "" {
		return ssHHealRemove
	}
	return ssHHealUnproven
}

func (p *ssHHealProv) reportable(cmd string) bool {
	for _, n := range ssTOScriptNames {
		if strings.Contains(cmd, n) {
			return true
		}
	}
	return false
}

type ssHHealUnprovenEntry struct{ event, cmd string }

// echoFor is echo_command(command, 200), cached per pass.
func (p *ssHHealProv) echoFor(cmd string) string {
	if e, ok := p.echo[cmd]; ok {
		return e
	}
	if p.echo == nil {
		p.echo = map[string]string{}
	}
	e := ssHHealEchoCommand(p.c, cmd, 200)
	p.echo[cmd] = e
	return e
}

// prepare makes every hand-off finish could take happen now, before the
// caller writes settings.json: the shipped templates of a first seed and the
// redaction of each entry a report would echo.
func (p *ssHHealProv) prepare(unproven []ssHHealUnprovenEntry) {
	if p.status == "unreadable" {
		return
	}
	if !p.seeded {
		p.provenSet()
	}
	for _, u := range unproven {
		if !p.reported[ssSha256Hex(u.cmd)] && p.reportable(u.cmd) {
			p.echoFor(u.cmd)
		}
	}
}

// finish is Provenance.finish(present, unproven, log=_settings_heal_log).
func (p *ssHHealProv) finish(present []ssHHealCtx, unproven []ssHHealUnprovenEntry) {
	defer ssHHealRecoverAbort()
	if p.status == "unreadable" {
		return
	}
	var seeds []ssHHealCtx
	if !p.seeded {
		proven, seen := p.provenSet(), map[ssHHealCtx]bool{}
		for _, x := range present {
			if proven[x] && !seen[x] {
				seen[x] = true
				seeds = append(seeds, x)
			}
		}
	}
	type report struct{ event, cmd, digest, echo string }
	var reports []report
	seen := map[string]bool{}
	for _, u := range unproven {
		d := ssSha256Hex(u.cmd)
		if p.reported[d] || seen[d] || !p.reportable(u.cmd) {
			continue
		}
		seen[d] = true
		reports = append(reports, report{event: u.event, cmd: u.cmd, digest: d})
	}
	if p.seeded && len(reports) == 0 && p.status == "ok" && !ssLedgerHasPending(p.ledgerPath) {
		return
	}
	// The ledger seed and every report are decided here; the heal-log echo is
	// computed up front so a redaction hand-off happens before any write.
	for i := range reports { // decided before anything is written
		reports[i].echo = p.echoFor(reports[i].cmd)
	}
	now := ssHHealNum(time.Now().Unix())
	var logged []report
	written, reset := ssHHealUpdate(p.ledgerPath, func(data pyObj) (pyObj, bool) {
		changed := false
		if !ssObjHas(ssHHealObj(data, "contexts_seeded"), p.key) {
			entries := pyObj{}
			for _, x := range seeds {
				entries = append(entries, pyKV{x.digest(), pyObj{{"source", "migration-seed"}, {"ts", now}, {"cmd", ssSha256Hex(x.cmd)}}})
			}
			data, _ = ssHHealMergeInto(data, "contexts", p.key, entries)
			data = pyObjSet(data, "contexts_seeded", pyObjSet(ssHHealObj(data, "contexts_seeded"), p.key, now))
			changed = true
		}
		rep := ssHHealObj(data, "reported")
		done, _ := ptQGet(rep, p.key, []any{}).([]any)
		has := map[string]bool{}
		for _, d := range done {
			if s, ok := d.(string); ok {
				has[s] = true
			}
		}
		for _, r := range reports {
			if !has[r.digest] {
				has[r.digest] = true
				done = append(done, r.digest)
				logged = append(logged, r)
				changed = true
			}
		}
		if done == nil {
			done = []any{}
		}
		data = pyObjSet(data, "reported", pyObjSet(rep, p.key, done))
		return data, changed
	})
	if reset {
		ssHealLog(p.c, "hook_provenance_reset", pyObj{{"reason", "corrupt ledger moved aside; template-only proof"}})
	}
	if written {
		for _, r := range logged {
			ssHealLog(p.c, "hook_unproven", pyObj{{"event", r.event}, {"sha256", r.digest}, {"command", r.echo},
				{"settings", p.settingsPath},
				{"reason", "not recorded by Token Optimizer and not a shipped template; left in place"}})
		}
	}
}
