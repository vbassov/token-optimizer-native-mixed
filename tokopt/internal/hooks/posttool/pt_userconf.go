package posttool

// pt_userconf.go: the user-configured knobs of archive_result and
// refetch_fingerprint (extra exempt tools, extra live-state tools, the MCP
// output cap). Each is read from the process environment first, then from the
// env block of the global settings.json (runtime_env.settings_env_value).

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptSettingsEnvValue is runtime_env.settings_env_value: "" when unset or
// unreadable.
func ptSettingsEnvValue(name string) string {
	home, ok := platform.ClaudeHome()
	if !ok {
		return ""
	}
	p := filepath.Join(home, "settings.json")
	st, err := os.Stat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1_048_576 {
		return ""
	}
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return ""
	}
	v, err := pyx.JsonLoads(string(data))
	if err != nil {
		return ""
	}
	obj, ok := v.(pyx.JsonObj)
	if !ok {
		return ""
	}
	ev, _ := pyx.JsonObjGet(obj, "env")
	env, ok := ev.(pyx.JsonObj)
	if !ok {
		return ""
	}
	nv, present := pyx.JsonObjGet(env, name)
	if !present || !pyx.TruthyAny(nv) {
		return ""
	}
	switch s := nv.(type) {
	case string:
		return pyx.StripSpace(s)
	case pyx.JsonObj, []any:
		return ""
	}
	return pyx.JsonDumps(nv, true, false) // str() of a number
}

// ptKnob is the stripped environment value, else the settings.json one.
func ptKnob(name string) string {
	if v := pyx.StripSpace(os.Getenv(name)); v != "" {
		return v
	}
	return ptSettingsEnvValue(name)
}

// ptKnobList splits a comma-separated knob into its non-empty parts.
func ptKnobList(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = pyx.StripSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ptExemptPatterns is archive_result._resolve_exempt_tool_patterns.
func ptExemptPatterns() []string {
	var out []string
	switch strings.ToLower(ptKnob("TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_DEFAULTS")) {
	case "off", "false", "0", "none":
	default:
		out = append(out, ptMCPDefaultExempt...)
	}
	return append(out, ptKnobList(ptKnob("TOKEN_OPTIMIZER_ARCHIVE_EXEMPT_TOOLS"))...)
}

// ptLiveStateUserPatterns is refetch_fingerprint._env_live_state_patterns.
func ptLiveStateUserPatterns() []string {
	const maxPatterns = 64
	out := ptKnobList(ptKnob("TOKEN_OPTIMIZER_LIVE_STATE_TOOLS"))
	for i := range out {
		out[i] = strings.ToLower(out[i])
	}
	return out[:min(len(out), maxPatterns)]
}

// ptMCPCapTokens is archive_result._resolve_mcp_cap_tokens (0 = no cap).
func ptMCPCapTokens() int64 {
	const name = "MAX_MCP_OUTPUT_TOKENS"
	if n, ok := platform.PyParseIntStr(pyx.StripSpace(os.Getenv(name))); ok && n > 0 {
		return n
	}
	if n, ok := platform.PyParseIntStr(ptSettingsEnvValue(name)); ok && n > 0 {
		return n
	}
	return 0
}

// ptCapEvent is one due mcp_cap savings row.
type ptCapEvent struct {
	sid, detail string
	tokens      int64
	costPerMtok float64
}

// ptPlanMCPCap is _maybe_log_mcp_cap_savings for an MCP result of chars
// characters: nil event when no row is due; ok=false hands off.
func ptPlanMCPCap(in map[string]any, tool string, chars int) (*ptCapEvent, bool) {
	capTokens := ptMCPCapTokens()
	if capTokens == 0 || capTokens > 1<<50 {
		return nil, true
	}
	threshold := int64(float64(capTokens) * 4.0 * 0.90)
	saved := int64(float64(capTokens) * 0.5)
	if int64(chars) < threshold || saved <= 0 {
		return nil, true
	}
	sid := ""
	if v, present := in["session_id"]; present {
		s, isStr := v.(string)
		if !isStr {
			return nil, false
		}
		sid = s
	}
	cost, ok := PtSavingsCostPerMtok()
	if !ok {
		return nil, false
	}
	return &ptCapEvent{sid: sid, tokens: saved, costPerMtok: cost, detail: fmt.Sprintf(
		"estimated: %s result at cap (%s chars >= %s threshold, cap=%s tok, assumed saved ~%s tok [estimated])",
		tool, pyx.PtThousands(chars), pyx.PtThousands(int(threshold)), pyx.PtThousands(int(capTokens)), pyx.PtThousands(int(saved)))}, true
}
