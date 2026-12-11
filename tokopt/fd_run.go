package main

// fd_run.go: what hooks/run.py decides before it starts a hook, ported with no
// "not sure, ask run.py" outcome (package B of PYTHON-REMOVAL-INVENTORY.md, in
// git history: `git show dc0a5264:docs/archive/native/<file>`).
//
// hook.go used to hand every case it could not judge exactly to `python run.py`
// (the "medium" plan). With no interpreter in the front door, each of those
// cases is decided here the way run.py decides it:
//
//   - a CLAUDE_CONFIG_DIR that needs `~` expansion, or whose path changes when
//     resolved (platform.ClaudeConfigDir, paths.go);
//   - JSON that Go's decoder and Python's differ on (BOM, NaN, ...): pyx.JsonLoads
//     is the Python rules, and every failure reads as run.py reads it;
//   - the consent backfill that rewrites config.json (fdConsent);
//   - a TOKEN_OPTIMIZER_RUNTIME other than "claude" (fdRuntimeWarn);
//   - the Cowork copy standing down for a desktop install (fdCoworkStandDown).
//
// Not reproduced, on purpose (diagnostics on stderr, never a hook contract):
// runtime_env.claude_home()'s "CLAUDE_CONFIG_DIR rejected" warning.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// fdStderr is where run.py's own stderr lines go (a variable for the tests).
var fdStderr io.Writer = os.Stderr

// fdSettingsPath is run.py's _claude_settings_path ("" = none). raised: a
// CLAUDE_CONFIG_DIR "~" or a home that cannot be found (run.py lets that
// error out; its callers fail open).
func fdSettingsPath() (path string, raised bool) {
	dir, err := platform.ClaudeConfigDir()
	if errors.Is(err, platform.ErrConfigDirUnexpandable) {
		return "", true
	}
	if dir == "" {
		home, ok := platform.UserHome()
		if !ok {
			return "", true // Path.home() raises
		}
		dir = filepath.Join(home, ".claude")
	}
	p := filepath.Join(dir, "settings.json")
	if !platform.IsFileFollow(p) || platform.IsSymlink(p) {
		return "", false
	}
	return p, false
}

// fdLoadJSON is json.loads(path.read_text(encoding="utf-8")): ok=false for any
// error (unreadable, over capBytes, invalid UTF-8, a BOM, bad JSON, nesting
// too deep), which every caller below treats as run.py's except clause does.
func fdLoadJSON(p string, capBytes int64) (any, bool) {
	f := platform.ReadJSONFile(p, platform.JsonFileOpts{MaxBytes: capBytes})
	return f.V, f.State == platform.JsonFileOK
}

const fdCfgMax = 4_000_000 // run.py's _CFG_MAX

