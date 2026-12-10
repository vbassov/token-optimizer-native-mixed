package main

// fd_run.go: what hooks/run.py decides before it starts a hook, ported with no
// "not sure, ask run.py" outcome (package B of native/PYTHON-REMOVAL-INVENTORY.md).
//
// hook.go used to hand every case it could not judge exactly to `python run.py`
// (the "medium" plan). With no interpreter in the front door, each of those
// cases is decided here the way run.py decides it:
//
//   - a CLAUDE_CONFIG_DIR that needs `~` expansion, or whose path changes when
//     resolved (fdClaudeConfigDir, fdResolve);
//   - JSON that Go's decoder and Python's differ on (BOM, NaN, ...): pyJSONLoads
//     is the Python rules, and every failure reads as run.py reads it;
//   - the consent backfill that rewrites config.json (fdConsent);
//   - a TOKEN_OPTIMIZER_RUNTIME other than "claude" (fdRuntimeWarn);
//   - the Cowork copy standing down for a desktop install (fdCoworkStandDown).
//
// Not reproduced, on purpose (diagnostics on stderr, never a hook contract):
// runtime_env.claude_home()'s "CLAUDE_CONFIG_DIR rejected" warning.

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

// fdStderr is where run.py's own stderr lines go (a variable for the tests).
var fdStderr io.Writer = os.Stderr

// fdHome is Path.home() (USERPROFILE on Windows).
func fdHome() (string, bool) {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return "", false
	}
	return filepath.Clean(h), true // pathlib normalizes separators and a trailing one
}

// fdResolve is Path.resolve(strict=False).
func fdResolve(p string) string { return resolveLoose(p) }

// fdExpandUser is Path(raw).expanduser() on Windows (ntpath.expanduser plus
// pathlib's RuntimeError for an unresolvable "~"): ok=false is that error.
func fdExpandUser(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "~") {
		return raw, true
	}
	// pathlib expands only the first path component.
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 || !strings.HasPrefix(parts[0], "~") || filepath.IsAbs(raw) {
		return raw, true
	}
	first := parts[0]
	userhome := os.Getenv("USERPROFILE")
	if userhome == "" {
		hp := os.Getenv("HOMEPATH")
		if hp == "" {
			return "", false
		}
		userhome = filepath.Join(os.Getenv("HOMEDRIVE"), hp)
	}
	if len(first) > 1 { // ~user
		target := first[1:]
		if target != os.Getenv("USERNAME") {
			if os.Getenv("USERNAME") != filepath.Base(userhome) {
				return "", false
			}
			userhome = filepath.Join(filepath.Dir(userhome), target)
		}
	}
	rest := parts[1:]
	return filepath.Join(append([]string{userhome}, rest...)...), true
}

// fdClaudeConfigDir is the CLAUDE_CONFIG_DIR rule of run.py and
// runtime_env.claude_home(): the resolved dir when the override is an
// absolute, existing, non-symlink directory, "" when unset or rejected.
// raised reports expanduser()'s RuntimeError: claude_home() rejects the value,
// run.py's own readers let the error out.
func fdClaudeConfigDir() (dir string, raised bool) {
	raw := pyStrip(os.Getenv("CLAUDE_CONFIG_DIR"))
	if raw == "" {
		return "", false
	}
	cand, ok := fdExpandUser(raw)
	if !ok {
		return "", true
	}
	if !filepath.IsAbs(cand) || !isDirFollow(cand) || isSymlink(cand) {
		return "", false
	}
	return fdResolve(cand), false
}

// fdSettingsPath is run.py's _claude_settings_path ("" = none).
func fdSettingsPath() (path string, raised bool) {
	dir, raised := fdClaudeConfigDir()
	if raised {
		return "", true
	}
	if dir == "" {
		home, ok := fdHome()
		if !ok {
			return "", true // Path.home() raises
		}
		dir = filepath.Join(home, ".claude")
	}
	p := filepath.Join(dir, "settings.json")
	if !isFileFollow(p) || isSymlink(p) {
		return "", false
	}
	return p, false
}

