package quality

// pt_quality_window.go: the context-window and compact-window resolution the
// quality scorer of the due quality tick runs, ported from
// skills/token-optimizer/scripts/_measure/audit.py:
// detect_context_window, _context_window_for_model_str, _claude_model_window,
// _configured_model_string, _plain_46_family, _promote_plain_46_window,
// _host_parse_int, _parse_compact_window_value, _clamp_compact_window,
// _canonical_compact_model_id, _model_settings_window, _compact_window_env,
// _resolve_compact_window, _interpolate_curve, _estimate_quality_with_curve,
// _degradation_band, score_to_grade; pricing._strip_provider_prefixes;
// lifecycle._resolve_feature_env / _settings_env_value / _load_settings_file /
// _read_settings_json; quality_archive._int_env / _scaled_tool_call_thresholds
// / _tool_call_warn_thresholds. Read-only: environment variables and JSON
// files, never a write. measure._cli_context_size is None in a hook run.
//
// Model strings and settings keys are handled for ASCII only (str.lower() and
// Python's Unicode \d are not reproduced for anything else): non-ASCII hands
// off, like every other pyx.PtQUnsure.

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

// PtQualityEnvLive is the environment of this process, for a local Claude
// host (Cowork resolves QUALITY_CACHE_DIR through plugin data: not ported).
func PtQualityEnvLive(now time.Time) (*platform.Env, bool) {
	if !platform.PtLocalHost() {
		return nil, false
	}
	home, ok := platform.ClaudeHome()
	if !ok {
		return nil, false
	}
	cwd, err := os.Getwd()
	if err != nil {
		cwd = ""
	}
	return &platform.Env{
		Lookup:    os.LookupEnv,
		ClaudeDir: home,
		CacheDir:  filepath.Join(home, "token-optimizer"),
		TrendsDB: func() (string, bool) {
			snap, ok := platform.PtSnapshotDir()
			if !ok {
				return "", false
			}
			return filepath.Join(snap, "trends.db"), true
		},
		Cwd: cwd,
		Now: now,
	}, true
}

// ---- JSON files -------------------------------------------------------------------

// JsonObjSet is d[key] = v: an existing key keeps its position (and the dict
// is changed in place, as in Python); a new key goes last.
func JsonObjSet(o pyx.JsonObj, key string, v any) pyx.JsonObj {
	for i := range o {
		if o[i].K == key {
			o[i].V = v
			return o
		}
	}
	out := make(pyx.JsonObj, len(o), len(o)+4)
	copy(out, o)
	return append(out, pyx.JsonKV{K: key, V: v})
}

// ---- settings env (lifecycle._settings_env_value) ---------------------------------

// LoadSettingsFile is _load_settings_file: the dict, or nil.
func LoadSettingsFile(e *platform.Env, path string) pyx.JsonObj {
	f := platform.PtQReadJSON(path, false)
	if f.State != platform.JsonFileOK {
		return nil
	}
	o, _ := f.V.(pyx.JsonObj)
	return o
}

func SettingsEnvPaths(e *platform.Env) []string {
	var out []string
	if e.Cwd != "" {
		out = append(out, filepath.Join(e.Cwd, ".claude", "settings.local.json"),
			filepath.Join(e.Cwd, ".claude", "settings.json"))
	}
	return append(out, filepath.Join(e.ClaudeDir, "settings.local.json"),
		filepath.Join(e.ClaudeDir, "settings.json"))
}

// PtQEnvStr is str(val) for a settings env value. A list or dict gives its
// repr, which starts with "[" or "{"; no reader of these variables can parse
// such a string (int() and the host parsers all reject it, and it is never
// truthy), so "[" stands in for it.
func PtQEnvStr(v any) string {
	switch v.(type) {
	case []any, pyx.JsonObj, map[string]any:
		return "["
	}
	return pyx.PtQStr(v)
}

// settingsEnvValue is _settings_env_value(var) (ok=false: None).
func settingsEnvValue(e *platform.Env, name string) (string, bool) {
	for _, p := range SettingsEnvPaths(e) {
		loaded := LoadSettingsFile(e, p)
		if loaded == nil {
			continue
		}
		envBlock, _ := pyx.JsonObjGet(loaded, "env")
		eb, isObj := envBlock.(pyx.JsonObj)
		if !isObj {
			continue
		}
		if val, has := pyx.JsonObjGet(eb, name); has {
			if val == nil {
				return "", false
			}
			return PtQEnvStr(val), true
		}
	}
	return "", false
}

