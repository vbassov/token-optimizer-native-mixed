package settings

// ss_hheal.go: the provenance core of the settings.json hook heals
// (skills/token-optimizer/scripts/hook_provenance.py):
//
//	entry_context, context_digest                               SsHHealCtx / SsHHealEntryContext / ...
//	settings_key                                                ssHHealSettingsKey
//	load_ledger, _valid, _empty, _read_regular                  ssHHealLoadLedger
//	_update, _write_atomic, _merge_pending, _queue               ssHHealUpdate / ssHHealQueue
//	_record_entries, _contexts_status, _record_failed            ssHHealRecordEntries / ...
//	record_rewrites, _hook_slots                                 ssHHealRecordRewrites
//	echo_command                                                 SsHHealEchoCommand
//	Provenance (from_facade, proof, verdict, verdict_entry, finish)  ssHHealProv
//	shipped_hook_templates.SHIPPED_HOOK_CONTEXTS                 SsHHealShippedContexts (read from the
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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- Python str helpers ------------------------------------------------------------

// SsHHealPyLower is str.lower() (hook_text.go).
func SsHHealPyLower(s string) string { return pyx.HookLower(s) }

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
	case pyx.Dict:
		if len(x) == 0 {
			b.WriteString("{}")
			return
		}
		kvs := append(pyx.Dict(nil), x...)
		sort.SliceStable(kvs, func(i, j int) bool { return kvs[i].K < kvs[j].K })
		b.WriteByte('{')
		for i, kv := range kvs {
			if i > 0 {
				b.WriteByte(',')
			}
			pad(level + 1)
			pyx.DumpStr(b, kv.K, true)
			b.WriteString(": ")
			ssHHealDumpSorted1To(b, kv.V, level+1)
		}
		pad(level)
		b.WriteByte('}')
	default:
		pyx.DumpTo(b, v, true, true)
	}
}

func ssHHealNum(n int64) json.Number { return json.Number(strconv.FormatInt(n, 10)) }

// ssHHealObj is d.get(k) as a dict ({} when absent or not a dict).
func ssHHealObj(o pyx.Dict, k string) pyx.Dict {
	v, _ := pyx.DictGet(o, k)
	x, _ := v.(pyx.Dict)
	if x == nil {
		x = pyx.Dict{}
	}
	return x
}

// ---- entry contexts ------------------------------------------------------------------

// SsHHealCtx is an entry context (event, matcher, hook type, command); typNone
// is a None type. As a "head" (context[:3]) cmd is ignored.
type SsHHealCtx struct {
	Event, Matcher, Typ string
	typNone             bool
	Cmd                 string
}

func (x SsHHealCtx) list() []any {
	var t any = x.Typ
	if x.typNone {
		t = nil
	}
	return []any{x.Event, x.Matcher, t, x.Cmd}
}

// digest is context_digest: sha256 of json.dumps(list(context)).
func (x SsHHealCtx) digest() string { return SsSha256Hex(pyx.Dumps(x.list(), true, false)) }

func (x SsHHealCtx) sameHead(y SsHHealCtx) bool {
	return x.Event == y.Event && x.Matcher == y.Matcher && x.Typ == y.Typ && x.typNone == y.typNone
}

// SsHHealEntryContext is entry_context(event, group, hook).
func SsHHealEntryContext(event string, group, hook any) (SsHHealCtx, bool) {
	g, ok1 := group.(pyx.Dict)
	h, ok2 := hook.(pyx.Dict)
	if !ok1 || !ok2 {
		return SsHHealCtx{}, false
	}
	m, ok := pyx.DictGetOr(g, "matcher", "").(string)
	if !ok {
		return SsHHealCtx{}, false
	}
	cmd, ok := pyx.DictGetOr(h, "command", nil).(string)
	if !ok || cmd == "" {
		return SsHHealCtx{}, false
	}
	x := SsHHealCtx{Event: event, Matcher: m, Cmd: cmd}
	switch t := pyx.DictGetOr(h, "type", nil).(type) {
	case nil:
		x.typNone = true
	case string:
		x.Typ = t
	default:
		return SsHHealCtx{}, false
	}
	return x, true
}