// fdLoadJSON is json.loads(path.read_text(encoding="utf-8")): ok=false for any
// error (unreadable, over capBytes, invalid UTF-8, a BOM, bad JSON, nesting
// too deep), which every caller below treats as run.py's except clause does.
func fdLoadJSON(p string, capBytes int64) (any, bool) {
	st, err := os.Stat(p)
	if err != nil || st.Size() > capBytes {
		return nil, false
	}
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return nil, false
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		return nil, false
	}
	return v, true
}

const fdCfgMax = 4_000_000 // run.py's _CFG_MAX

// fdPluginDisabledByHost is run.py's _plugin_disabled_by_host (fail open).
func fdPluginDisabledByHost(pluginRoot string) bool {
	if pluginRoot == "" {
		return false
	}
	meta := filepath.Join(pluginRoot, ".claude-plugin")
	pj, mj := filepath.Join(meta, "plugin.json"), filepath.Join(meta, "marketplace.json")
	if !isFileFollow(pj) || !isFileFollow(mj) {
		return false
	}
	name := func(p string) (string, bool) {
		v, ok := fdLoadJSON(p, fdCfgMax)
		if !ok {
			return "", false
		}
		o, isObj := v.(pyObj)
		if !isObj {
			return "", false // .get on a non-dict raises
		}
		n, present := pyObjGet(o, "name")
		if !present {
			return "", true
		}
		s, isStr := n.(string)
		if !isStr {
			return "", false // .strip() on a non-str raises
		}
		return pyStrip(s), true
	}
	// The size caps are checked for both files before either is parsed.
	for _, p := range []string{pj, mj} {
		if st, err := os.Stat(p); err != nil || st.Size() > fdCfgMax {
			return false
		}
	}
	pn, ok1 := name(pj)
	mn, ok2 := name(mj)
	if !ok1 || !ok2 || pn == "" || mn == "" {
		return false
	}
	settingsPath, raised := fdSettingsPath()
	if raised || settingsPath == "" {
		return false
	}
	sv, ok := fdLoadJSON(settingsPath, fdCfgMax)
	if !ok {
		return false
	}
	so, ok := sv.(pyObj)
	if !ok {
		return false
	}
	epv, present := pyObjGet(so, "enabledPlugins")
	if !present {
		return false
	}
	ep, ok := epv.(pyObj)
	if !ok {
		return false
	}
	v, present := pyObjGet(ep, pn+"@"+mn)
	b, isBool := v.(bool)
	return present && isBool && !b
}

