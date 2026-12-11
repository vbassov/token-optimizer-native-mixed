package settings

// ss_hheal_restore.go: the restore branch of the settings.json self-heal
// (lifecycle._maybe_self_heal_settings 4669-4757, _settings_resolve_restore_value
// 4569, _settings_validate_value 4512, _settings_reconstruct_extra_known_marketplaces
// 4373, _settings_reconstruct_enabled_plugins 4466,
// _settings_scan_transcripts_for_plugin_evidence 4403 with measure's bound
// defaults (days=14, deadline 3.0 s), _settings_write_atomic_silent 4353,
// sessions._find_all_jsonl_files) and settings_backup.py (backup_scrubbed,
// restore_notice, announce_restore).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssHHealAbsent is sorted(set(highwater) - set(data) - tombstones).
func ssHHealAbsent(highwater, data pyx.JsonObj, tombstones map[string]bool) []string {
	var out []string
	for _, kv := range highwater {
		if !SsObjHas(data, kv.K) && !tombstones[kv.K] {
			out = append(out, kv.K)
		}
	}
	sort.Strings(out)
	return out
}

// ssHHealBackupScrubbed is settings_backup.backup_scrubbed(facade, dest_dir)
// ("" = None).
func ssHHealBackupScrubbed(c *SsCtx, destDir string) string {
	p := SsSettingsPath(c)
	if !platform.IsFileFollow(p) {
		return ""
	}
	text, err := ssReadText(p)
	if err != nil {
		return "" // OSError / UnicodeDecodeError (a ValueError)
	}
	live, ok := ssJSONLoads(text)
	if !ok {
		return ""
	}
	dest := filepath.Join(destDir, "settings.json")
	for i := 1; quality.PtQExists(dest); i++ {
		dest = filepath.Join(destDir, "settings.json-"+strconv.Itoa(i))
	}
	clean, _ := ssScrub(c, live)
	if !ssHealWriteSecure(dest, ssBackupDump(clean)) {
		return ""
	}
	return dest
}