// ResolveFeatureEnv is _resolve_feature_env(var) (ok=false: None).
func ResolveFeatureEnv(e *platform.Env, name string) (string, bool) {
	if v, ok := e.Getenv(name); ok {
		return v, true
	}
	return settingsEnvValue(e, name)
}

// IntEnv is _int_env(key, default): an invalid value warns on stderr and gives
// the default. A value beyond int64 is clamped to ±2**53.
func IntEnv(e *platform.Env, key string, def int64) int64 {
	raw, _ := e.Getenv(key)
	raw = pyx.StripSpace(raw)
	if raw == "" {
		return def
	}
	v, valid, sure := pyx.IntStr(raw)
	switch {
	case valid && sure:
		return v
	case valid && strings.HasPrefix(raw, "-"):
		return -pyx.ExactInt
	case valid:
		return pyx.ExactInt
	case sure:
		fmt.Fprintf(os.Stderr, "[Token Optimizer] Warning: invalid %s=%s, using default %d\n", key, pyx.ReprStr(raw), def)
		return def
	}
	pyx.PtQFail("int() of non-ASCII text") // may be a number to Python: never guess a retention limit
	return def
}

// ---- model ids -----------------------------------------------------------------------

var (
	ptQModelIDRe    = pyx.LazyPy(`^(?:claude[-_])?(fable|mythos|opus|sonnet|haiku)(?:[-_](\d+))?(?:[-_](\d+))?`, 0)
	ptQLegacyIDRe   = pyx.LazyPy(`claude-(\d)(?:[-.](\d))?-(opus|sonnet|haiku)(?![a-z])`, 0)
	ptQOldClaudeRe  = pyx.LazyPy(`claude[-_]?[0-3]\b`, 0)
	ptQDateSuffixRe = pyx.LazyPy(`[-@]\d{8}$`, 0)
)

func ptQDropDateSuffix(m string) string {
	return pyx.ReSub(ptQDateSuffixRe(), m, func(*regexp2.Match) string { return "" }, 0)
}