// fdPluginDisabledByHost is run.py's _plugin_disabled_by_host (fail open).
func fdPluginDisabledByHost(pluginRoot string) bool {
	if pluginRoot == "" {
		return false
	}
	meta := filepath.Join(pluginRoot, ".claude-plugin")
	pj, mj := filepath.Join(meta, "plugin.json"), filepath.Join(meta, "marketplace.json")
	if !platform.IsFileFollow(pj) || !platform.IsFileFollow(mj) {
		return false
	}
	name := func(p string) (string, bool) {
		v, ok := fdLoadJSON(p, fdCfgMax)
		if !ok {
			return "", false
		}
		o, isObj := v.(pyx.JsonObj)
		if !isObj {
			return "", false // .get on a non-dict raises
		}
		n, present := pyx.JsonObjGet(o, "name")
		if !present {
			return "", true
		}
		s, isStr := n.(string)
		if !isStr {
			return "", false // .strip() on a non-str raises
		}
		return pyx.StripSpace(s), true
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
	so, ok := sv.(pyx.JsonObj)
	if !ok {
		return false
	}
	epv, present := pyx.JsonObjGet(so, "enabledPlugins")
	if !present {
		return false
	}
	ep, ok := epv.(pyx.JsonObj)
	if !ok {
		return false
	}
	v, present := pyx.JsonObjGet(ep, pn+"@"+mn)
	b, isBool := v.(bool)
	return present && isBool && !b
}

// fdCoworkStandDown is run.py's _cowork_copy_should_stand_down: the Cowork
// build on a desktop host that already has the standard plugin.
func fdCoworkStandDown(pluginRoot string) bool {
	switch strings.ToLower(pyx.StripSpace(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return false
	}
	if pyx.StripSpace(os.Getenv("CLAUDE_CODE_CONTAINER_ID")) != "" || pluginRoot == "" {
		return false
	}
	pj := filepath.Join(pluginRoot, ".claude-plugin", "plugin.json")
	if !platform.IsFileFollow(pj) {
		return false
	}
	if st, err := os.Stat(pj); err != nil || st.Size() > fdCfgMax {
		return false
	}
	pv, ok := fdLoadJSON(pj, fdCfgMax)
	if !ok {
		return false
	}
	po, ok := pv.(pyx.JsonObj)
	if !ok {
		return false
	}
	nv, _ := pyx.JsonObjGet(po, "name")
	name, isStr := nv.(string)
	if !isStr || pyx.StripSpace(name) != "token-optimizer-cowork" {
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
	so, ok := sv.(pyx.JsonObj)
	if !ok {
		return false
	}
	if ev, present := pyx.JsonObjGet(so, "enabledPlugins"); present {
		if ep, isObj := ev.(pyx.JsonObj); isObj {
			for _, kv := range ep {
				if b, isBool := kv.V.(bool); isBool && b && strings.SplitN(kv.K, "@", 2)[0] == "token-optimizer" {
					return true
				}
			}
		}
	}
	if hv, present := pyx.JsonObjGet(so, "hooks"); present && pyx.TruthyAny(hv) {
		// json.dumps(hooks).replace("\\\\", "/"): the marker survives Windows paths.
		text := strings.ReplaceAll(pyx.JsonDumps(hv, true, false), `\\`, "/")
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
			b.WriteString(`\x` + string(pyx.HexDigits[r>>4]) + string(pyx.HexDigits[r&0xf]))
		case r < 0x7f || unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			b.WriteString(`\x` + string(pyx.HexDigits[r>>4]) + string(pyx.HexDigits[r&0xf]))
		case r < 0x10000:
			b.WriteString(`\u`)
			for shift := 12; shift >= 0; shift -= 4 {
				b.WriteByte(pyx.HexDigits[(r>>uint(shift))&0xf])
			}
		default:
			b.WriteString(`\U`)
			for shift := 28; shift >= 0; shift -= 4 {
				b.WriteByte(pyx.HexDigits[(r>>uint(shift))&0xf])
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
	override := strings.ToLower(pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_RUNTIME")))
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
	snap, ok := platform.PtSnapshotDir()
	if !ok || snap == "" {
		return
	}
	p := filepath.Join(snap, fdConsentLogName)
	if os.MkdirAll(filepath.Dir(p), 0o777) != nil {
		return
	}
	_ = platform.PtAppendLog(p, []byte("[Token Optimizer] _check_consent unexpected error, failing open: "+why+"\n"),
		0o666, fdConsentLogCap) // rotated at the cap (pt_logrotate.go)
}

// fdPluginDataIdentity is plugin_env.resolve_claude_plugin_data_env: the
// CLAUDE_PLUGIN_DATA dir when installed_plugins.json declares it as this
// plugin's, else "". platform.ClaudeHome is runtime_env.claude_home().
func fdPluginDataIdentity(claudeHome string) string {
	envVal := os.Getenv("CLAUDE_PLUGIN_DATA")
	if envVal == "" {
		return ""
	}
	resolved := platform.ResolveLoose(envVal)
	base := filepath.Join(claudeHome, "plugins", "data")
	if !platform.IsSafeSubdir(resolved, base) {
		return ""
	}
	registry := filepath.Join(claudeHome, "plugins", "installed_plugins.json")
	if !platform.IsFileFollow(registry) {
		return ""
	}
	rv, ok := fdLoadJSON(registry, 1_048_576)
	if !ok {
		return ""
	}
	ro, ok := rv.(pyx.JsonObj)
	if !ok {
		return ""
	}
	plugins := pyx.JsonObj{}
	if pv, present := pyx.JsonObjGet(ro, "plugins"); present {
		po, isObj := pv.(pyx.JsonObj)
		if !isObj {
			return ""
		}
		plugins = po
	}
	for _, kv := range plugins {
		if !strings.HasPrefix(kv.K, "token-optimizer@") {
			continue
		}
		mkt := kv.K[len("token-optimizer@"):]
		if !platform.SafeMarketplaceName().MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if platform.IsSafeSubdir(cand, base) && platform.SamePath(platform.ResolveLoose(cand), resolved) {
			return resolved
		}
	}
	return ""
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
	home, ok := platform.UserHome()
	if !ok {
		fdConsentDiag("no home directory")
		return true
	}
	configPath := ""
	if pd := os.Getenv("CLAUDE_PLUGIN_DATA"); pd != "" {
		if !strings.HasPrefix(platform.ResolveLoose(pd), home) {
			return true // outside home: skip (fail open)
		}
		// Python imports plugin_env from the plugin tree; here the resolver is
		// always present, so a foreign value always falls to the legacy chain.
		if ch, ok := platform.ClaudeHome(); ok {
			if id := fdPluginDataIdentity(ch); id != "" {
				configPath = filepath.Join(id, "config", "config.json")
			}
		}
	}
	if configPath == "" {
		dir, err := platform.ClaudeConfigDir()
		if errors.Is(err, platform.ErrConfigDirUnexpandable) {
			fdConsentDiag("CLAUDE_CONFIG_DIR could not be expanded")
			return true
		}
		if dir != "" {
			configPath = filepath.Join(dir, "token-optimizer", "config.json")
		} else {
			configPath = filepath.Join(home, ".claude", "token-optimizer", "config.json")
		}
	}
	if !platform.IsFileFollow(configPath) && !platform.IsDirFollow(configPath) {
		return true // missing
	}
	if platform.IsSymlink(configPath) {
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
	v, err := pyx.JsonLoads(string(data))
	if err != nil {
		return true // JSONDecodeError (and anything deeper) fails open
	}
	cfg, isObj := v.(pyx.JsonObj)
	if !isObj {
		fdConsentDiag("config.json is not an object")
		return true
	}
	ent, hasEnt := pyx.JsonObjGet(cfg, "enterprise_consent_shown")
	if hasEnt && pyx.TruthyAny(ent) {
		return true
	}
	v5, hasV5 := pyx.JsonObjGet(cfg, "v5_welcome_shown")
	if hasV5 && pyx.TruthyAny(v5) && !hasEnt {
		// Backfill: existing users who saw the v5 welcome consented implicitly.
		cfg = quality.JsonObjSet(cfg, "enterprise_consent_shown", true)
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
func fdWriteConsentBackfill(configPath string, cfg pyx.JsonObj) {
	_ = platform.WriteStringAtomic(configPath, strings.ReplaceAll(quality.JsonDumpsIndent(cfg, true), "\n", "\r\n"), 0o600)
}