// ssHHealLoadPluginFile reads CLAUDE_DIR/plugins/<name> as a JSON object
// (nil: not a file, unreadable, undecodable or not an object; every one ends
// in None for the restore).
func ssHHealLoadPluginFile(c *SsCtx, name string) pyx.JsonObj {
	p := filepath.Join(c.Env.ClaudeDir, "plugins", name)
	if !platform.IsFileFollow(p) {
		return nil
	}
	text, err := ssReadText(p)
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

// ssHHealExtraKnownMarketplaces is _settings_reconstruct_extra_known_marketplaces().
func ssHHealExtraKnownMarketplaces(c *SsCtx) pyx.JsonObj {
	data := ssHHealLoadPluginFile(c, "known_marketplaces.json")
	result := pyx.JsonObj{}
	for _, kv := range data {
		entry, isObj := kv.V.(pyx.JsonObj)
		if !isObj {
			continue
		}
		source, isObj := pyx.PtQGet(entry, "source", nil).(pyx.JsonObj)
		if !isObj {
			continue
		}
		if _, isStr := pyx.PtQGet(source, "source", nil).(string); isStr {
			result = quality.JsonObjSet(result, kv.K, pyx.JsonObj{{K: "source", V: source}})
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// ssHHealFindJSONL is sessions._find_all_jsonl_files(days): transcript paths,
// newest first (ok=false: Path.iterdir raised).
func ssHHealFindJSONL(c *SsCtx, days int) ([]string, bool) {
	base := filepath.Join(c.Env.ClaudeDir, "projects")
	if !quality.PtQExists(base) {
		return nil, true
	}
	projects, err := os.ReadDir(base)
	if err != nil {
		return nil, false
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	type file struct {
		path  string
		mtime time.Time
	}
	var out []file
	for _, pe := range projects {
		pdir := filepath.Join(base, pe.Name())
		if !platform.IsDirFollow(pdir) {
			continue
		}
		children, err := os.ReadDir(pdir)
		if err != nil {
			continue
		}
		for _, ch := range children {
			if !strings.HasSuffix(strings.ToLower(ch.Name()), ".jsonl") {
				continue
			}
			jf := filepath.Join(pdir, ch.Name())
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if !st.ModTime().Before(cutoff) {
				out = append(out, file{jf, st.ModTime()})
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].mtime.After(out[j].mtime) })
	paths := make([]string, len(out))
	for i, f := range out {
		paths[i] = f.path
	}
	return paths, true
}

// ssHHealIsWordAt is re's \w for the rune at s[i:] (Python str semantics).
func ssHHealIsWordAt(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	r, n := utf8.DecodeRuneInString(s[i:])
	if r >= 0x80 && pyx.HookTextUnsure(s[i:i+n]) {
		pyx.PtQFail("evidence_scan_unicode")
	}
	return r == '_' || unicode.IsLetter(r) || unicode.IsNumber(r)
}

// ssHHealEvidenceMatch tries the alternation (names, in order) at s[j:]
// followed by sep and one \w character: the matched name and the end.
func ssHHealEvidenceMatch(s string, j int, names []string, sep byte) (string, int, bool) {
	for _, n := range names {
		k := j + len(n)
		if strings.HasPrefix(s[j:], n) && k < len(s) && s[k] == sep && ssHHealIsWordAt(s, k+1) {
			_, w := utf8.DecodeRuneInString(s[k+1:])
			return n, k + 1 + w, true
		}
	}
	return "", 0, false
}

// ssHHealScanEvidence is _settings_scan_transcripts_for_plugin_evidence(14, 3.0):
// mcp_re `mcp__plugin_(names)_\w` and skill_re `"skill"\s*:\s*"(names):\w`
// over each transcript (finditer), names longest first (a stable sort).
func ssHHealScanEvidence(c *SsCtx) map[string]bool {
	evidence := map[string]bool{}
	data := ssHHealLoadPluginFile(c, "installed_plugins.json")
	if data == nil {
		return evidence
	}
	plugins, isObj := pyx.PtQGet(data, "plugins", pyx.JsonObj{}).(pyx.JsonObj)
	if !isObj {
		return evidence
	}
	nameKeys := map[string][]string{}
	var names []string
	for _, kv := range plugins {
		at := strings.Index(kv.K, "@")
		if at < 0 {
			continue
		}
		n := kv.K[:at]
		if _, seen := nameKeys[n]; !seen {
			names = append(names, n)
		}
		nameKeys[n] = append(nameKeys[n], kv.K)
	}
	if len(names) == 0 {
		return evidence
	}
	sort.SliceStable(names, func(i, j int) bool {
		return utf8.RuneCountInString(names[i]) > utf8.RuneCountInString(names[j])
	})
	add := func(n string) {
		for _, k := range nameKeys[n] {
			evidence[k] = true
		}
	}
	start := time.Now()
	files, ok := ssHHealFindJSONL(c, 14)
	if !ok {
		return map[string]bool{}
	}
	for _, jf := range files {
		if time.Since(start) > 3*time.Second {
			break
		}
		b, err := os.ReadFile(jf)
		if err != nil {
			continue
		}
		content := strings.ToValidUTF8(string(b), "") // errors="ignore"
		const mcp = "mcp__plugin_"
		for pos := 0; ; {
			i := strings.Index(content[pos:], mcp)
			if i < 0 {
				break
			}
			i += pos
			if n, end, ok := ssHHealEvidenceMatch(content, i+len(mcp), names, '_'); ok {
				add(n)
				pos = end
			} else {
				pos = i + 1
			}
		}
		const skill = `"skill"`
		for pos := 0; ; {
			i := strings.Index(content[pos:], skill)
			if i < 0 {
				break
			}
			i += pos
			pos = i + 1
			j := i + len(skill)
			skipWS := func() {
				for j < len(content) {
					r, w := utf8.DecodeRuneInString(content[j:])
					if !pyx.IsPySpace(r) {
						return
					}
					j += w
				}
			}
			skipWS()
			if j >= len(content) || content[j] != ':' {
				continue
			}
			j++
			skipWS()
			if j >= len(content) || content[j] != '"' {
				continue
			}
			if n, end, ok := ssHHealEvidenceMatch(content, j+1, names, ':'); ok {
				add(n)
				pos = end
			}
		}
	}
	return evidence
}

// ssHHealEnabledPlugins is _settings_reconstruct_enabled_plugins().
func ssHHealEnabledPlugins(c *SsCtx) pyx.JsonObj {
	data := ssHHealLoadPluginFile(c, "installed_plugins.json")
	if data == nil {
		return nil
	}
	plugins, isObj := pyx.PtQGet(data, "plugins", pyx.JsonObj{}).(pyx.JsonObj)
	if !isObj {
		return nil
	}
	user := map[string]bool{}
	for _, kv := range plugins {
		records, isList := kv.V.([]any)
		if !isList {
			continue
		}
		for _, r := range records {
			rec, isObj := r.(pyx.JsonObj)
			if s, isStr := pyx.PtQGet(rec, "scope", nil).(string); isObj && isStr && s == "user" {
				user[kv.K] = true
				break
			}
		}
	}
	evidence := ssHHealScanEvidence(c)
	enabled := pyx.JsonObj{}
	for _, k := range ssSetSortedKeys(user) { // Python: a set intersection (hash order)
		if evidence[k] {
			enabled = append(enabled, pyx.JsonKV{K: k, V: true})
		}
	}
	if len(enabled) == 0 {
		return nil
	}
	return enabled
}

// ssHHealValidateValue is _settings_validate_value(key, value).
func ssHHealValidateValue(key string, value any) bool {
	switch key {
	case "extraKnownMarketplaces":
		d, isObj := value.(pyx.JsonObj)
		if !isObj {
			return false
		}
		for _, kv := range d {
			entry, isObj := kv.V.(pyx.JsonObj)
			if !isObj {
				return false
			}
			source, isObj := pyx.PtQGet(entry, "source", nil).(pyx.JsonObj)
			if !isObj {
				return false
			}
			if _, isStr := pyx.PtQGet(source, "source", nil).(string); !isStr {
				return false
			}
		}
		return true
	case "enabledPlugins":
		d, isObj := value.(pyx.JsonObj)
		if !isObj {
			return false
		}
		for _, kv := range d {
			if _, isBool := kv.V.(bool); !isBool {
				return false
			}
		}
		return true
	case "env":
		d, isObj := value.(pyx.JsonObj)
		if !isObj {
			return false
		}
		for _, kv := range d {
			if _, isStr := kv.V.(string); !isStr {
				return false
			}
		}
		return true
	case "cleanupPeriodDays":
		switch v := value.(type) {
		case bool:
			return v // True > 0
		case json.Number:
			if !pyx.NumberIsInt(v) {
				return false
			}
			r := pyx.IntRepr(v)
			return r != "0" && !strings.HasPrefix(r, "-")
		}
		return false
	case "statusLine":
		d, isObj := value.(pyx.JsonObj)
		if !isObj {
			return false
		}
		_, isStr := pyx.PtQGet(d, "command", nil).(string)
		return isStr
	case "compactInstructions":
		_, isStr := value.(string)
		return isStr
	case "hooks", "mcpServers":
		_, isObj := value.(pyx.JsonObj)
		return isObj
	}
	return true // json.dumps of a decoded JSON value never fails
}

// ssHHealResolveRestoreValue is _settings_resolve_restore_value(key,
// highwater): (value, source); nil is (None, None).
func ssHHealResolveRestoreValue(c *SsCtx, key string, highwater pyx.JsonObj) (any, string) {
	var rebuilt pyx.JsonObj
	switch key {
	case "extraKnownMarketplaces":
		rebuilt = ssHHealExtraKnownMarketplaces(c)
	case "enabledPlugins":
		rebuilt = ssHHealEnabledPlugins(c)
	default:
		v, in := pyx.JsonObjGet(highwater, key)
		if in && ssHHealValidateValue(key, v) {
			return v, "snapshot"
		}
		return nil, ""
	}
	if rebuilt != nil && ssHHealValidateValue(key, rebuilt) {
		return rebuilt, "authoritative"
	}
	return nil, ""
}

// ssHHealIterKeys is iterating `meta.get(field) or []`: ok=false where
// Python raises TypeError (a truthy value that is not iterable).
func ssHHealIterKeys(v any) ([]any, bool) {
	if !pyx.PtQTruthy(v) {
		return nil, true
	}
	switch x := v.(type) {
	case []any:
		return x, true
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, true
	case pyx.JsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out, true
	}
	return nil, false
}

// SsHHealRestoreNotice is settings_backup.restore_notice(restored, meta):
// ok=false where Python raises (the heal then ends silently).
func SsHHealRestoreNotice(restored []string, meta pyx.JsonObj) (string, bool) {
	keys := append([]string{}, restored...)
	sort.Strings(keys)
	in := map[string]bool{}
	for _, k := range keys {
		in[k] = true
	}
	shown := strings.Join(keys[:min(6, len(keys))], ", ")
	if len(keys) > 6 {
		shown += " +" + pyx.Itoa(len(keys)-6) + " more"
	}
	what := "nothing"
	if len(keys) > 0 {
		what = "its backup (" + shown + ")"
	}
	line := "Token Optimizer restored " + what + " after settings.json was reset"
	wv, ok := ssHHealIterKeys(pyx.PtQGet(meta, "withheld_keys", nil))
	if !ok {
		return "", false
	}
	var withheld []string
	for _, k := range wv {
		s, isStr := k.(string)
		if !isStr {
			return "", false // ", ".join of a non-str
		}
		if !in[s] {
			withheld = append(withheld, s)
		}
	}
	if len(withheld) > 0 {
		verb := "were"
		if len(withheld) == 1 {
			verb = "was"
		}
		line += ". " + strings.Join(withheld, ", ") + " " + verb + " not restored: Token Optimizer never stores secrets"
	}
	iv, ok := ssHHealIterKeys(pyx.PtQGet(meta, "scrubbed_in", nil))
	if !ok {
		return "", false
	}
	var inner []string
	for _, k := range iv {
		if s, isStr := k.(string); isStr && in[s] {
			inner = append(inner, s)
		}
	}
	if len(inner) > 0 {
		line += ". Secret values inside " + strings.Join(inner, ", ") + " were left out"
	}
	return line, true
}

// ssHHealRestore is the wipe-residue restore of _maybe_self_heal_settings,
// from the absent-key computation on (highwater is non-empty).
func ssHHealRestore(c *SsCtx, healDir string, data, highwater pyx.JsonObj, tombstones map[string]bool) {
	absent := ssHHealAbsent(highwater, data, tombstones)
	if len(absent) == 0 {
		return
	}
	backup := ssHHealBackupScrubbed(c, filepath.Join(healDir, "backups"))
	if backup == "" {
		SsHealLog(c, "restore_aborted", pyx.JsonObj{{K: "reason", V: "backup_failed"}, {K: "attempted_keys", V: ssStrList(absent)}})
		return
	}
	if fv, ok := SsReadSettingsChecked(c); ok {
		if fresh, isObj := fv.(pyx.JsonObj); isObj {
			data = fresh
			absent = ssHHealAbsent(highwater, data, tombstones)
			if len(absent) == 0 {
				return
			}
		}
	}
	merged := SsObjCopy(data)
	var restored []string
	sources := pyx.JsonObj{}
	for _, key := range absent {
		v, source := ssHHealResolveRestoreValue(c, key, highwater)
		if v == nil {
			continue
		}
		merged = quality.JsonObjSet(merged, key, v)
		restored = append(restored, key)
		sources = quality.JsonObjSet(sources, key, source)
	}
	if len(restored) == 0 {
		return
	}
	// _settings_write_atomic_silent: the guard's stderr goes to devnull.
	saved := c.Err.String()
	wrote := SsWriteSettingsAtomic(c, merged)
	c.Err.Reset()
	c.Err.WriteString(saved)
	if !wrote {
		return
	}
	notice, ok := SsHHealRestoreNotice(restored, ssReadMeta(c))
	if !ok {
		return
	}
	SsHealLog(c, "restore", pyx.JsonObj{
		{K: "restored_keys", V: ssStrList(restored)},
		{K: "sources", V: sources},
		{K: "from_snapshot", V: filepath.Join(healDir, "highwater.json")},
		{K: "backup_path", V: backup},
		{K: "live_key_count", V: json.Number(pyx.Itoa(len(data)))},
		{K: "healed_key_count", V: json.Number(pyx.Itoa(len(merged)))},
		{K: "notice", V: notice},
	})
	c.Warn("  " + notice + ". Turn this off with TOKEN_OPTIMIZER_SETTINGS_HEAL=0.\n")
}
