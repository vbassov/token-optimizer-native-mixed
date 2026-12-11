//go:build windows

package analytics

// db_manage_windows.go: the Manage tab and the v5 headline (unit "manage",
// keys "manage" and "v5_recommendation"). Mirrors
// skills/token-optimizer/scripts/_measure/dashboard.py
// _collect_management_data(components, trends) (trends is passed but never
// read) and _measure/lifecycle.py _get_v5_feature_status,
// _get_v5_savings_recommendation and _read_settings_json. The pieces are the
// daemon's Manage-tab port (dm_manage_windows.go: archived skills, Claude
// Desktop servers, the v5 status table); the components are the snapshot
// unit's, as the generator passes its own measure_components() result.
//
// Neither call sits in a try block of the generator: whatever they let
// escape (AttributeError, TypeError, UnicodeDecodeError) aborts Python's
// build, so the unit hands off.

import (
	"sort"
	"strconv"

	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "manage", Keys: []string{"manage", "v5_recommendation"}, Deps: []string{"snapshot"}, Build: dbManageBuild})
}

func dbManageBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	if c.PluginRoot == "" {
		pyx.PtQFail("db_manage_plugin_root_unknown") // _shell_script_path resolves measure.__file__
	}
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snap, _ := res.(pyx.JsonObj)
	comps := dmObj(dmObj(snap, "snapshot"), "components")
	sc := &settingspkg.SsCtx{In: map[string]any{}, Now: c.Now(), Plan: settingspkg.HookPlan{Root: c.PluginRoot},
		Home: c.ClaudeDir, Snap: c.SnapshotDir, Env: c.Env}

	var manage, rec pyx.JsonObj
	if settingspkg.SsStructCatch(func() {
		manage = dbManageData(sc, comps)
		rec = dbManageV5Recommendation(DmV5Status(sc))
	}) {
		pyx.PtQFail("db_manage_raised")
	}
	return pyx.JsonObj{{K: "manage", V: manage}, {K: "v5_recommendation", V: rec}}, nil
}

// dbManageData is _collect_management_data(components=comps).
func dbManageData(sc *settingspkg.SsCtx, comps pyx.JsonObj) pyx.JsonObj {
	cmd := settingspkg.SsMeasureCLI(sc) + " "

	activeSkills := []any{}
	var names []string
	if list, ok := dmGetOr(dmObj(comps, "skills"), "names", []any{}).([]any); ok {
		for _, n := range list {
			s, ok := n.(string)
			if !ok {
				pyx.PtQFail("db_manage_skill_name_not_str")
			}
			names = append(names, s)
		}
	} else {
		pyx.PtQFail("db_manage_skill_names_not_list")
	}
	sort.Strings(names)
	detail := dmObj(comps, "skills_detail")
	for _, n := range names {
		d := dmObj(detail, n)
		activeSkills = append(activeSkills, pyx.JsonObj{
			{K: "name", V: n},
			{K: "skill_name", V: dmGetOr(d, "skill_name", n)},
			{K: "tokens", V: dmGetOr(d, "frontmatter_tokens", int64(100))},
			{K: "description", V: dmGetOr(d, "description", "")},
			{K: "archive_cmd", V: cmd + "skill archive " + dmShlexQuote(n)},
		})
	}
	archived := dmArchivedSkills(sc, cmd)

	settingsV, _ := settingspkg.SsReadSettingsChecked(sc)
	settings, ok := settingsV.(pyx.JsonObj)
	if !ok {
		settingspkg.SsStructRaiseNow("AttributeError: get")
	}
	servers, disabled := DmServers(settings, "mcpServers"), DmServers(settings, DmDisabledMCPKey)

	activeMCPs := []any{}
	for _, n := range dmSortedKeys(servers) {
		cfg := dmServerCfg(servers, n)
		var tools int
		switch t := dmGetOr(cfg, "tools", []any{}).(type) {
		case []any:
			tools = len(t)
		case pyx.JsonObj:
			tools = len(t)
		case string:
			tools = pyx.RuneLen(t)
		default:
			settingspkg.SsStructRaiseNow("TypeError: len")
		}
		activeMCPs = append(activeMCPs, pyx.JsonObj{
			{K: "name", V: n}, {K: "source", V: "local"}, {K: "tool_count", V: int64(tools)},
			{K: "command", V: dmGetOr(cfg, "command", "")},
			{K: "disable_cmd", V: cmd + "mcp disable " + dmShlexQuote(n)},
		})
	}
	disabledMCPs := []any{}
	for _, n := range dmSortedKeys(disabled) {
		disabledMCPs = append(disabledMCPs, pyx.JsonObj{{K: "name", V: n}, {K: "source", V: "local"}, {K: "enable_cmd", V: cmd + "mcp enable " + dmShlexQuote(n)}})
	}

	return pyx.JsonObj{
		{K: "skills", V: pyx.JsonObj{{K: "active", V: activeSkills}, {K: "archived", V: archived}}},
		{K: "mcp_servers", V: pyx.JsonObj{{K: "active", V: activeMCPs}, {K: "disabled", V: disabledMCPs}, {K: "cloud", V: dmCloudMCPs(servers, disabled)}}},
		{K: "v5_features", V: DmV5Status(sc)},
	}
}

// dbManageV5Recommendation is _get_v5_savings_recommendation() over the
// status table.
func dbManageV5Recommendation(status pyx.JsonObj) pyx.JsonObj {
	disabled, enabled := []any{}, []any{}
	var total, additional, moderate int64
	recommendedOff := 0
	for _, kv := range status {
		info := kv.V.(pyx.JsonObj)
		get := func(k string) any { v, _ := pyx.JsonObjGet(info, k); return v }
		if get("enabled").(bool) {
			enabled = append(enabled, pyx.JsonObj{{K: "name", V: kv.K}, {K: "label", V: get("label")}})
			continue
		}
		impact := get("impact_pct").(int64)
		recommended := get("recommended").(bool)
		level := get("risk_level").(string)
		disabled = append(disabled, pyx.JsonObj{
			{K: "name", V: kv.K}, {K: "label", V: get("label")}, {K: "impact_pct", V: impact}, {K: "value", V: get("value")},
			{K: "risk_level", V: level}, {K: "recommended", V: recommended}, {K: "source", V: get("source")},
		})
		switch {
		case recommended:
			total += impact
			recommendedOff++
		case get("source") == "env":
		case level == "none" || level == "low":
			additional += impact
		case level == "moderate":
			moderate += impact
		}
	}
	aggressive := total + additional + moderate
	var text string
	switch {
	case total > 0:
		text = "Turn on " + strconv.Itoa(recommendedOff) + " more recommended feature(s) to save up to " + strconv.FormatInt(total, 10) + "% more tokens per session"
	case aggressive > 0:
		text = "All recommended features are on. Enable opt-in features for up to " + strconv.FormatInt(aggressive, 10) + "% more savings (with trade-offs)"
	default:
		text = "All v5 features enabled. You're running at maximum token efficiency."
	}
	return pyx.JsonObj{
		{K: "total_disabled_impact_pct", V: total},
		{K: "aggressive_impact_pct", V: aggressive},
		{K: "disabled_features", V: disabled},
		{K: "enabled_features", V: enabled},
		{K: "recommendation", V: text},
		{K: "has_savings_available", V: total > 0 || aggressive > 0},
		{K: "runtime_note", V: ""},
	}
}