// fdCoworkStandDown is run.py's _cowork_copy_should_stand_down: the Cowork
// build on a desktop host that already has the standard plugin.
func fdCoworkStandDown(pluginRoot string) bool {
	switch strings.ToLower(pyStrip(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return false
	}
	if pyStrip(os.Getenv("CLAUDE_CODE_CONTAINER_ID")) != "" || pluginRoot == "" {
		return false
	}
	pj := filepath.Join(pluginRoot, ".claude-plugin", "plugin.json")
	if !isFileFollow(pj) {
		return false
	}
	if st, err := os.Stat(pj); err != nil || st.Size() > fdCfgMax {
		return false
	}
	pv, ok := fdLoadJSON(pj, fdCfgMax)
	if !ok {
		return false
	}
	po, ok := pv.(pyObj)
	if !ok {
		return false
	}
	nv, _ := pyObjGet(po, "name")
	name, isStr := nv.(string)
	if !isStr || pyStrip(name) != "token-optimizer-cowork" {
		return false
	}
	settingsPath, raised := fdSettingsPath()
	if raised || settingsPath == "" {
		return false
	}
	sv, ok := fdLoadJSON(settingsPath, fdCfgMax)
	if !ok {
		return false
	}
	so, ok := sv.(pyObj)
	if !ok {
		return false
	}
	if ev, present := pyObjGet(so, "enabledPlugins"); present {
		if ep, isObj := ev.(pyObj); isObj {
			for _, kv := range ep {
				if b, isBool := kv.v.(bool); isBool && b && strings.SplitN(kv.k, "@", 2)[0] == "token-optimizer" {
					return true
				}
			}
		}
	}
	if hv, present := pyObjGet(so, "hooks"); present && pyTruthyAny(hv) {
		// json.dumps(hooks).replace("\\\\", "/"): the marker survives Windows paths.
		text := strings.ReplaceAll(pyDumps(hv, true, false), `\\`, "/")
		if strings.Contains(text, "skills/token-optimizer/scripts/") {
			return true
		}
	}
	return false
}

// fdPyRepr is repr(s) for any str (Python's isprintable() is unicode.IsPrint:
// letters, marks, numbers, punctuation, symbols and the ASCII space).
func fdPyRepr(s string) string {
	q := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for _, r := range s {
		switch {
		case r == q || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			b.WriteString(`\x` + string(hexDigits[r>>4]) + string(hexDigits[r&0xf]))
		case r < 0x7f || unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			b.WriteString(`\x` + string(hexDigits[r>>4]) + string(hexDigits[r&0xf]))
		case r < 0x10000:
			b.WriteString(`\u`)
			for shift := 12; shift >= 0; shift -= 4 {
				b.WriteByte(hexDigits[(r>>uint(shift))&0xf])
			}
		default:
			b.WriteString(`\U`)
			for shift := 28; shift >= 0; shift -= 4 {
				b.WriteByte(hexDigits[(r>>uint(shift))&0xf])
			}
		}
	}
	b.WriteRune(q)
	return b.String()
}

// fdRuntimeWarn is runtime_env.detect_runtime() as run.py calls it: any
// TOKEN_OPTIMIZER_RUNTIME other than "" or "claude" is reported once on stderr
// and ignored (the child always gets "claude").
func fdRuntimeWarn() {
	override := strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_RUNTIME")))
	if override == "" || override == "claude" {
		return
	}
	shown := override
	if r := []rune(shown); len(r) > 40 {
		shown = string(r[:40])
	}
	_, _ = io.WriteString(fdStderr, "[Token Optimizer] ignoring TOKEN_OPTIMIZER_RUNTIME="+fdPyRepr(shown)+
		": accepted values are claude; this build supports Claude Code only.\r\n") // Python's text-mode stderr
}

// ---- consent ------------------------------------------------------------------

const fdConsentLogName = "consent_diagnostics.log"
const fdConsentLogCap = 256 * 1024

// fdConsentDiag is _consent_log_diagnostics for an unexpected error (best
// effort; the file lives in the snapshot dir, capped like run.py's).
func fdConsentDiag(why string) {
	snap, ok := ptSnapshotDir()
	if !ok || snap == "" {
		return
	}
	p := filepath.Join(snap, fdConsentLogName)
	if os.MkdirAll(filepath.Dir(p), 0o777) != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
	if err != nil {
		return
	}
	_, _ = f.WriteString("[Token Optimizer] _check_consent unexpected error, failing open: " + why + "\n")
	_ = f.Close()
	if st, err := os.Stat(p); err == nil && st.Size() > fdConsentLogCap {
		if data, err := os.ReadFile(p); err == nil {
			_ = os.WriteFile(p, data[len(data)-fdConsentLogCap:], 0o666)
		}
	}
}

// fdPluginDataIdentity is plugin_env.resolve_claude_plugin_data_env: the
// CLAUDE_PLUGIN_DATA dir when installed_plugins.json declares it as this
// plugin's, else "". claudeHome is runtime_env.claude_home().
func fdPluginDataIdentity(claudeHome string) string {
	envVal := os.Getenv("CLAUDE_PLUGIN_DATA")
	if envVal == "" {
		return ""
	}
	resolved := fdResolve(envVal)
	base := filepath.Join(claudeHome, "plugins", "data")
	if !isSafeSubdir(resolved, base) {
		return ""
	}
	registry := filepath.Join(claudeHome, "plugins", "installed_plugins.json")
	if !isFileFollow(registry) {
		return ""
	}
	rv, ok := fdLoadJSON(registry, 1_048_576)
	if !ok {
		return ""
	}
	ro, ok := rv.(pyObj)
	if !ok {
		return ""
	}
	plugins := pyObj{}
	if pv, present := pyObjGet(ro, "plugins"); present {
		po, isObj := pv.(pyObj)
		if !isObj {
			return ""
		}
		plugins = po
	}
	for _, kv := range plugins {
		if !strings.HasPrefix(kv.k, "token-optimizer@") {
			continue
		}
		mkt := kv.k[len("token-optimizer@"):]
		if !safeMarketplaceName().MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if isSafeSubdir(cand, base) && samePath(fdResolve(cand), resolved) {
			return resolved
		}
	}
	return ""
}

// fdClaudeHome is runtime_env.claude_home(): the override when usable, else
// ~/.claude.
func fdClaudeHome(home string) string {
	if dir, _ := fdClaudeConfigDir(); dir != "" {
		return dir
	}
	return filepath.Join(home, ".claude")
}

// fdConsent is run.py's _check_consent: false only for an explicit opt-out.
// It also performs the backfill run.py does: a v5 welcome without the
// enterprise flag writes enterprise_consent_shown=true into config.json.
func fdConsent() (allowed bool) {
	defer func() {
		if r := recover(); r != nil {
			fdConsentDiag("panic")
			allowed = true
		}
	}()
	home, ok := fdHome()
	if !ok {
		fdConsentDiag("no home directory")
		return true
	}
	configPath := ""
	if pd := os.Getenv("CLAUDE_PLUGIN_DATA"); pd != "" {
		if !strings.HasPrefix(fdResolve(pd), home) {
			return true // outside home: skip (fail open)
		}
		// Python imports plugin_env from the plugin tree; here the resolver is
		// always present, so a foreign value always falls to the legacy chain.
		if id := fdPluginDataIdentity(fdClaudeHome(home)); id != "" {
			configPath = filepath.Join(id, "config", "config.json")
		}
	}
	if configPath == "" {
		dir, raised := fdClaudeConfigDir()
		if raised {
			fdConsentDiag("CLAUDE_CONFIG_DIR could not be expanded")
			return true
		}
		if dir != "" {
			configPath = filepath.Join(dir, "token-optimizer", "config.json")
		} else {
			configPath = filepath.Join(home, ".claude", "token-optimizer", "config.json")
		}
	}
	if !isFileFollow(configPath) && !isDirFollow(configPath) {
		return true // missing
	}
	if isSymlink(configPath) {
		return true
	}
	st, err := os.Stat(configPath)
	if err != nil || !st.Mode().IsRegular() {
		return true // open() raises OSError
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return true
	}
	if !utf8.Valid(data) {
		fdConsentDiag("config.json is not UTF-8")
		return true
	}
	v, err := pyJSONLoads(string(data))
	if err != nil {
		return true // JSONDecodeError (and anything deeper) fails open
	}
	cfg, isObj := v.(pyObj)
	if !isObj {
		fdConsentDiag("config.json is not an object")
		return true
	}
	ent, hasEnt := pyObjGet(cfg, "enterprise_consent_shown")
	if hasEnt && pyTruthyAny(ent) {
		return true
	}
	v5, hasV5 := pyObjGet(cfg, "v5_welcome_shown")
	if hasV5 && pyTruthyAny(v5) && !hasEnt {
		// Backfill: existing users who saw the v5 welcome consented implicitly.
		cfg = pyObjSet(cfg, "enterprise_consent_shown", true)
		fdWriteConsentBackfill(configPath, cfg)
		return true
	}
	if !hasEnt && !hasV5 {
		return true // flags absent: the SessionStart race window, not an opt-out
	}
	return false
}

// fdWriteConsentBackfill is run.py's atomic json.dump(config, indent=2) +
// os.replace (text mode on Windows: CRLF, no trailing newline). Never fails.
func fdWriteConsentBackfill(configPath string, cfg pyObj) {
	dir := filepath.Dir(configPath)
	tmp, err := os.CreateTemp(dir, "tmp*.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(pyDumpsIndent(cfg, true), "\n", "\r\n"))
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Rename(name, configPath) != nil {
		_ = os.Remove(name)
	}
}