// ssHHealSettingsKey is settings_key(path): resolved and normcased.
func ssHHealSettingsKey(p string) string {
	return strings.ReplaceAll(SsPyLower(SsResolveLoose(p)), "/", `\`)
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
	if st.Size() > platform.JSONFileMax {
		pyx.Fail("hook_provenance_file_too_large")
	}
	return os.ReadFile(p)
}

// ssHHealEmptyLedger is _empty().
func ssHHealEmptyLedger() pyx.Dict {
	return pyx.Dict{{K: "version", V: json.Number("1")}, {K: "files", V: pyx.Dict{}}, {K: "seeded", V: pyx.Dict{}},
		{K: "reported", V: pyx.Dict{}}, {K: "contexts", V: pyx.Dict{}}, {K: "contexts_seeded", V: pyx.Dict{}}}
}

// ssHHealLedgerValid is _valid(data).
func ssHHealLedgerValid(v any) bool {
	d, ok := v.(pyx.Dict)
	if !ok || !SsPyEqual(pyx.DictGetOr(d, "version", nil), json.Number("1")) {
		return false
	}
	if !SsRecordsOK(pyx.DictGetOr(d, "files", nil)) || !SsRecordsOK(pyx.DictGetOr(d, "contexts", pyx.Dict{})) {
		return false
	}
	if _, ok := pyx.DictGetOr(d, "contexts_seeded", pyx.Dict{}).(pyx.Dict); !ok {
		return false
	}
	if _, ok := pyx.DictGetOr(d, "seeded", pyx.Dict{}).(pyx.Dict); !ok {
		return false
	}
	rep, ok := pyx.DictGetOr(d, "reported", pyx.Dict{}).(pyx.Dict)
	if !ok {
		return false
	}
	for _, kv := range rep {
		list, ok := kv.V.([]any)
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
func ssHHealLoadLedger(path string) (pyx.Dict, string) {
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
	v, jerr := pyx.Loads(string(raw))
	if jerr != nil {
		if errors.Is(jerr, pyx.ErrPyJSONDecode) {
			return ssHHealEmptyLedger(), "corrupt"
		}
		pyx.Fail("hook_provenance_json_unsure")
	}
	d, isObj := v.(pyx.Dict)
	if isObj {
		if n, ok := pyx.DictGetOr(d, "version", nil).(json.Number); ok && pyx.NumberIsInt(n) && pyx.IntRepr(n) != "1" {
			return ssHHealEmptyLedger(), "unreadable"
		}
	}
	if !ssHHealLedgerValid(v) {
		return ssHHealEmptyLedger(), "corrupt"
	}
	for _, s := range []string{"seeded", "reported", "contexts", "contexts_seeded"} {
		if !SsObjHas(d, s) {
			d = append(d, pyx.DictItem{K: s, V: pyx.Dict{}})
		}
	}
	return d, "ok"
}

// ssHHealWriteLedger is _write_atomic(path, data).
func ssHHealWriteLedger(path string, data pyx.Dict) bool {
	return platform.WriteFileAtomicSyncLoose(path, []byte(strings.ReplaceAll(ssHHealDumpSorted1(data), "\n", "\r\n")), 0o600) == nil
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
func ssHHealMergeInto(data pyx.Dict, section, key string, entries pyx.Dict) (pyx.Dict, bool) {
	sec := ssHHealObj(data, section)
	target := ssHHealObj(sec, key)
	added := false
	for _, e := range entries {
		if !SsObjHas(target, e.K) {
			target = append(target, e)
			added = true
		}
	}
	sec = quality.JsonObjSet(sec, key, target)
	return quality.JsonObjSet(data, section, sec), added
}

// ssHHealMergePending is _merge_pending(path, data): data and the record
// files to delete once the ledger write lands.
func ssHHealMergePending(path string, data pyx.Dict) (pyx.Dict, []string) {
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
		v, jerr := pyx.Loads(string(raw))
		if jerr != nil {
			if !errors.Is(jerr, pyx.ErrPyJSONDecode) {
				pyx.Fail("hook_provenance_queue_json_unsure")
			}
			done = append(done, p)
			continue
		}
		body, isObj := v.(pyx.Dict)
		sv, ok1 := pyx.DictGet(body, "section")
		kv, ok2 := pyx.DictGet(body, "key")
		ev, ok3 := pyx.DictGet(body, "entries")
		if !isObj || !ok1 || !ok2 || !ok3 {
			done = append(done, p) // TypeError / KeyError
			continue
		}
		section, _ := sv.(string)
		key, keyStr := kv.(string)
		if (section != "files" && section != "contexts") || !keyStr || !SsRecordsOK(pyx.Dict{{K: key, V: ev}}) {
			done = append(done, p)
			continue
		}
		data, _ = ssHHealMergeInto(data, section, key, ev.(pyx.Dict))
		done = append(done, p)
	}
	return data, done
}

// ssHHealUpdate is _update(path, mutate): (written, reset).
func ssHHealUpdate(path string, mutate func(pyx.Dict) (pyx.Dict, bool)) (bool, bool) {
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		return false, false
	}
	release, held := SsResetLock(path+".flock", 2*time.Second)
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
func ssHHealQueue(path, section, key string, entries pyx.Dict) bool {
	digests := make([]string, len(entries))
	for i, e := range entries {
		digests[i] = e.K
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
		[]byte(strings.ReplaceAll(body, "\n", "\r\n")), 0o600, platform.PtSyncStrict) == nil
}

// ssHHealRecordEntries is _record_entries: "ok", "queued" or "failed".
func ssHHealRecordEntries(ledger, section, key string, entries pyx.Dict) string {
	written, _ := ssHHealUpdate(ledger, func(data pyx.Dict) (pyx.Dict, bool) {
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
func ssHHealContextsStatus(ledger, settingsPath string, contexts []SsHHealCtx, source string) string {
	if len(contexts) == 0 {
		return "ok"
	}
	now := ssHHealNum(time.Now().Unix())
	entries := pyx.Dict{}
	for _, x := range contexts {
		entries = quality.JsonObjSet(entries, x.digest(), pyx.Dict{{K: "source", V: source}, {K: "ts", V: now}, {K: "cmd", V: SsSha256Hex(x.Cmd)}})
	}
	return ssHHealRecordEntries(ledger, "contexts", ssHHealSettingsKey(settingsPath), entries)
}

// ssHHealRecordFailed is _record_failed (heal log, exceptions swallowed).
func ssHHealRecordFailed(c *SsCtx, source string, count int, status, settings string) {
	defer platform.SwallowAs[SsHealAbort]() // the heal log's UnicodeDecodeError: `except Exception` swallows it
	reason := "not recorded; a later malformed copy will be kept, never removed"
	if status == "queued" {
		reason = "queued beside the ledger; lands with the next ledger write"
	}
	SsHealLog(c, "hook_provenance_record_failed", pyx.Dict{{K: "source", V: source}, {K: "entries", V: ssHHealNum(int64(count))},
		{K: "queued", V: status == "queued"}, {K: "settings", V: settings}, {K: "reason", V: reason}})
}

func ssHHealLedgerPath(c *SsCtx) string { return filepath.Join(SsHealDir(c), "hook_provenance.json") }

type ssHHealSlot struct {
	event  string
	gi, hi int
	x      SsHHealCtx
	ok     bool
}

// ssHHealHookSlots is _hook_slots(settings).
func ssHHealHookSlots(settings pyx.Dict) []ssHHealSlot {
	hooks, _ := pyx.DictGetOr(settings, "hooks", nil).(pyx.Dict)
	var out []ssHHealSlot
	for _, ev := range hooks {
		groups, _ := ev.V.([]any)
		for gi, g := range groups {
			grp, isObj := g.(pyx.Dict)
			var entries []any
			if isObj {
				entries, _ = pyx.DictGetOr(grp, "hooks", nil).([]any)
			}
			for hi, h := range entries {
				x, ok := SsHHealEntryContext(ev.K, g, h)
				out = append(out, ssHHealSlot{ev.K, gi, hi, x, ok})
			}
		}
	}
	return out
}

// ssHHealRewritesPlan is the deciding half of record_rewrites(facade,
// before, after, source): the entries to record. It reads nothing the
// settings write changes, so the caller runs it before that write (every
// hand-off happens first).
func ssHHealRewritesPlan(c *SsCtx, before, after pyx.Dict) (*ssHHealProv, []SsHHealCtx) {
	p := SsHHealNewProv(c, SsSettingsPath(c))
	olds, news := ssHHealHookSlots(before), ssHHealHookSlots(after)
	var ctxs []SsHHealCtx
	for i := 0; i < len(olds) && i < len(news); i++ {
		o, n := olds[i], news[i]
		if o.event != n.event || o.gi != n.gi || o.hi != n.hi || !o.ok || !n.ok || o.x == n.x {
			continue
		}
		if n.x.sameHead(o.x) && p.proof(o.x.Cmd, o.x) != "" {
			ctxs = append(ctxs, n.x)
		}
	}
	return p, ctxs
}

// ssHHealRewritesCommit is the recording half of record_rewrites.
func ssHHealRewritesCommit(c *SsCtx, p *ssHHealProv, ctxs []SsHHealCtx, source string) {
	defer platform.SwallowAs[SsHealAbort]() // the heal log's UnicodeDecodeError: `except Exception` swallows it
	if len(ctxs) == 0 {
		return
	}
	status := "failed"
	if SsHealEnsureDir(c) != "" {
		status = ssHHealContextsStatus(p.ledgerPath, p.settingsPath, ctxs, source)
	}
	if status != "ok" {
		ssHHealRecordFailed(c, source, len(ctxs), status, p.settingsPath)
	}
}

// SsHHealEchoCommand is echo_command(command, limit): redacted, then cut. When
// redaction is unavailable nothing of the command is shown.
func SsHHealEchoCommand(c *SsCtx, cmd string, limit int) string {
	SsQRedactOnce(c.Env)
	c.Env.RedactStatus()
	shown, ok := redact.Credentials(cmd, true)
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
	ctxs []SsHHealCtx
}

// SsHHealShippedContexts is shipped_hook_templates.SHIPPED_HOOK_CONTEXTS of
// the running install (the module beside measure.py), parsed from its
// literal tuples; once the module is gone, from the copy in
// rp_shipped_hooks.go.
func SsHHealShippedContexts(c *SsCtx) []SsHHealCtx {
	p := filepath.Join(filepath.Dir(SsMeasurePy(c)), "shipped_hook_templates.py")
	ssHHealShipped.Lock()
	defer ssHHealShipped.Unlock()
	if ssHHealShipped.path == p {
		return ssHHealShipped.ctxs
	}
	src, ok := RpScriptSource(filepath.Dir(p), filepath.Base(p), RpShippedHookContextsSrc)
	if !ok {
		pyx.Fail("shipped_templates_unreadable")
	}
	ctxs, ok := SsHHealParseContexts(src, "SHIPPED_HOOK_CONTEXTS")
	if !ok {
		pyx.Fail("shipped_templates_unparsed")
	}
	ctxs = SsHHealRenamed(ctxs)
	ssHHealShipped.path, ssHHealShipped.ctxs = p, ctxs
	return ctxs
}

// SsHHealRenamed adds, for every shipped front-door line naming the binary's
// former name (LegacyBinName, LegacyLauncher), the line naming tokopt, and
// keeps the old one so a copy of it in settings.json is still ours. The module
// lists both itself; the copy in rp_shipped_hooks.go was generated before the
// rename. Each of those also comes with the binary in its current folder
// (platform.PluginExeRel, 6.0.x lines named platform.LegacyExeRel) and naming its target by
// verb (hk_targets.go), as hooks.json does now.
func SsHHealRenamed(ctxs []SsHHealCtx) []SsHHealCtx {
	have := make(map[SsHHealCtx]bool, len(ctxs))
	for _, x := range ctxs {
		have[x] = true
	}
	add := func(x SsHHealCtx) {
		if !have[x] {
			have[x] = true
			ctxs = append(ctxs, x)
		}
	}
	rename := strings.NewReplacer(platform.LegacyLauncher, "hooks/tokopt-launch.sh",
		platform.LegacyBinDirRel+"/"+platform.LegacyBinName+".exe", platform.LegacyExeRel)
	for _, x := range ctxs {
		x.Cmd = rename.Replace(x.Cmd)
		add(x)
		add(SsHHealCtx{x.Event, x.Matcher, x.Typ, x.typNone, platform.HookCmdVerb(x.Cmd)})
		x.Cmd = strings.ReplaceAll(x.Cmd, "/"+platform.LegacyExeRel, "/"+platform.PluginExeRel)
		add(x)
		add(SsHHealCtx{x.Event, x.Matcher, x.Typ, x.typNone, platform.HookCmdVerb(x.Cmd)})
		// The exec-form hooks.json line of the same hook as the recognisers
		// read it (platform.HookExecLine). setup_all_hooks copies such an
		// entry as the wrapper itself (SsHSetScriptEntry), already above.
		if direct, ok := ssHHealDirectLine(x.Cmd); ok {
			add(SsHHealCtx{x.Event, x.Matcher, x.Typ, x.typNone, direct})
			add(SsHHealCtx{x.Event, x.Matcher, x.Typ, x.typNone, platform.HookCmdVerb(direct)})
		}
	}
	return ctxs
}

// ssHHealDirectLine is the exec-form line of a front-door wrapper line that
// runs the binary from its current folder: `"$X" hook --root "$D" <target>;`
// becomes `"${CLAUDE_PLUGIN_ROOT}/<PluginExeRel>" hook --root
// "${CLAUDE_PLUGIN_ROOT}" <target>`.
func ssHHealDirectLine(cmd string) (string, bool) {
	const door = `"$X" hook --root "$D" `
	if !strings.Contains(cmd, `X="$D/`+platform.PluginExeRel+`"`) {
		return "", false
	}
	_, rest, found := strings.Cut(cmd, door)
	if !found {
		return "", false
	}
	target, _, found := strings.Cut(rest, ";")
	if !found || target == "" {
		return "", false
	}
	return `"${CLAUDE_PLUGIN_ROOT}/` + platform.PluginExeRel + `" hook --root "${CLAUDE_PLUGIN_ROOT}" ` + target, true
}

// SsHHealParseContexts reads `NAME = frozenset((` (tuple, ...) `))` where each
// tuple is four plain string literals (the third may be None). Anything else
// is refused (ok=false).
func SsHHealParseContexts(src, name string) ([]SsHHealCtx, bool) {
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
	var out []SsHHealCtx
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
		out = append(out, SsHHealCtx{Event: f[0], Matcher: f[1], Typ: f[2], typNone: none, Cmd: f[3]})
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

// SsHHealInstantiate is instantiate((template,), roots, _resolve_hook_command).
func SsHHealInstantiate(t string, roots []string) []string {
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
	SsHHealUnproven
)

// ssHHealProv is hook_provenance.Provenance.from_facade(facade, settings_path).
type ssHHealProv struct {
	c            *SsCtx
	ledgerPath   string
	settingsPath string
	key          string
	status       string
	recorded     map[string]bool
	seeded       bool
	reported     map[string]bool
	roots        []string
	current      map[string]bool
	proven       map[SsHHealCtx]bool // lazily: the shipped contexts instantiated
	echo         map[string]string
}

// ssHHealSamePath is _same_path(a, b): resolved (strict=False), normcased.
func ssHHealSamePath(a, b string) bool {
	return ssHHealSettingsKey(a) == ssHHealSettingsKey(b)
}

func SsHHealNewProv(c *SsCtx, settingsPath string) *ssHHealProv {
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
			p.recorded[kv.K] = true
		}
		p.seeded = SsObjHas(ssHHealObj(data, "contexts_seeded"), p.key)
		if list, ok := pyx.DictGetOr(ssHHealObj(data, "reported"), p.key, []any{}).([]any); ok {
			for _, d := range list {
				if s, ok := d.(string); ok {
					p.reported[s] = true
				}
			}
		}
	}
	return p
}

func (p *ssHHealProv) provenSet() map[SsHHealCtx]bool {
	if p.proven != nil {
		return p.proven
	}
	p.proven = map[SsHHealCtx]bool{}
	for _, s := range SsHHealShippedContexts(p.c) {
		for _, cmd := range SsHHealInstantiate(s.Cmd, p.roots) {
			x := s
			x.Cmd = cmd
			p.proven[x] = true
		}
	}
	return p.proven
}

// proof is Provenance.proof(command, head[:3]): "template", "ledger" or "".
func (p *ssHHealProv) proof(cmd string, head SsHHealCtx) string {
	full := head
	full.Cmd = cmd
	if p.provenSet()[full] {
		return "template"
	}
	if p.recorded[full.digest()] {
		return "ledger"
	}
	return ""
}

// verdictEntry is Provenance.verdict_entry(event, group, hook).
func (p *ssHHealProv) VerdictEntry(event string, group, hook pyx.Dict) int {
	x, ok := SsHHealEntryContext(event, group, hook)
	if !ok {
		cmd, isStr := pyx.DictGetOr(hook, "command", "").(string)
		if !isStr || cmd == "" || p.current[cmd] || !ssLooksMalformed(cmd) {
			return ssHHealKeep
		}
		return SsHHealUnproven
	}
	if !ssLooksMalformed(x.Cmd) || p.current[x.Cmd] {
		return ssHHealKeep
	}
	if p.proof(x.Cmd, x) != "" {
		return ssHHealRemove
	}
	return SsHHealUnproven
}

func (p *ssHHealProv) Reportable(cmd string) bool {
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
	e := SsHHealEchoCommand(p.c, cmd, 200)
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
		if !p.reported[SsSha256Hex(u.cmd)] && p.Reportable(u.cmd) {
			p.echoFor(u.cmd)
		}
	}
}

