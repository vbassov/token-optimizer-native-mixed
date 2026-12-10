//go:build windows

package main

// ss_struct_mcp_windows.go: audit.count_mcp_tools_and_servers() with
// _mcp_read_json, _mcp_servers_from_blob and _mcp_plugin_config_paths
// (skills/token-optimizer/scripts/_measure/audit.py 6-439) and
// cache_policy._subagent_cache_managed_settings_path, as measure_components
// puts it into components["mcp_tools"]. Read-only.

import (
	"path/filepath"
	"strconv"
	"strings"
)

var ssStructKnownToolCounts = map[string]int64{
	"brightdata": 4, "claude-in-chrome": 20, "exa": 3, "tavily": 5,
	"memory": 8, "memory-semantic": 11, "context7": 2, "perplexity-ask": 1,
}

var ssStructServerDefKeys = []string{"command", "url", "httpUrl", "type", "args", "transport"}

const (
	ssStructConnectorsNote = "Account-level connectors (Gmail, Google Drive, Google Calendar, Notion, ...) " +
		"are provisioned server-side at claude.ai and appear in NO local config file. " +
		"They are NOT counted in server_count and NOT estimated. Eagerly loaded " +
		"connector tool schemas enter the context the same way and are likewise " +
		"absent from every local file, so they are NOT estimated either."
	ssStructInstructionsNote = "Each MCP server can supply an `instructions` block at handshake time " +
		"(Claude Code caps it at 2 KB of text, ~500 tokens). Instructions live in " +
		"the server's runtime response, not in any local config file, so they are " +
		"NOT counted in the MCP estimate. The MCP line is the tool surface only."
)

// mcpReadJSON is _mcp_read_json(path, skipped): (value, ok) where ok=false is None.
func ssStructMcpReadJSON(path string, skipped *[]any) (any, bool) {
	if !ssStructExists(path) {
		return nil, false
	}
	if !ssStructIsFile(path) {
		*skipped = append(*skipped, jsonObj{{"path", path}, {"reason", "NotRegularFile"}})
		return nil, false
	}
	st := ssStructLoadJSON(path)
	switch st.state {
	case jsonFileOK:
		return st.v, true
	case jsonFileMissing:
		*skipped = append(*skipped, jsonObj{{"path", path}, {"reason", "FileNotFoundError"}})
	case jsonFileNotRegular:
		*skipped = append(*skipped, jsonObj{{"path", path}, {"reason", "NotRegularFile"}})
	default:
		*skipped = append(*skipped, jsonObj{{"path", path}, {"reason", st.exc}})
	}
	return nil, false
}

// ssStructServersFromBlob is _mcp_servers_from_blob.
func ssStructServersFromBlob(blob any) []string {
	d, ok := blob.(jsonObj)
	if !ok {
		return nil
	}
	servers, _ := jsonObjGet(d, "mcpServers")
	if servers == nil {
		servers, _ = jsonObjGet(d, "mcp_servers")
	}
	if s, ok := servers.(jsonObj); ok {
		var out []string
		for _, kv := range s {
			if kv.k != "" {
				out = append(out, kv.k)
			}
		}
		return out
	}
	if servers != nil || len(d) == 0 {
		return nil
	}
	for _, kv := range d {
		v, ok := kv.v.(jsonObj)
		if !ok {
			return nil
		}
		hit := false
		for _, k := range ssStructServerDefKeys {
			if _, has := jsonObjGet(v, k); has {
				hit = true
				break
			}
		}
		if !hit {
			return nil
		}
	}
	var out []string
	for _, kv := range d {
		if kv.k != "" {
			out = append(out, kv.k)
		}
	}
	return out
}