// ptQLastSlashPart is s.split("/")[-1].
func ptQLastSlashPart(s string) string {
	if i := strings.LastIndexByte(s, '/'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// ptQSmallInt is int(digits) for an ASCII digit group of the model regex.
func ptQSmallInt(s string) int64 {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		pyx.PtQFail("model version number outside int64")
	}
	return n
}

// claudeModelWindow is _claude_model_window(model_str) for a str.
func ptClaudeModelWindow(modelStr string) int64 {
	m := pyx.PtStripProviderPrefixes(ptQLastSlashPart(modelStr))
	if m == "" {
		return 200_000
	}
	oneM := strings.Contains(m, "[1m]") || strings.Contains(m, "1000k")
	m = pyx.StripSpace(strings.ReplaceAll(m, "[1m]", ""))
	m = pyx.StripSpace(ptQDropDateSuffix(m))
	match := pyx.ReMatch(ptQModelIDRe(), m)
	if match == nil {
		if pyx.ReSearch(ptQLegacyIDRe(), m) != nil || pyx.ReSearch(ptQOldClaudeRe(), m) != nil || strings.Contains(m, "instant") {
			return 200_000
		}
		return 1_000_000
	}
	family, _ := pyx.PtQGroup(match, 1)
	if family == "fable" || family == "mythos" {
		return 1_000_000
	}
	majorRaw, hasMajor := pyx.PtQGroup(match, 2)
	minorRaw, hasMinor := pyx.PtQGroup(match, 3)
	var major, minor int64
	if hasMajor && majorRaw != "" {
		major = ptQSmallInt(majorRaw)
	} else {
		hasMajor = false
	}
	if hasMinor && minorRaw != "" {
		minor = ptQSmallInt(minorRaw)
	}
	switch family {
	case "haiku":
		if !hasMajor {
			return 200_000
		}
		if major > 5 || (major == 5 && minor >= 5) {
			return 1_000_000
		}
		return 200_000
	case "sonnet":
		if !hasMajor || major >= 5 {
			return 1_000_000
		}
		if major == 4 && minor == 6 {
			if oneM {
				return 1_000_000
			}
			return 200_000
		}
		return 200_000
	case "opus":
		if !hasMajor || major >= 5 {
			return 1_000_000
		}
		if major == 4 && minor >= 7 {
			return 1_000_000
		}
		if major == 4 && minor == 6 {
			if oneM {
				return 1_000_000
			}
			return 200_000
		}
		return 200_000
	}
	return 1_000_000
}

// ContextWindowForModelStr is _context_window_for_model_str (nil: None). An
// explicit TOKEN_OPTIMIZER_CONTEXT_SIZE int is returned as is (0 and
// negatives included).
func ContextWindowForModelStr(e *platform.Env, model *string) *int64 {
	if v, _ := e.Getenv("CLAUDE_CODE_DISABLE_1M_CONTEXT"); v == "1" {
		w := int64(200_000)
		return &w
	}
	raw, _ := e.Getenv("TOKEN_OPTIMIZER_CONTEXT_SIZE")
	if raw = pyx.StripSpace(raw); raw != "" {
		v, valid, sure := pyx.IntStr(raw)
		if !sure {
			pyx.PtQFail("TOKEN_OPTIMIZER_CONTEXT_SIZE int() not judged")
		}
		if valid {
			if v > pyx.ExactInt || v < -pyx.ExactInt {
				pyx.PtQFail("context size beyond 2**53")
			}
			return &v
		}
	}
	if v := AvCLIContextSize; v != 0 {
		return &v
	}
	m := ""
	if model != nil {
		m = pyx.StripSpace(pyx.PtQLower(*model))
	}
	if m == "" {
		return nil
	}
	w := ptClaudeModelWindow(m)
	return &w
}

// modelContextWindow is _context_window_for_model_str(model) for callers
// outside the scorer (the transcript parser's "model_context_window"):
// ok=false when this port cannot be sure.
func modelContextWindow(e *platform.Env, model *string) (*int64, bool) {
	w, err := platform.SkipValue(func() *int64 { return ContextWindowForModelStr(e, model) })
	return w, err == nil
}

// DetectContextWindow is detect_context_window() (module-cached).
func DetectContextWindow(e *platform.Env) (int64, string) {
	if e.CtxWin != nil {
		return e.CtxWin.Size, e.CtxWinSrc
	}
	size, src := detectContextWindowUncached(e)
	e.CtxWin, e.CtxWinSrc = &platform.PtQCtxWindow{Size: size}, src
	return size, src
}

func ptQWindowLabel(w int64) string {
	if w >= 1_000_000 {
		return "1M"
	}
	return "200K"
}

func detectContextWindowUncached(e *platform.Env) (int64, string) {
	disable, _ := ResolveFeatureEnv(e, "CLAUDE_CODE_DISABLE_1M_CONTEXT")
	ctxRaw, _ := ResolveFeatureEnv(e, "TOKEN_OPTIMIZER_CONTEXT_SIZE")
	ctxRaw = pyx.StripSpace(ctxRaw)
	d := pyx.StripSpace(disable)
	if pyx.PtQASCII(d) {
		switch strings.ToLower(d) {
		case "1", "true", "yes", "on":
			return 200_000, "env: CLAUDE_CODE_DISABLE_1M_CONTEXT"
		}
	}
	if ctxRaw != "" {
		v, valid, sure := pyx.IntStr(ctxRaw)
		if !sure && !valid {
			pyx.PtQFail("TOKEN_OPTIMIZER_CONTEXT_SIZE int() not judged")
		}
		if valid && !sure {
			pyx.PtQFail("TOKEN_OPTIMIZER_CONTEXT_SIZE outside int64")
		}
		if valid && v > 0 {
			if v > pyx.ExactInt {
				pyx.PtQFail("context size beyond 2**53")
			}
			return v, "env: TOKEN_OPTIMIZER_CONTEXT_SIZE"
		}
	}
	if AvCLIContextSize > 0 {
		return AvCLIContextSize, "cli: --context-size"
	}
	model, _ := e.Getenv("CLAUDE_MODEL")
	model = pyx.PtQLower(model)
	if model == "" {
		model, _ = e.Getenv("ANTHROPIC_MODEL")
		model = pyx.PtQLower(model)
	}
	if model != "" {
		reason := "model: " + model + ptQRetiredNote(model)
		w := ptClaudeModelWindow(model)
		return w, reason + " (" + ptQWindowLabel(w) + ")"
	}
	for _, name := range []string{"config.json", "settings.json"} {
		f := platform.PtQReadJSON(filepath.Join(e.ClaudeDir, name), false)
		switch f.State {
		case platform.JsonFileMissing, platform.JsonFileNotRegular, platform.JsonFileReadError, platform.JsonFileBadJSON:
			continue
		case platform.JsonFileBadUTF8:
			pyx.PtQFail("UnicodeDecodeError escapes detect_context_window")
		}
		cfg, isObj := f.V.(pyx.JsonObj)
		if !isObj {
			pyx.PtQFail("cfg.get on a non-dict escapes detect_context_window")
		}
		var m any = ""
		if v, _ := pyx.JsonObjGet(cfg, "model"); pyx.PtQTruthy(v) {
			m = v
		} else if v, _ := pyx.JsonObjGet(cfg, "primaryModel"); pyx.PtQTruthy(v) {
			m = v
		}
		ms, isStr := m.(string)
		if !isStr {
			pyx.PtQFail(".lower() on a non-str model escapes detect_context_window")
		}
		ms = pyx.PtQLower(ms)
		if ms == "" {
			continue
		}
		reason := strings.TrimSuffix(name, ".json") + ": " + ms + ptQRetiredNote(ms)
		w := ptClaudeModelWindow(ms)
		return w, reason + " (" + ptQWindowLabel(w) + ")"
	}
	return 1_000_000, "default (1M, Sonnet 5+/Opus 4.7+/Haiku 5.5 native. Override: TOKEN_OPTIMIZER_CONTEXT_SIZE)"
}

// ptQRetiredNote is detect_context_window's warning for a retired model: it
// prints to stderr and returns what the reason gains.
func ptQRetiredNote(model string) string {
	if !strings.Contains(model, "3-haiku") {
		return ""
	}
	fmt.Fprintf(os.Stderr, "[Token Optimizer] WARNING: %s was retired April 2026. Migrate to claude-haiku-5-5.\n", model)
	return " [WARNING: Claude 3 Haiku retired April 2026. Migrate to claude-haiku-5-5]"
}

// configuredModelString is _configured_model_string().
func configuredModelString(e *platform.Env) string {
	for _, name := range []string{"CLAUDE_MODEL", "ANTHROPIC_MODEL"} {
		v, _ := e.Getenv(name)
		if v = pyx.PtQLower(pyx.StripSpace(v)); v != "" {
			return v
		}
	}
	for _, name := range []string{"config.json", "settings.json"} {
		f := platform.PtQReadJSON(filepath.Join(e.ClaudeDir, name), false)
		if f.State != platform.JsonFileOK {
			continue // not a file, OSError, UnicodeDecodeError, JSONDecodeError
		}
		cfg, isObj := f.V.(pyx.JsonObj)
		if !isObj {
			continue // AttributeError
		}
		var m any = ""
		if v, _ := pyx.JsonObjGet(cfg, "model"); pyx.PtQTruthy(v) {
			m = v
		} else if v, _ := pyx.JsonObjGet(cfg, "primaryModel"); pyx.PtQTruthy(v) {
			m = v
		}
		if s, isStr := m.(string); isStr && pyx.StripSpace(s) != "" {
			return pyx.PtQLower(pyx.StripSpace(s))
		}
	}
	return ""
}

// plain46Family is _plain_46_family ("" for None).
func ptPlain46Family(model *string) string {
	s := ""
	if model != nil {
		s = *model
	}
	m := pyx.PtStripProviderPrefixes(ptQLastSlashPart(s))
	if m == "" || strings.Contains(m, "[1m]") || strings.Contains(m, "1000k") {
		return ""
	}
	m = pyx.StripSpace(ptQDropDateSuffix(m))
	match := pyx.ReMatch(ptQModelIDRe(), m)
	if match == nil {
		return ""
	}
	family, _ := pyx.PtQGroup(match, 1)
	major, okMajor := pyx.PtQGroup(match, 2)
	minor, okMinor := pyx.PtQGroup(match, 3)
	if (family == "opus" || family == "sonnet") && okMajor && major == "4" && okMinor && minor == "6" {
		return family
	}
	return ""
}

// promotePlain46Window is _promote_plain_46_window: (window, source or "",
// inferred_from_tokens).
func promotePlain46Window(e *platform.Env, model *string, window int64, contextTokens *pyx.Num) (int64, string, bool) {
	family := ptPlain46Family(model)
	if family == "" || window >= 1_000_000 {
		return window, "", false
	}
	withSuffix := pyx.StripSpace(*model) + "[1m]"
	pp := ContextWindowForModelStr(e, &withSuffix)
	if pp == nil {
		pyx.PtQFail("unreachable: no window for a non-empty model")
	}
	promoted := *pp
	if promoted <= window {
		return window, "", false
	}
	configured := configuredModelString(e)
	if strings.Contains(configured, "[1m]") {
		c := pyx.ReMatch(ptQModelIDRe(), ptQDropDateSuffix(pyx.StripSpace(strings.ReplaceAll(configured, "[1m]", ""))))
		if c != nil {
			g1, _ := pyx.PtQGroup(c, 1)
			g2, ok2 := pyx.PtQGroup(c, 2)
			g3, ok3 := pyx.PtQGroup(c, 3)
			if g1 == family && (!ok2 || (g2 == "4" && ok3 && g3 == "6")) {
				return promoted, "settings/env model [1m]: " + configured, false
			}
		}
	}
	if contextTokens != nil && contextTokens.Float() > float64(window) {
		return promoted, "observed tokens above the 200K window (plain 4.6 id, 1M variant)", true
	}
	return window, "", false
}

// ---- compact window ----------------------------------------------------------------------

const (
	ptQCompactWindowMin       = 100_000
	ptQCompactWindowMax       = 1_000_000
	PtQCompactWindow1MDefault = 967_000
)

var (
	ptQHostSciRe         = pyx.LazyPy(`^[+-]?([0-9]+(\.[0-9]*)?|\.[0-9]+)[eE][+-]?[0-9]+$`, 0)
	ptQHostGroupedRe     = pyx.LazyPy("^[+-]?[0-9]{1,3}([_,   ])[0-9]{3}(?:\\1[0-9]{3})*$", 0)
	ptQHostSeparatorRe   = pyx.LazyPy("[_,   ]", 0)
	ptQHostIntPrefixRe   = pyx.LazyPy(`^[+-]?[0-9]+`, 0)
	ptQHostFloatPrefixRe = pyx.LazyPy(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?`, 0)
)

// ptQBigOfFloat is int(f) for a finite float, exactly.
func ptQBigOfFloat(f float64) *big.Int {
	z, _ := new(big.Float).SetFloat64(math.Trunc(f)).Int(nil)
	return z
}

// ptHostParseInt is _host_parse_int(raw) for a str (nil: None).
func ptHostParseInt(raw string) *big.Int {
	text := pyx.StripSpace(raw)
	if pyx.RuneLen(text) <= 32 {
		if pyx.ReMatch(ptQHostSciRe(), text) != nil {
			f, err := strconv.ParseFloat(text, 64)
			if err != nil {
				if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
					pyx.PtQFail("float() of a matched host number")
				}
			}
			if math.IsInf(f, 0) || math.IsNaN(f) || f != math.Trunc(f) {
				return nil
			}
			return ptQBigOfFloat(f)
		}
		if pyx.ReMatch(ptQHostGroupedRe(), text) != nil {
			digits := pyx.ReSub(ptQHostSeparatorRe(), text, func(*regexp2.Match) string { return "" }, 0)
			z, ok := new(big.Int).SetString(digits, 10)
			if !ok {
				pyx.PtQFail("grouped host number")
			}
			return z
		}
	}
	m := pyx.ReMatch(ptQHostIntPrefixRe(), text)
	if m == nil {
		return nil
	}
	digits := m.String()
	if len(strings.TrimLeft(digits, "+-")) > 4300 {
		pyx.PtQFail("int() above the str-digits limit raises")
	}
	z, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		pyx.PtQFail("host int prefix")
	}
	return z
}

// PtParseCompactWindowValue is _parse_compact_window_value(value) (nil: None).
func PtParseCompactWindowValue(value any, present bool) *big.Int {
	if !present {
		return nil
	}
	switch x := value.(type) {
	case nil, bool:
		return nil
	case string:
		p := ptHostParseInt(x)
		if p != nil && p.Sign() > 0 {
			return p
		}
		return nil
	case []any, pyx.JsonObj, map[string]any:
		return nil // str(container) starts with "[" or "{": no host parser matches
	case json.Number:
		if pyx.NumberIsInt(x) {
			z, ok := new(big.Int).SetString(string(x), 10)
			if !ok {
				pyx.PtQFail("JSON int")
			}
			if z.Sign() <= 0 {
				return nil
			}
			return z
		}
		return PtParseCompactWindowValue(pyx.FloatOf(x), true)
	case float64:
		if math.IsInf(x, 0) || math.IsNaN(x) || x <= 0 {
			return nil
		}
		return ptQBigOfFloat(x)
	}
	pyx.PtQFail("compact window value of an unexpected type")
	return nil
}

// PtClampCompactWindow is _clamp_compact_window.
func PtClampCompactWindow(t *big.Int) int64 {
	if t.Cmp(big.NewInt(ptQCompactWindowMax)) > 0 {
		return ptQCompactWindowMax
	}
	if t.Cmp(big.NewInt(ptQCompactWindowMin)) < 0 {
		return ptQCompactWindowMin
	}
	return t.Int64()
}

// ptCanonicalCompactModelID is _canonical_compact_model_id for a str.
func ptCanonicalCompactModelID(model string) string {
	m := pyx.PtQLower(pyx.StripSpace(model))
	if m == "" {
		return ""
	}
	m = pyx.PtStripProviderPrefixes(ptQLastSlashPart(m))
	m = pyx.StripSpace(strings.ReplaceAll(m, "[1m]", ""))
	m = ptQDropDateSuffix(m)
	if m != "" && !strings.HasPrefix(m, "claude-") {
		m = "claude-" + m
	}
	return m
}

// PtModelSettingsWindow is _model_settings_window: (value, key, found).
func PtModelSettingsWindow(model *string, modelSettings any) (any, string, bool) {
	ms, isObj := modelSettings.(pyx.JsonObj)
	if !isObj || model == nil || *model == "" {
		return nil, "", false
	}
	raw := pyx.PtQLower(pyx.StripSpace(*model))
	canon := ptCanonicalCompactModelID(*model)
	family := ""
	if fm := pyx.ReMatch(ptQModelIDRe(), canon); fm != nil {
		family, _ = pyx.PtQGroup(fm, 1)
	}
	for _, matchFamily := range []bool{false, true} {
		for _, kv := range ms {
			entry, isEntry := kv.V.(pyx.JsonObj)
			if !isEntry {
				continue
			}
			val, has := pyx.JsonObjGet(entry, "autoCompactWindow")
			if !has {
				continue
			}
			keyL := pyx.PtQLower(pyx.StripSpace(kv.K))
			var hit bool
			if matchFamily {
				hit = family != "" && keyL == family
			} else {
				hit = keyL == raw || ptCanonicalCompactModelID(keyL) == canon
			}
			if hit {
				return val, kv.K, true
			}
		}
	}
	return nil, "", false
}

// ptQRepr is repr(v) for the scalars a settings value can be.
func ptQRepr(v any) string {
	switch x := v.(type) {
	case string:
		return pyx.ReprStr(x)
	case []any, pyx.JsonObj, map[string]any:
		pyx.PtQFail("repr of a container")
	}
	return pyx.PtQStr(v)
}

type ptQCompactWindow struct {
	Tokens       int64
	Source       string
	UserOverride bool
	ModelWindow  int64
}

// compactWindowEnv is _compact_window_env(): (value, present) per variable.
func compactWindowEnv(e *platform.Env) (win string, hasWin bool, pct string, hasPct bool) {
	win, hasWin = ResolveFeatureEnv(e, "CLAUDE_CODE_AUTO_COMPACT_WINDOW")
	pct, hasPct = ResolveFeatureEnv(e, "CLAUDE_AUTOCOMPACT_PCT_OVERRIDE")
	return
}

// ReadSettingsJSON is _read_settings_json()[0], made a dict.
func ReadSettingsJSON(e *platform.Env) pyx.JsonObj {
	f := platform.PtQReadJSON(filepath.Join(e.ClaudeDir, "settings.json"), true)
	if f.State != platform.JsonFileOK {
		return pyx.JsonObj{}
	}
	if o, ok := f.V.(pyx.JsonObj); ok {
		return o
	}
	return pyx.JsonObj{}
}

// ResolveCompactWindow is _resolve_compact_window(model) with the live env
// and settings.json.
func ResolveCompactWindow(e *platform.Env, model *string) ptQCompactWindow {
	rawEnv, hasEnv, rawPct, hasPct := compactWindowEnv(e)
	settings := ReadSettingsJSON(e)

	var modelWindow int64
	if mw := ContextWindowForModelStr(e, model); mw != nil && *mw != 0 {
		modelWindow = *mw
	} else {
		modelWindow, _ = DetectContextWindow(e)
	}
	defaultTokens := modelWindow
	defaultSource := "default (model window " + strconv.FormatInt(modelWindow, 10) + ")"
	if modelWindow >= 1_000_000 {
		defaultTokens = PtQCompactWindow1MDefault
		defaultSource = "default (~967K for 1M-native models)"
	}

	var tokens int64
	source := ""
	override := false
	if parsed := PtParseCompactWindowValue(rawEnv, hasEnv); parsed != nil {
		tokens = PtClampCompactWindow(parsed)
		source = "env CLAUDE_CODE_AUTO_COMPACT_WINDOW=" + rawEnv
		ts := strconv.FormatInt(tokens, 10)
		if pyx.StripSpace(rawEnv) != ts {
			if parsed.Cmp(big.NewInt(tokens)) == 0 {
				source += " (read as " + parsed.String() + ")"
			} else {
				bound := "capped at"
				if parsed.Cmp(big.NewInt(tokens)) < 0 {
					bound = "floored to"
				}
				source += " (read as " + parsed.String() + ", " + bound + " " + ts + ")"
			}
		}
		override = true
	} else {
		prefix := ""
		msAll, _ := pyx.JsonObjGet(settings, "modelSettings")
		msVal, msKey, found := PtModelSettingsWindow(model, msAll)
		if parsedMs := PtParseCompactWindowValue(msVal, found); parsedMs != nil {
			tokens = PtClampCompactWindow(parsedMs)
			source = "modelSettings[" + msKey + "].autoCompactWindow=" + pyx.PtQStr(msVal)
			override = true
		} else if s, isStr := msVal.(string); found && isStr && s == "auto" {
			tokens = defaultTokens
			source = "modelSettings[" + msKey + "].autoCompactWindow='auto' " +
				"(tuned default, top-level autoCompactWindow not used); " + defaultSource
		} else {
			if found && msVal != nil {
				prefix = "modelSettings[" + msKey + "].autoCompactWindow=" + ptQRepr(msVal) + " (not a window, ignored); "
			}
			topVal, hasTop := pyx.JsonObjGet(settings, "autoCompactWindow")
			if parsedTop := PtParseCompactWindowValue(topVal, hasTop); parsedTop != nil {
				tokens = PtClampCompactWindow(parsedTop)
				source = prefix + "autoCompactWindow=" + pyx.PtQStr(topVal)
				override = true
			} else {
				tokens = defaultTokens
				source = prefix + defaultSource
			}
		}
	}

	if tokens > modelWindow {
		tokens = modelWindow
		source += "; capped at model window " + strconv.FormatInt(modelWindow, 10)
	}

	if hasPct {
		if m := pyx.ReMatch(ptQHostFloatPrefixRe(), pyx.StripSpace(rawPct)); m != nil {
			pct, err := strconv.ParseFloat(m.String(), 64)
			if err != nil {
				if ne, ok := err.(*strconv.NumError); !ok || ne.Err != strconv.ErrRange {
					pyx.PtQFail("float() of a matched percentage")
				}
			}
			if !math.IsInf(pct, 0) && !math.IsNaN(pct) && pct >= 1 && pct < 100 {
				tokens = pyx.TruncInt(float64(float64(pyx.I(tokens).Float()*pct) / 100))
				source += " x CLAUDE_AUTOCOMPACT_PCT_OVERRIDE=" + pyx.FormatG(pct) + "%"
				override = true
			}
		}
	}
	return ptQCompactWindow{Tokens: tokens, Source: source, UserOverride: override, ModelWindow: modelWindow}
}

// ---- curve, band, grade, thresholds ---------------------------------------------------

type ptQCurvePoint struct {
	x float64
	y int64
}

// _MRCR_CURVE.
var ptQMRCRCurve = []ptQCurvePoint{
	{0.0, 98}, {0.10, 96}, {0.25, 93}, {0.50, 88}, {0.60, 84},
	{0.70, 80}, {0.80, 78}, {0.90, 77}, {1.00, 76},
}

// ptInterpolateCurve is _interpolate_curve(value, curve).
func ptInterpolateCurve(value pyx.Num, curve []ptQCurvePoint) int64 {
	value = pyx.MaxN(pyx.Fl(curve[0].x), pyx.MinN(pyx.Fl(curve[len(curve)-1].x), value))
	for i := 0; i+1 < len(curve); i++ {
		x0, y0, x1, y1 := curve[i].x, curve[i].y, curve[i+1].x, curve[i+1].y
		if pyx.LE(pyx.Fl(x0), value) && pyx.LE(value, pyx.Fl(x1)) {
			t := pyx.I(0)
			if x1 > x0 {
				t = pyx.DivN(pyx.SubN(value, pyx.Fl(x0)), pyx.Fl(float64(x1-x0)))
			}
			return pyx.Round0(pyx.AddN(pyx.I(y0), pyx.MulN(t, pyx.I(y1-y0))))
		}
	}
	return curve[len(curve)-1].y
}

// PtEstimateQualityWithCurve is _estimate_quality_with_curve(fill_pct, ...)
// (the one curve is a fill fraction, so model and window are not read).
func PtEstimateQualityWithCurve(fill pyx.Num) (int64, string) {
	fill = pyx.MaxN(pyx.Fl(0.0), pyx.MinN(pyx.Fl(1.0), fill))
	return ptInterpolateCurve(fill, ptQMRCRCurve), "anthropic-default"
}

// PtDegradationBand is _degradation_band(fill_pct)[0].
func PtDegradationBand(fill pyx.Num) string {
	switch {
	case pyx.LT(fill, pyx.Fl(0.50)):
		return "PEAK ZONE"
	case pyx.LT(fill, pyx.Fl(0.70)):
		return "DEGRADATION STARTING"
	case pyx.LT(fill, pyx.Fl(0.80)):
		return "QUALITY DROPPING"
	}
	return "SEVERE"
}

// PtScoreToGrade is score_to_grade for an int score.
func PtScoreToGrade(score int64) string {
	switch {
	case score >= 90:
		return "S"
	case score >= 80:
		return "A"
	case score >= 70:
		return "B"
	case score >= 55:
		return "C"
	case score >= 40:
		return "D"
	}
	return "F"
}

type ptQThreshold struct {
	at      int64
	level   string
	message string
}

// toolCallWarnThresholds is _tool_call_warn_thresholds() (via
// _scaled_tool_call_thresholds; detect_context_window has already
// succeeded once in compute_quality_score, so its except never fires).
func toolCallWarnThresholds(e *platform.Env) []ptQThreshold {
	ctx, _ := DetectContextWindow(e)
	if ctx > 1_000_000_000_000 {
		pyx.PtQFail("context window too large for the threshold scaling")
	}
	base := pyx.DivN(pyx.I(ctx), pyx.I(200_000)).F
	scale := pyx.MaxN(pyx.Fl(1.0), pyx.Fl(pyx.PtPyPow(base, 1.3)))
	warn := IntEnv(e, "TOKEN_OPTIMIZER_TOOL_CALL_WARN", pyx.TruncInt(pyx.MulN(pyx.I(25), scale).F))
	crit := IntEnv(e, "TOKEN_OPTIMIZER_TOOL_CALL_CRITICAL", pyx.TruncInt(pyx.MulN(pyx.I(40), scale).F))
	return []ptQThreshold{
		{crit, "CRITICAL", strconv.FormatInt(crit, 10) + "+ tool calls, adherence degraded"},
		{warn, "WARNING", strconv.FormatInt(warn, 10) + "+ tool calls, consider fresh session"},
	}
}