// finish is Provenance.finish(present, unproven, log=_settings_heal_log).
func (p *ssHHealProv) finish(present []SsHHealCtx, unproven []ssHHealUnprovenEntry) {
	defer platform.SwallowAs[SsHealAbort]() // the heal log's UnicodeDecodeError: `except Exception` swallows it
	if p.status == "unreadable" {
		return
	}
	var seeds []SsHHealCtx
	if !p.seeded {
		proven, seen := p.provenSet(), map[SsHHealCtx]bool{}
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
		d := SsSha256Hex(u.cmd)
		if p.reported[d] || seen[d] || !p.Reportable(u.cmd) {
			continue
		}
		seen[d] = true
		reports = append(reports, report{event: u.event, cmd: u.cmd, digest: d})
	}
	if p.seeded && len(reports) == 0 && p.status == "ok" && !SsLedgerHasPending(p.ledgerPath) {
		return
	}
	// The ledger seed and every report are decided here; the heal-log echo is
	// computed up front so a redaction hand-off happens before any write.
	for i := range reports { // decided before anything is written
		reports[i].echo = p.echoFor(reports[i].cmd)
	}
	now := ssHHealNum(time.Now().Unix())
	var logged []report
	written, reset := ssHHealUpdate(p.ledgerPath, func(data pyx.Dict) (pyx.Dict, bool) {
		changed := false
		if !SsObjHas(ssHHealObj(data, "contexts_seeded"), p.key) {
			entries := pyx.Dict{}
			for _, x := range seeds {
				entries = append(entries, pyx.DictItem{K: x.digest(), V: pyx.Dict{{K: "source", V: "migration-seed"}, {K: "ts", V: now}, {K: "cmd", V: SsSha256Hex(x.Cmd)}}})
			}
			data, _ = ssHHealMergeInto(data, "contexts", p.key, entries)
			data = quality.JsonObjSet(data, "contexts_seeded", quality.JsonObjSet(ssHHealObj(data, "contexts_seeded"), p.key, now))
			changed = true
		}
		rep := ssHHealObj(data, "reported")
		done, _ := pyx.DictGetOr(rep, p.key, []any{}).([]any)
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
		data = quality.JsonObjSet(data, "reported", quality.JsonObjSet(rep, p.key, done))
		return data, changed
	})
	if reset {
		SsHealLog(p.c, "hook_provenance_reset", pyx.Dict{{K: "reason", V: "corrupt ledger moved aside; template-only proof"}})
	}
	if written {
		for _, r := range logged {
			SsHealLog(p.c, "hook_unproven", pyx.Dict{{K: "event", V: r.event}, {K: "sha256", V: r.digest}, {K: "command", V: r.echo},
				{K: "settings", V: p.settingsPath},
				{K: "reason", V: "not recorded by Token Optimizer and not a shipped template; left in place"}})
		}
	}
}