// pluginConfigPaths is _mcp_plugin_config_paths(claude_dir, skipped, cwd).
func (m *ssStructM) pluginConfigPaths(skipped *[]any) []string {
	var paths []string
	data, ok := ssStructMcpReadJSON(filepath.Join(m.claude, "plugins", "installed_plugins.json"), skipped)
	d, isObj := data.(jsonObj)
	if !ok || !isObj {
		return paths
	}
	pv, _ := jsonObjGet(d, "plugins")
	plugins, ok := pv.(jsonObj)
	if !ok {
		return paths
	}
	var enabled jsonObj
	haveEnabled := false
	for _, sp := range []string{
		filepath.Join(m.claude, "settings.json"),
		filepath.Join(m.cwd, ".claude", "settings.json"),
		filepath.Join(m.cwd, ".claude", "settings.local.json"),
	} {
		s, ok := ssStructMcpReadJSON(sp, skipped)
		so, isObj := s.(jsonObj)
		if !ok || !isObj {
			continue
		}
		cand, _ := jsonObjGet(so, "enabledPlugins")
		if co, ok := cand.(jsonObj); ok {
			haveEnabled = true
			for _, kv := range co {
				enabled = jsonObjSet(enabled, kv.k, kv.v)
			}
		}
	}
	seen := map[string]bool{}
	for _, kv := range plugins {
		installs, ok := kv.v.([]any)
		if !ok {
			continue
		}
		if haveEnabled {
			v, has := jsonObjGet(enabled, kv.k)
			if !has || !ptQTruthy(v) {
				continue
			}
		}
		for _, inst := range installs {
			io, ok := inst.(jsonObj)
			if !ok {
				continue
			}
			raw, _ := jsonObjGet(io, "installPath")
			if !ptQTruthy(raw) {
				continue
			}
			rs, isStr := raw.(string)
			if !isStr {
				ssStructRaiseNow("TypeError: Path()")
			}
			ip := ssStructPathlib(rs)
			if !filepath.IsAbs(ip) || !ssStructExists(ip) {
				continue
			}
			key := ssStructLower(resolveLoose(ip))
			if seen[key] {
				continue
			}
			seen[key] = true
			for _, rel := range []string{".mcp.json", `.claude-plugin\plugin.json`, "plugin.json"} {
				if c := ip + `\` + rel; ssStructExists(c) {
					paths = append(paths, c)
				}
			}
		}
	}
	return paths
}

var ssStructGitBashRe = lazyRe(`^/([A-Za-z])/(.*)$`)

// ssStructNormProjPath is count_mcp_tools_and_servers._norm_proj_path on Windows.
func ssStructNormProjPath(text string) string {
	t := strings.TrimRight(strings.ReplaceAll(text, `\`, "/"), "/")
	if !strings.Contains(t, "\n") {
		if g := ssStructGitBashRe().FindStringSubmatch(t); g != nil {
			t = g[1] + ":/" + g[2]
		}
	} else {
		ptQFail("project path with a newline")
	}
	return ssStructLower(t)
}

// mcpComponent is count_mcp_tools_and_servers() shaped as components["mcp_tools"].
func (m *ssStructM) mcpComponent() jsonObj {
	seenNames := map[string]bool{}
	var names []string
	scopes, sources := jsonObj{}, jsonObj{}
	mcpjson, other := map[string]bool{}, map[string]bool{}
	read := []any{}
	skipped := []any{}
	var blocks int64
	add := func(name, scope, source string) {
		if seenNames[name] {
			return
		}
		seenNames[name] = true
		names = append(names, name)
		scopes = jsonObjSet(scopes, name, scope)
		sources = jsonObjSet(sources, name, source)
	}
	drop := func(name string) {
		delete(seenNames, name)
		for i, n := range names {
			if n == name {
				names = append(names[:i:i], names[i+1:]...)
				break
			}
		}
		scopes = ssStructObjDel(scopes, name)
		sources = ssStructObjDel(sources, name)
	}

	claudeJSON := filepath.Join(m.home, ".claude.json")
	cjBlob, cjOK := ssStructMcpReadJSON(claudeJSON, &skipped)
	if cjOK {
		read = append(read, claudeJSON)
		top := ssStructServersFromBlob(cjBlob)
		for _, n := range top {
			other[n] = true
		}
		for _, n := range top {
			add(n, "user", claudeJSON+":mcpServers")
		}
		if d, ok := cjBlob.(jsonObj); ok {
			if projects, ok := ssStructObjVal(d, "projects").(jsonObj); ok {
				for _, kv := range projects {
					cfg, ok := kv.v.(jsonObj)
					if !ok {
						continue
					}
					servers, ok := ssStructObjVal(cfg, "mcpServers").(jsonObj)
					if !ok || len(servers) == 0 {
						continue
					}
					blocks++
					for _, s := range servers {
						if s.k != "" {
							add(s.k, "project", claudeJSON+":projects["+kv.k+"].mcpServers")
						}
					}
				}
			}
		}
	}

	projectMCP := filepath.Join(m.cwd, ".mcp.json")
	for _, fs := range []struct{ path, scope string }{
		{filepath.Join(m.claude, "settings.json"), "user"},
		{projectMCP, "project"},
		{filepath.Join(m.cwd, ".claude", "settings.json"), "project"},
	} {
		blob, ok := ssStructMcpReadJSON(fs.path, &skipped)
		if !ok {
			continue
		}
		read = append(read, fs.path)
		ns := ssStructServersFromBlob(blob)
		for _, n := range ns {
			if fs.path == projectMCP {
				mcpjson[n] = true
			} else {
				other[n] = true
			}
		}
		for _, n := range ns {
			add(n, fs.scope, fs.path+":mcpServers")
		}
	}

	for _, cp := range m.pluginConfigPaths(&skipped) {
		blob, ok := ssStructMcpReadJSON(cp, &skipped)
		if !ok {
			continue
		}
		ns := ssStructServersFromBlob(blob)
		if len(ns) == 0 {
			continue
		}
		read = append(read, cp)
		for _, n := range ns {
			other[n] = true
		}
		for _, n := range ns {
			add(n, "plugin", cp+":mcpServers")
		}
	}

	disabledFor := []any{}
	pending := []any{}
	var bestCfg jsonObj
	if d, ok := cjBlob.(jsonObj); cjOK && ok {
		if projects, ok := ssStructObjVal(d, "projects").(jsonObj); ok {
			cwdParts := ssStructNormProjPath(m.cwd)
			bestKey := ""
			haveBest := false
			for _, kv := range projects {
				cfg, ok := kv.v.(jsonObj)
				if !ok {
					continue
				}
				nk := ssStructNormProjPath(kv.k)
				if nk == "" || cwdParts == "" {
					continue
				}
				if cwdParts == nk || strings.HasPrefix(cwdParts, nk+"/") {
					if !haveBest || len(nk) > len(bestKey) {
						bestKey, haveBest, bestCfg = nk, true, cfg
					}
				}
			}
			if bestCfg != nil {
				if ms, ok := ssStructObjVal(bestCfg, "mcpServers").(jsonObj); ok {
					for _, kv := range ms {
						if kv.k != "" {
							other[kv.k] = true
						}
					}
				}
				if dl, ok := ssStructObjVal(bestCfg, "disabledMcpServers").([]any); ok {
					for _, x := range dl {
						if s, ok := x.(string); ok && s != "" && seenNames[s] {
							drop(s)
							disabledFor = append(disabledFor, s)
						}
					}
				}
			}
		}
	}

	only := map[string]bool{}
	for n := range mcpjson {
		if !other[n] {
			only[n] = true
		}
	}
	if len(only) > 0 {
		disabledJ, enabledJ := map[string]bool{}, map[string]bool{}
		var enableAll *bool
		collect := func(blob any) {
			d, ok := blob.(jsonObj)
			if !ok {
				return
			}
			if l, ok := ssStructObjVal(d, "disabledMcpjsonServers").([]any); ok {
				for _, x := range l {
					if s, ok := x.(string); ok && s != "" {
						disabledJ[s] = true
					}
				}
			}
			if l, ok := ssStructObjVal(d, "enabledMcpjsonServers").([]any); ok {
				for _, x := range l {
					if s, ok := x.(string); ok && s != "" {
						enabledJ[s] = true
					}
				}
			}
			if f, ok := ssStructObjVal(d, "enableAllProjectMcpServers").(bool); ok {
				enableAll = &f
			}
		}
		for _, sp := range []string{
			filepath.Join(m.claude, "settings.json"),
			filepath.Join(m.cwd, ".claude", "settings.json"),
			filepath.Join(m.cwd, ".claude", "settings.local.json"),
		} {
			v, _ := ssStructMcpReadJSON(sp, &skipped)
			collect(v)
		}
		if bestCfg != nil {
			collect(bestCfg)
		}
		pd, _ := m.e.env("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		v, _ := ssStructMcpReadJSON(filepath.Join(ssStructPathlib(pd), "ClaudeCode", "managed-settings.json"), &skipped)
		collect(v)
		approveAll := enableAll != nil && *enableAll
		for _, n := range append([]string(nil), names...) {
			if !only[n] {
				continue
			}
			if disabledJ[n] {
				drop(n)
				disabledFor = append(disabledFor, n)
			} else if !approveAll && !enabledJ[n] {
				drop(n)
				pending = append(pending, n)
			}
		}
	}

	var tools int64
	for _, n := range names {
		if c, ok := ssStructKnownToolCounts[n]; ok {
			tools += c
		} else {
			tools += 10
		}
	}
	per, mode := int64(15), "deferred"
	if v, _ := m.e.env("CLAUDE_CODE_DISABLE_MCP_DEFERRED"); v == "1" {
		per, mode = 150, "eager"
	}
	return jsonObj{
		{"server_count", int64(len(names))},
		{"server_names", ssStructStrList(names)},
		{"server_scopes", scopes},
		{"server_sources", sources},
		{"disabled_for_project", disabledFor},
		{"pending_project_approval", pending},
		{"sources_read", read},
		{"sources_skipped", skipped},
		{"account_connectors", jsonObj{{"count", nil}, {"status", "NOT MEASURED"}, {"note", ssStructConnectorsNote}}},
		{"server_instructions", jsonObj{{"status", "NOT MEASURED"}, {"note", ssStructInstructionsNote}}},
		{"tool_count_estimate", tools},
		{"tokens", tools * per},
		{"loading_mode", mode},
		{"note", "~" + strconv.FormatInt(per, 10) + " tokens/tool (" + mode + " loading), tool surface only; " +
			"server instructions and account connectors NOT MEASURED; local config only"},
	}
}

func ssStructObjVal(d jsonObj, k string) any { v, _ := jsonObjGet(d, k); return v }

// ssStructObjDel is d.pop(k, None).
func ssStructObjDel(d jsonObj, k string) jsonObj {
	for i, kv := range d {
		if kv.k == k {
			return append(d[:i:i], d[i+1:]...)
		}
	}
	return d
}
