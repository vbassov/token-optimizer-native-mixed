package settings

// ss_settings_heal.go: the settings.json self-heal (lifecycle.py
// _maybe_self_heal_settings 4600 and its _settings_* helpers 4128-4345) and
// the secret-free snapshot it keeps (skills/token-optimizer/scripts/
// settings_backup.py: scrub, update_highwater, read_highwater, read_meta,
// migrate_to_secret_free).
//
// The healthy sighting (the steady state: settings.json holds a user key) is
// native: the migration pass over the heal dir, tombstones of keys a restore
// put back and the user removed again, the high-water snapshot and
// last_healthy.json. The restore of a wiped file (wipe residue with keys the
// snapshot still has) hands off. An exception Python's blanket except
// swallows (UnicodeDecodeError, AttributeError, TypeError in a helper that
// does not catch it) aborts the heal through SsHealAbort.

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// SsHealAbort is an exception that escapes to _maybe_self_heal_settings'
// `except Exception: pass`.
type SsHealAbort struct{}

func ssHealAbortNow() { panic(SsHealAbort{}) }

var (
	errSsTextOS     = errors.New("OSError")
	errSsTextDecode = errors.New("UnicodeDecodeError")
)

// ssReadText is Path.read_text(encoding="utf-8") (universal newlines).
func ssReadText(p string) (string, error) {
	st, err := os.Stat(p)
	if err != nil || st.IsDir() {
		return "", errSsTextOS
	}
	if st.Size() > platform.JsonFileMax {
		pyx.PtQFail("heal_file_too_large")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", errSsTextOS
	}
	if !utf8.Valid(b) {
		return "", errSsTextDecode
	}
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), nil
}

// ssJSONLoads is json.loads: (value, ok); ok=false is a JSONDecodeError.
func ssJSONLoads(s string) (any, bool) {
	v, err := pyx.JsonLoads(s)
	if err != nil {
		if errors.Is(err, pyx.ErrPyJSONDecode) {
			return nil, false
		}
		pyx.PtQFail("json_this_port_cannot_judge")
	}
	return v, true
}

// ---- heal dir files -------------------------------------------------------------

// SsHealDir is _settings_heal_dir(): CONFIG_DIR/settings_heal.
func SsHealDir(c *SsCtx) string {
	return filepath.Join(filepath.Dir(quality.ConfigPath(c.Env)), "settings_heal")
}

// SsHealEnsureDir is _settings_heal_ensure_dir ("" = None). The chmod 0o700
// only clears a read-only attribute on Windows, which a directory never has
// here.
func SsHealEnsureDir(c *SsCtx) string {
	d := SsHealDir(c)
	if err := os.MkdirAll(d, 0o777); err != nil {
		return ""
	}
	return d
}

// ssHealWriteSecure is _settings_write_file_secure: a temp file beside the
// target (platform.WriteFileAtomic's name, Python's is mkstemp(".heal-", ".tmp")), a
// text-mode write (CRLF), os.replace.
func ssHealWriteSecure(p, content string) bool {
	if err := os.MkdirAll(filepath.Dir(p), 0o777); err != nil {
		return false
	}
	return platform.WriteStringAtomic(p, strings.ReplaceAll(content, "\n", "\r\n"), 0o600) == nil
}

// SsHealLog is _settings_heal_log(action, **fields): the 1000-line cap, then
// one appended JSON line (ensure_ascii=False, text mode).
func SsHealLog(c *SsCtx, action string, fields pyx.JsonObj) {
	d := SsHealEnsureDir(c)
	if d == "" {
		return
	}
	entry := pyx.JsonObj{{K: "timestamp", V: pyx.PtPyNowISO(time.Now())}, {K: "action", V: action}}
	entry = append(entry, fields...)
	logPath := filepath.Join(d, "heal_log.jsonl")
	if platform.IsFileFollow(logPath) {
		text, err := ssReadText(logPath)
		if err == errSsTextDecode {
			ssHealAbortNow() // UnicodeDecodeError is not caught there
		}
		if err == nil {
			lines := strings.Split(pyx.StripSpace(text), "\n")
			if len(lines) > 1000 {
				ssHealWriteSecure(logPath, strings.Join(lines[len(lines)-500:], "\n")+"\n")
			}
		}
	}
	f, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString(pyx.JsonDumps(entry, false, false) + "\r\n")
	_ = f.Close()
}

