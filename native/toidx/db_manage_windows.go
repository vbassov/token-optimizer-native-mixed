//go:build windows

package main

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
)

func init() {
	dbRegister(dbUnit{ID: "manage", Keys: []string{"manage", "v5_recommendation"}, Deps: []string{"snapshot"}, Build: dbManageBuild})
}

func dbManageBuild(c *dbCtx) (jsonObj, error) {
	if c.PluginRoot == "" {
		ptQFail("db_manage_plugin_root_unknown") // _shell_script_path resolves measure.__file__
	}
	res, err := c.Result("snapshot")
	if err != nil {
		return nil, err
	}
	snap, _ := res.(jsonObj)
	comps := dmObj(dmObj(snap, "snapshot"), "components")
	sc := &ssCtx{in: map[string]any{}, now: c.Now(), plan: hookPlan{root: c.PluginRoot},
		home: c.ClaudeDir, snap: c.SnapshotDir, env: c.Env}

	var manage, rec jsonObj
	if ssStructCatch(func() {
		manage = dbManageData(sc, comps)
		rec = dbManageV5Recommendation(dmV5Status(sc))
	}) {
		ptQFail("db_manage_raised")
	}
	return jsonObj{{"manage", manage}, {"v5_recommendation", rec}}, nil
}

// dbManageData is _collect_management_data(components=comps).
func dbManageData(sc *ssCtx, comps jsonObj) jsonObj {
	cmd := ssMeasureCLI(sc) + " "

	activeSkills := []any{}
	var names []string
	if list, ok := dmGetOr(dmObj(comps, "skills"), "names", []any{}).([]any); ok {
		for _, n := range list {
			s, ok := n.(string)
			if !ok {
				ptQFail("db_manage_skill_name_not_str")
			}
			names = append(names, s)
		}
	} else {
		ptQFail("db_manage_skill_names_not_list")
	}
	sort.Strings(names)
	detail := dmObj(comps, "skills_detail")
	for _, n := range names {
		d := dmObj(detail, n)
		activeSkills = append(activeSkills, jsonObj{
			{"name", n},
			{"skill_name", dmGetOr(d, "skill_name", n)},
			{"tokens", dmGetOr(d, "frontmatter_tokens", int64(100))},
			{"description", dmGetOr(d, "description", "")},
			{"archive_cmd", cmd + "skill archive " + dmShlexQuote(n)},
		})
	}
	archived := dmArchivedSkills(sc, cmd)

	settingsV, _ := ssReadSettingsChecked(sc)
	settings, ok := settingsV.(jsonObj)
	if !ok {
		ssStructRaiseNow("AttributeError: get")
	}
	servers, disabled := dmServers(settings, "mcpServers"), dmServers(settings, dmDisabledMCPKey)

	activeMCPs := []any{}
	for _, n := range dmSortedKeys(servers) {
		cfg := dmServerCfg(servers, n)
		var tools int
		switch t := dmGetOr(cfg, "tools", []any{}).(type) {
		case []any:
			tools = len(t)
		case jsonObj:
			tools = len(t)
		case string:
			tools = pyStrLen(t)
		default:
			ssStructRaiseNow("TypeError: len")
		}
		activeMCPs = append(activeMCPs, jsonObj{
			{"name", n}, {"source", "local"}, {"tool_count", int64(tools)},
			{"command", dmGetOr(cfg, "command", "")},
			{"disable_cmd", cmd + "mcp disable " + dmShlexQuote(n)},
		})
	}
	disabledMCPs := []any{}
	for _, n := range dmSortedKeys(disabled) {
		disabledMCPs = append(disabledMCPs, jsonObj{{"name", n}, {"source", "local"}, {"enable_cmd", cmd + "mcp enable " + dmShlexQuote(n)}})
	}

	return jsonObj{
		{"skills", jsonObj{{"active", activeSkills}, {"archived", archived}}},
		{"mcp_servers", jsonObj{{"active", activeMCPs}, {"disabled", disabledMCPs}, {"cloud", dmCloudMCPs(servers, disabled)}}},
		{"v5_features", dmV5Status(sc)},
	}
}

// dbManageV5Recommendation is _get_v5_savings_recommendation() over the
// status table.
func dbManageV5Recommendation(status jsonObj) jsonObj {
	disabled, enabled := []any{}, []any{}
	var total, additional, moderate int64
	recommendedOff := 0
	for _, kv := range status {
		info := kv.v.(jsonObj)
		get := func(k string) any { v, _ := jsonObjGet(info, k); return v }
		if get("enabled").(bool) {
			enabled = append(enabled, jsonObj{{"name", kv.k}, {"label", get("label")}})
			continue
		}
		impact := get("impact_pct").(int64)
		recommended := get("recommended").(bool)
		level := get("risk_level").(string)
		disabled = append(disabled, jsonObj{
			{"name", kv.k}, {"label", get("label")}, {"impact_pct", impact}, {"value", get("value")},
			{"risk_level", level}, {"recommended", recommended}, {"source", get("source")},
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
	return jsonObj{
		{"total_disabled_impact_pct", total},
		{"aggressive_impact_pct", aggressive},
		{"disabled_features", disabled},
		{"enabled_features", enabled},
		{"recommendation", text},
		{"has_savings_available", total > 0 || aggressive > 0},
		{"runtime_note", ""},
	}
}