// ssStrSet is set(v) for a decoded JSON value whose elements must be str
// (anything else aborts the heal or hands off).
func ssStrSet(v any) map[string]bool {
	out := map[string]bool{}
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			s, ok := e.(string)
			if !ok {
				switch e.(type) {
				case []any, pyx.JsonObj:
					ssHealAbortNow() // unhashable: TypeError
				}
				pyx.PtQFail("heal_key_set_non_str")
			}
			out[s] = true
		}
	case string:
		for _, r := range x {
			out[string(r)] = true
		}
	case pyx.JsonObj:
		for _, kv := range x {
			out[kv.K] = true
		}
	default:
		ssHealAbortNow() // not iterable: TypeError
	}
	return out
}

// ssHealReadRestoredKeys is _settings_read_restored_keys.
func ssHealReadRestoredKeys(c *SsCtx) map[string]bool {
	p := filepath.Join(SsHealDir(c), "heal_log.jsonl")
	if !platform.IsFileFollow(p) {
		return nil
	}
	text, err := ssReadText(p)
	if err == errSsTextDecode {
		ssHealAbortNow()
	}
	if err != nil {
		return nil
	}
	lines := strings.Split(pyx.StripSpace(text), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if pyx.StripSpace(lines[i]) == "" {
			continue
		}
		v, ok := ssJSONLoads(lines[i])
		if !ok {
			return nil
		}
		entry, isObj := v.(pyx.JsonObj)
		if !isObj {
			ssHealAbortNow() // .get on a non-dict
		}
		if a, ok := pyx.PtQGet(entry, "action", nil).(string); ok && a == "restore" {
			return ssStrSet(pyx.PtQGet(entry, "restored_keys", []any{}))
		}
	}
	return nil
}

// ssHealReadTombstones is _settings_read_tombstones.
func ssHealReadTombstones(c *SsCtx) map[string]bool {
	p := filepath.Join(SsHealDir(c), "tombstones.json")
	if !platform.IsFileFollow(p) {
		return map[string]bool{}
	}
	text, err := ssReadText(p)
	if err == errSsTextDecode {
		ssHealAbortNow()
	}
	if err != nil {
		return map[string]bool{}
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return map[string]bool{}
	}
	if d, isObj := v.(pyx.JsonObj); isObj {
		return ssStrSet(pyx.PtQGet(d, "tombstoned_keys", []any{}))
	}
	return map[string]bool{}
}

// ssHealWriteTombstone is _settings_write_tombstone(key).
func ssHealWriteTombstone(c *SsCtx, key string) {
	d := SsHealEnsureDir(c)
	if d == "" {
		return
	}
	p := filepath.Join(d, "tombstones.json")
	existing := map[string]bool{}
	if platform.IsFileFollow(p) {
		text, err := ssReadText(p)
		if err == errSsTextDecode {
			ssHealAbortNow()
		}
		if err != nil {
			return
		}
		v, ok := ssJSONLoads(text)
		if !ok {
			return
		}
		if o, isObj := v.(pyx.JsonObj); isObj {
			existing = ssStrSet(pyx.PtQGet(o, "tombstoned_keys", []any{}))
		}
	}
	existing[key] = true
	ssHealWriteSecure(p, quality.JsonDumpsIndent(pyx.JsonObj{
		{K: "tombstoned_keys", V: ssSortedList(existing)},
		{K: "updated", V: pyx.PtPyNowISO(time.Now())},
	}, true)+"\n")
}

func ssSetSortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func ssSortedList(set map[string]bool) []any {
	keys := ssSetSortedKeys(set)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

func ssStrList(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// ---- the scrub (settings_backup) ----------------------------------------------------

var (
	ssDropKeys = map[string]bool{"env": true, "apiKeyHelper": true, "awsAuthRefresh": true,
		"awsCredentialExport": true, "otelHeadersHelper": true}
	ssSafeKeys = map[string]bool{"hooks": true, "keybindings": true, "authors": true, "author": true}
	ssMCPDrop  = map[string]bool{"env": true, "headers": true, "headersHelper": true, "apiKeyHelper": true}
	ssSecretRe = pyx.LazyPy(`token|secret|key|password|credential|auth`, pyx.ReI)
)

// SsScrubber carries one scrub's _Stats and the redaction state.
type SsScrubber struct {
	C        *SsCtx
	withheld []string
	partial  []string
	values   int
	ready    bool
}

// flagged is settings_backup._flagged.
func (s *SsScrubber) Flagged(text string) bool {
	if text == "" {
		return false
	}
	if !s.ready {
		// credential_patterns._custom_state(): the first one of the process
		// writes redact-patterns-status.json.
		SsQRedactOnce(s.C.Env)
		s.C.Env.RedactStatus()
		s.ready = true
	}
	red, ok := redact.RedactCredentials(text, false)
	if !ok {
		// A broken pattern file: the built-in detectors only, as
		// settings_backup does. Patterns or text this port cannot judge:
		// withhold the value.
		if _, why := redact.RdCustomCached(); why == redact.RdWhyCustomFailed && !pyx.UnicodeRisky(text) {
			return ssBuiltinFlagged(text)
		}
		return true
	}
	if red != text {
		return true
	}
	return redact.RdMayContainCredentials(text) && ssScanForCredentials(text)
}

// ssBuiltinFlagged searches text with the shipped detectors alone.
func ssBuiltinFlagged(text string) bool {
	e, err := redact.RdEngineGet()
	if err != nil {
		return true
	}
	for i := range e.Pats {
		if pyx.ReSearch(e.Pats[i].Re, text) != nil {
			return true
		}
	}
	return false
}

// ssScanForCredentials is bool(credential_patterns.scan_for_credentials(text)).
func ssScanForCredentials(text string) bool {
	// A detector that cannot run counts as a hit: the value is withheld.
	e, err := redact.RdEngineGet()
	if err != nil {
		return true
	}
	custom, why := redact.RdCustomCached()
	if why != "" {
		return true
	}
	ordered := append(append([]redact.RdPattern{}, custom.Patterns...), e.Pats...)
	hit := func(seg string) bool {
		for i := range ordered {
			if pyx.ReSearch(ordered[i].Re, seg) != nil {
				return true
			}
		}
		return false
	}
	for _, line := range pyx.SplitLines(text) {
		rs := []rune(line)
		ms, err := pyx.PyreFindAllRunes(e.Placeholder, rs)
		if err != nil {
			return true
		}
		last := 0
		var segments []string
		for _, m := range ms {
			if m.Index > last {
				segments = append(segments, string(rs[last:m.Index]))
			}
			ph := m.String()
			interior := ph[len(redact.RdPlaceholderOpen) : len(ph)-1]
			for i := range ordered {
				if m2 := pyx.ReSearch(ordered[i].Re, interior); m2 != nil &&
					!(ordered[i].Label == interior && m2.String() == interior) {
					return true
				}
			}
			last = m.Index + m.Length
		}
		if last < len(rs) {
			segments = append(segments, string(rs[last:]))
		}
		for _, seg := range segments {
			if hit(seg) {
				return true
			}
		}
	}
	return false
}

func (s *SsScrubber) secretName(name string) bool {
	return !ssSafeKeys[name] && pyx.ReSearch(ssSecretRe(), name) != nil
}

func ssIsStr(v any) bool { _, ok := v.(string); return ok }

// tree is _tree: (copy, dropped).
func (s *SsScrubber) tree(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if s.Flagged(x) {
			s.values++
			return nil, true
		}
		return x, false
	case pyx.JsonObj:
		out := pyx.JsonObj{}
		for _, kv := range x {
			if s.Flagged(kv.K) || (s.secretName(kv.K) && ssIsStr(kv.V)) {
				s.values++
				continue
			}
			if kept, drop := s.tree(kv.V); !drop {
				out = append(out, pyx.JsonKV{K: kv.K, V: kept})
			}
		}
		return out, false
	case []any:
		out := make([]any, 0, len(x))
		for _, e := range x {
			if kept, drop := s.tree(e); !drop {
				out = append(out, kept)
			}
		}
		return out, false
	}
	return v, false
}

// args is _args.
func (s *SsScrubber) args(args []any) []any {
	out := make([]any, 0, len(args))
	skip := false
	for _, a := range args {
		as, isStr := a.(string)
		if skip {
			skip = false
			if !(isStr && strings.HasPrefix(as, "-")) {
				s.values++
				continue
			}
		}
		if isStr && strings.HasPrefix(as, "-") && !strings.Contains(as, "=") && s.secretName(strings.TrimLeft(as, "-")) {
			s.values++
			skip = true
			continue
		}
		kept, drop := s.tree(a)
		if drop {
			if n := len(out); n > 0 {
				if prev, ok := out[n-1].(string); ok && strings.HasPrefix(prev, "-") && !strings.Contains(prev, "=") {
					out = out[:n-1]
				}
			}
			continue
		}
		out = append(out, kept)
	}
	return out
}

// mcp is _mcp.
func (s *SsScrubber) mcp(v any) (any, bool) {
	x, ok := v.(pyx.JsonObj)
	if !ok {
		return s.tree(v)
	}
	out := pyx.JsonObj{}
	for _, kv := range x {
		cfg, isObj := kv.V.(pyx.JsonObj)
		if !isObj {
			if kept, drop := s.tree(kv.V); !drop {
				out = append(out, pyx.JsonKV{K: kv.K, V: kept})
			}
			continue
		}
		server := pyx.JsonObj{}
		for _, f := range cfg {
			if ssMCPDrop[f.K] {
				s.values++
				continue
			}
			if list, isList := f.V.([]any); f.K == "args" && isList {
				server = append(server, pyx.JsonKV{K: f.K, V: s.args(list)})
				continue
			}
			var kept any
			drop := true
			if !(s.secretName(f.K) && ssIsStr(f.V)) {
				kept, drop = s.tree(f.V)
			}
			if drop {
				s.values++ // a flagged string was counted by _tree too (Python quirk)
			} else {
				server = append(server, pyx.JsonKV{K: f.K, V: kept})
			}
		}
		out = append(out, pyx.JsonKV{K: kv.K, V: server})
	}
	return out, false
}

// hooks is _hooks.
func (s *SsScrubber) hooks(v any) (any, bool) {
	clean, drop := s.tree(v)
	if drop {
		return nil, true
	}
	d, ok := clean.(pyx.JsonObj)
	if !ok {
		return clean, false
	}
	out := pyx.JsonObj{}
	for _, kv := range d {
		groups, _ := kv.V.([]any)
		var kept []any
		for _, g := range groups {
			grp, isObj := g.(pyx.JsonObj)
			var entries []any
			isList := false
			if isObj {
				entries, isList = pyx.PtQGet(grp, "hooks", nil).([]any)
			}
			if !isList {
				kept = append(kept, g)
				continue
			}
			good := make([]any, 0, len(entries))
			for _, e := range entries {
				if eo, ok := e.(pyx.JsonObj); ok {
					t, _ := pyx.PtQGet(eo, "type", nil).(string)
					if t == "command" && !ssIsStr(pyx.PtQGet(eo, "command", nil)) {
						continue
					}
				}
				good = append(good, e)
			}
			if len(good) > 0 {
				kept = append(kept, quality.JsonObjSet(SsObjCopy(grp), "hooks", good))
			}
		}
		if len(kept) > 0 {
			out = append(out, pyx.JsonKV{K: kv.K, V: kept})
		}
	}
	return out, false
}

// ssScrub is settings_backup.scrub(data): (clean, stats).
func ssScrub(c *SsCtx, data any) (pyx.JsonObj, *SsScrubber) {
	s := &SsScrubber{C: c}
	clean := pyx.JsonObj{}
	d, ok := data.(pyx.JsonObj)
	if !ok {
		return clean, s
	}
	for _, kv := range d {
		if ssDropKeys[kv.K] || s.secretName(kv.K) || s.Flagged(kv.K) {
			s.withheld = append(s.withheld, kv.K)
			continue
		}
		before := s.values
		var kept any
		var drop bool
		switch kv.K {
		case "mcpServers", "_disabledMcpServers":
			kept, drop = s.mcp(kv.V)
		case "hooks":
			kept, drop = s.hooks(kv.V)
		default:
			kept, drop = s.tree(kv.V)
			if kv.K == "statusLine" && !drop {
				ko, isObj := kept.(pyx.JsonObj)
				if !isObj || !ssIsStr(pyx.PtQGet(ko, "command", nil)) {
					drop = true
				}
			}
		}
		if drop {
			s.withheld = append(s.withheld, kv.K)
			continue
		}
		if s.values > before {
			s.partial = append(s.partial, kv.K)
		}
		clean = append(clean, pyx.JsonKV{K: kv.K, V: kept})
	}
	return clean, s
}

// ssBackupDump is settings_backup._dump.
func ssBackupDump(v any) string { return quality.JsonDumpsIndent(v, false) + "\n" }

// ssBackupMeta is settings_backup._meta(clean, stats, timestamp).
func ssBackupMeta(clean pyx.JsonObj, s *SsScrubber, timestamp any) pyx.JsonObj {
	keys := make([]string, len(clean))
	for i, kv := range clean {
		keys[i] = kv.K
	}
	sort.Strings(keys)
	withheld := append([]string{}, s.withheld...)
	sort.Strings(withheld)
	partial := append([]string{}, s.partial...)
	sort.Strings(partial)
	if !pyx.PtQTruthy(timestamp) {
		timestamp = pyx.PtPyNowISO(time.Now())
	}
	return pyx.JsonObj{
		{K: "key_count", V: json.Number(pyx.Itoa(len(clean)))},
		{K: "key_set", V: ssStrList(keys)},
		{K: "withheld_keys", V: ssStrList(withheld)},
		{K: "scrubbed_in", V: ssStrList(partial)},
		{K: "timestamp", V: timestamp},
	}
}

// ssHealReadHighwaterRaw is _settings_read_highwater (nil = None).
func ssHealReadHighwaterRaw(c *SsCtx) pyx.JsonObj {
	p := filepath.Join(SsHealDir(c), "highwater.json")
	if !platform.IsFileFollow(p) {
		return nil
	}
	text, err := ssReadText(p)
	if err == errSsTextDecode {
		ssHealAbortNow() // a ValueError that is not JSONDecodeError escapes
	}
	if err != nil {
		return nil
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return nil
	}
	d, _ := v.(pyx.JsonObj)
	return d
}

// ssReadHighwater is settings_backup.read_highwater (nil = None).
func ssReadHighwater(c *SsCtx) pyx.JsonObj {
	raw := ssHealReadHighwaterRaw(c)
	if raw == nil {
		return nil
	}
	clean, _ := ssScrub(c, raw)
	return clean
}

// ssReadMeta is settings_backup.read_meta.
func ssReadMeta(c *SsCtx) pyx.JsonObj {
	text, err := ssReadText(filepath.Join(SsHealDir(c), "highwater.meta.json"))
	if err != nil {
		return pyx.JsonObj{}
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return pyx.JsonObj{}
	}
	if d, isObj := v.(pyx.JsonObj); isObj {
		return d
	}
	return pyx.JsonObj{}
}

// ssUpdateHighwater is settings_backup.update_highwater: true when written.
func ssUpdateHighwater(c *SsCtx, data pyx.JsonObj) bool {
	clean, stats := ssScrub(c, data)
	if len(clean) == 0 {
		return false
	}
	d := SsHealEnsureDir(c)
	if d == "" {
		return false
	}
	if existing := ssReadHighwater(c); existing != nil {
		grows := len(clean) > len(existing)
		superset := true
		for _, kv := range existing {
			if !SsObjHas(clean, kv.K) {
				superset = false
				break
			}
		}
		refreshes := superset && !SsPyEqual(clean, existing)
		if !grows && !refreshes {
			return false
		}
	}
	if !ssHealWriteSecure(filepath.Join(d, "highwater.json"), ssBackupDump(clean)) {
		return false
	}
	ssHealWriteSecure(filepath.Join(d, "highwater.meta.json"), ssBackupDump(ssBackupMeta(clean, stats, nil)))
	return true
}

// ssScrubFile is settings_backup._scrub_file: (items dropped, stats, done).
func ssScrubFile(c *SsCtx, p string) (int, *SsScrubber, bool) {
	text, err := ssReadText(p)
	if err != nil {
		return 0, nil, false
	}
	v, ok := ssJSONLoads(text)
	if !ok {
		return 0, nil, false
	}
	data, isObj := v.(pyx.JsonObj)
	if !isObj {
		return 0, nil, false
	}
	clean, stats := ssScrub(c, data)
	if SsPyEqual(clean, data) {
		return 0, stats, true // the chmod 0o600 is a no-op on Windows
	}
	if !ssHealWriteSecure(p, ssBackupDump(clean)) {
		return 0, nil, false
	}
	return len(stats.withheld) + stats.values, stats, true
}

// ssMigrateToSecretFree is settings_backup.migrate_to_secret_free.
func ssMigrateToSecretFree(c *SsCtx) {
	healDir := SsHealDir(c)
	if !platform.IsDirFollow(healDir) {
		return
	}
	targets := []string{filepath.Join(healDir, "highwater.json")}
	backups := filepath.Join(healDir, "backups")
	if platform.IsDirFollow(backups) {
		ents, _ := os.ReadDir(backups)
		var found []string
		for _, e := range ents {
			// Path.glob("settings.json*") matches case-insensitively on Windows.
			if strings.HasPrefix(strings.ToLower(e.Name()), "settings.json") {
				p := filepath.Join(backups, e.Name())
				if platform.IsFileFollow(p) {
					found = append(found, p)
				}
			}
		}
		sort.Slice(found, func(i, j int) bool { return strings.ToLower(found[i]) < strings.ToLower(found[j]) })
		targets = append(targets, found...)
	}
	changed := map[string]int{}
	var highStats *SsScrubber
	for _, p := range targets {
		if !platform.IsFileFollow(p) {
			continue
		}
		n, stats, done := ssScrubFile(c, p)
		if !done {
			continue
		}
		if filepath.Base(p) == "highwater.json" {
			highStats = stats
		}
		if n != 0 {
			rel, _ := filepath.Rel(healDir, p)
			changed[rel] = n
		}
	}
	meta := filepath.Join(healDir, "highwater.meta.json")
	if _, ok := changed["highwater.json"]; ok && highStats != nil {
		func() {
			text, err := ssReadText(filepath.Join(healDir, "highwater.json"))
			if err != nil {
				return
			}
			cv, ok := ssJSONLoads(text)
			if !ok {
				return
			}
			var old any = pyx.JsonObj{}
			if platform.IsFileFollow(meta) {
				mt, err := ssReadText(meta)
				if err != nil {
					return
				}
				if old, ok = ssJSONLoads(mt); !ok {
					return
				}
			}
			oo, isObj := old.(pyx.JsonObj)
			clean, isClean := cv.(pyx.JsonObj)
			if !isObj || !isClean {
				return // AttributeError / len() of a non-dict: caught there
			}
			ssHealWriteSecure(meta, ssBackupDump(ssBackupMeta(clean, highStats, pyx.PtQGet(oo, "timestamp", nil))))
		}()
	}
	if len(changed) > 0 {
		files := make([]string, 0, len(changed))
		total := 0
		for k, n := range changed {
			files = append(files, k)
			total += n
		}
		sort.Strings(files)
		SsHealLog(c, "migrate_secret_free", pyx.JsonObj{
			{K: "files", V: ssStrList(files)},
			{K: "items_dropped", V: json.Number(pyx.Itoa(total))},
		})
	}
}

// ---- the heal ------------------------------------------------------------------

// ssMachineWrittenKeys is measure._SETTINGS_MACHINE_WRITTEN_KEYS.
var ssMachineWrittenKeys = map[string]bool{
	"cleanupPeriodDays": true, "statusLine": true, "hooks": true, "compactInstructions": true,
	"mcpServers": true, "_disabledMcpServers": true, "env": true, "enabledPlugins": true,
}

func ssHasUserKeys(d pyx.JsonObj) bool {
	for _, kv := range d {
		if !ssMachineWrittenKeys[kv.K] {
			return true
		}
	}
	return false
}

// ssHealDisabled is settings_backup.heal_disabled.
func ssHealDisabled(c *SsCtx) bool {
	v, _ := c.Env.Getenv("TOKEN_OPTIMIZER_SETTINGS_HEAL")
	switch SsPyLower(pyx.StripSpace(v)) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// SsPyLower is str.lower() (hook_text.go).
func SsPyLower(s string) string { return pyx.HookLower(s) }

// ssMaybeSelfHealSettings is _maybe_self_heal_settings (its blanket except:
// SsHealAbort is recovered by the caller).
func ssMaybeSelfHealSettings(c *SsCtx) {
	healDir := SsHealEnsureDir(c)
	if healDir == "" {
		return
	}
	ssMigrateToSecretFree(c)
	if ssHealDisabled(c) {
		return
	}
	v, ok := SsReadSettingsChecked(c)
	data, isObj := v.(pyx.JsonObj)
	if !ok || !isObj {
		return
	}
	if ssHasUserKeys(data) {
		restored := ssHealReadRestoredKeys(c)
		for _, k := range ssSetSortedKeys(restored) {
			if !SsObjHas(data, k) {
				ssHealWriteTombstone(c, k)
			}
		}
		if ssUpdateHighwater(c, data) {
			kept := ssReadMeta(c)
			SsHealLog(c, "snapshot", pyx.JsonObj{
				{K: "key_count", V: pyx.PtQGet(kept, "key_count", nil)},
				{K: "key_set", V: pyx.PtQGet(kept, "key_set", nil)},
				{K: "withheld_keys", V: pyx.PtQGet(kept, "withheld_keys", nil)},
			})
		}
		ssHealWriteSecure(filepath.Join(healDir, "last_healthy.json"), pyx.JsonDumps(pyx.JsonObj{
			{K: "timestamp", V: pyx.PtPyNowISO(time.Now())},
			{K: "key_count", V: json.Number(pyx.Itoa(len(data)))},
		}, true, false)+"\n")
		return
	}
	// Wipe residue (only machine-written keys, or {}).
	highwater := ssReadHighwater(c)
	if len(highwater) == 0 {
		return
	}
	ssHHealRestore(c, healDir, data, highwater, ssHealReadTombstones(c))
}
