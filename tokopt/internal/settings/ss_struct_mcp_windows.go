//go:build windows

package settings

// ss_struct_mcp_windows.go: audit.count_mcp_tools_and_servers() with
// _mcp_read_json, _mcp_servers_from_blob and _mcp_plugin_config_paths
// (skills/token-optimizer/scripts/_measure/audit.py 6-439) and
// cache_policy._subagent_cache_managed_settings_path, as measure_components
// puts it into components["mcp_tools"]. Read-only.

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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
	if !SsStructExists(path) {
		return nil, false
	}
	if !SsStructIsFile(path) {
		*skipped = append(*skipped, pyx.JsonObj{{K: "path", V: path}, {K: "reason", V: "NotRegularFile"}})
		return nil, false
	}
	st := ssStructLoadJSON(path)
	switch st.state {
	case platform.JsonFileOK:
		return st.v, true
	case platform.JsonFileMissing:
		*skipped = append(*skipped, pyx.JsonObj{{K: "path", V: path}, {K: "reason", V: "FileNotFoundError"}})
	case platform.JsonFileNotRegular:
		*skipped = append(*skipped, pyx.JsonObj{{K: "path", V: path}, {K: "reason", V: "NotRegularFile"}})
	default:
		*skipped = append(*skipped, pyx.JsonObj{{K: "path", V: path}, {K: "reason", V: st.exc}})
	}
	return nil, false
}

// ssStructServersFromBlob is _mcp_servers_from_blob.
func ssStructServersFromBlob(blob any) []string {
	d, ok := blob.(pyx.JsonObj)
	if !ok {
		return nil
	}
	servers, _ := pyx.JsonObjGet(d, "mcpServers")
	if servers == nil {
		servers, _ = pyx.JsonObjGet(d, "mcp_servers")
	}
	if s, ok := servers.(pyx.JsonObj); ok {
		var out []string
		for _, kv := range s {
			if kv.K != "" {
				out = append(out, kv.K)
			}
		}
		return out
	}
	if servers != nil || len(d) == 0 {
		return nil
	}
	for _, kv := range d {
		v, ok := kv.V.(pyx.JsonObj)
		if !ok {
			return nil
		}
		hit := false
		for _, k := range ssStructServerDefKeys {
			if _, has := pyx.JsonObjGet(v, k); has {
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
		if kv.K != "" {
			out = append(out, kv.K)
		}
	}
	return out
}

// pluginConfigPaths is _mcp_plugin_config_paths(claude_dir, skipped, cwd).
func (m *ssStructM) pluginConfigPaths(skipped *[]any) []string {
	var paths []string
	data, ok := ssStructMcpReadJSON(filepath.Join(m.claude, "plugins", "installed_plugins.json"), skipped)
	d, isObj := data.(pyx.JsonObj)
	if !ok || !isObj {
		return paths
	}
	pv, _ := pyx.JsonObjGet(d, "plugins")
	plugins, ok := pv.(pyx.JsonObj)
	if !ok {
		return paths
	}
	var enabled pyx.JsonObj
	haveEnabled := false
	for _, sp := range []string{
		filepath.Join(m.claude, "settings.json"),
		filepath.Join(m.cwd, ".claude", "settings.json"),
		filepath.Join(m.cwd, ".claude", "settings.local.json"),
	} {
		s, ok := ssStructMcpReadJSON(sp, skipped)
		so, isObj := s.(pyx.JsonObj)
		if !ok || !isObj {
			continue
		}
		cand, _ := pyx.JsonObjGet(so, "enabledPlugins")
		if co, ok := cand.(pyx.JsonObj); ok {
			haveEnabled = true
			for _, kv := range co {
				enabled = quality.JsonObjSet(enabled, kv.K, kv.V)
			}
		}
	}
	seen := map[string]bool{}
	for _, kv := range plugins {
		installs, ok := kv.V.([]any)
		if !ok {
			continue
		}
		if haveEnabled {
			v, has := pyx.JsonObjGet(enabled, kv.K)
			if !has || !pyx.PtQTruthy(v) {
				continue
			}
		}
		for _, inst := range installs {
			io, ok := inst.(pyx.JsonObj)
			if !ok {
				continue
			}
			raw, _ := pyx.JsonObjGet(io, "installPath")
			if !pyx.PtQTruthy(raw) {
				continue
			}
			rs, isStr := raw.(string)
			if !isStr {
				SsStructRaiseNow("TypeError: Path()")
			}
			ip := SsStructPathlib(rs)
			if !filepath.IsAbs(ip) || !SsStructExists(ip) {
				continue
			}
			key := SsStructLower(platform.ResolveLoose(ip))
			if seen[key] {
				continue
			}
			seen[key] = true
			for _, rel := range []string{".mcp.json", `.claude-plugin\plugin.json`, "plugin.json"} {
				if c := ip + `\` + rel; SsStructExists(c) {
					paths = append(paths, c)
				}
			}
		}
	}
	return paths
}

var ssStructGitBashRe = pyx.LazyRe(`^/([A-Za-z])/(.*)$`)

// ssStructNormProjPath is count_mcp_tools_and_servers._norm_proj_path on Windows.
func ssStructNormProjPath(text string) string {
	t := strings.TrimRight(strings.ReplaceAll(text, `\`, "/"), "/")
	if !strings.Contains(t, "\n") {
		if g := ssStructGitBashRe().FindStringSubmatch(t); g != nil {
			t = g[1] + ":/" + g[2]
		}
	} else {
		pyx.PtQFail("project path with a newline")
	}
	return SsStructLower(t)
}

// mcpComponent is count_mcp_tools_and_servers() shaped as components["mcp_tools"].
func (m *ssStructM) mcpComponent() pyx.JsonObj {
	seenNames := map[string]bool{}
	var names []string
	scopes, sources := pyx.JsonObj{}, pyx.JsonObj{}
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
		scopes = quality.JsonObjSet(scopes, name, scope)
		sources = quality.JsonObjSet(sources, name, source)
	}
	drop := func(name string) {
		delete(seenNames, name)
		for i, n := range names {
			if n == name {
				names = append(names[:i:i], names[i+1:]...)
				break
			}
		}
		scopes = SsStructObjDel(scopes, name)
		sources = SsStructObjDel(sources, name)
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
		if d, ok := cjBlob.(pyx.JsonObj); ok {
			if projects, ok := SsStructObjVal(d, "projects").(pyx.JsonObj); ok {
				for _, kv := range projects {
					cfg, ok := kv.V.(pyx.JsonObj)
					if !ok {
						continue
					}
					servers, ok := SsStructObjVal(cfg, "mcpServers").(pyx.JsonObj)
					if !ok || len(servers) == 0 {
						continue
					}
					blocks++
					for _, s := range servers {
						if s.K != "" {
							add(s.K, "project", claudeJSON+":projects["+kv.K+"].mcpServers")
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
	var bestCfg pyx.JsonObj
	if d, ok := cjBlob.(pyx.JsonObj); cjOK && ok {
		if projects, ok := SsStructObjVal(d, "projects").(pyx.JsonObj); ok {
			cwdParts := ssStructNormProjPath(m.cwd)
			bestKey := ""
			haveBest := false
			for _, kv := range projects {
				cfg, ok := kv.V.(pyx.JsonObj)
				if !ok {
					continue
				}
				nk := ssStructNormProjPath(kv.K)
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
				if ms, ok := SsStructObjVal(bestCfg, "mcpServers").(pyx.JsonObj); ok {
					for _, kv := range ms {
						if kv.K != "" {
							other[kv.K] = true
						}
					}
				}
				if dl, ok := SsStructObjVal(bestCfg, "disabledMcpServers").([]any); ok {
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
			d, ok := blob.(pyx.JsonObj)
			if !ok {
				return
			}
			if l, ok := SsStructObjVal(d, "disabledMcpjsonServers").([]any); ok {
				for _, x := range l {
					if s, ok := x.(string); ok && s != "" {
						disabledJ[s] = true
					}
				}
			}
			if l, ok := SsStructObjVal(d, "enabledMcpjsonServers").([]any); ok {
				for _, x := range l {
					if s, ok := x.(string); ok && s != "" {
						enabledJ[s] = true
					}
				}
			}
			if f, ok := SsStructObjVal(d, "enableAllProjectMcpServers").(bool); ok {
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
		pd, _ := m.e.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		v, _ := ssStructMcpReadJSON(filepath.Join(SsStructPathlib(pd), "ClaudeCode", "managed-settings.json"), &skipped)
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
	if v, _ := m.e.Getenv("CLAUDE_CODE_DISABLE_MCP_DEFERRED"); v == "1" {
		per, mode = 150, "eager"
	}
	return pyx.JsonObj{
		{K: "server_count", V: int64(len(names))},
		{K: "server_names", V: ssStructStrList(names)},
		{K: "server_scopes", V: scopes},
		{K: "server_sources", V: sources},
		{K: "disabled_for_project", V: disabledFor},
		{K: "pending_project_approval", V: pending},
		{K: "sources_read", V: read},
		{K: "sources_skipped", V: skipped},
		{K: "account_connectors", V: pyx.JsonObj{{K: "count", V: nil}, {K: "status", V: "NOT MEASURED"}, {K: "note", V: ssStructConnectorsNote}}},
		{K: "server_instructions", V: pyx.JsonObj{{K: "status", V: "NOT MEASURED"}, {K: "note", V: ssStructInstructionsNote}}},
		{K: "tool_count_estimate", V: tools},
		{K: "tokens", V: tools * per},
		{K: "loading_mode", V: mode},
		{K: "note", V: "~" + strconv.FormatInt(per, 10) + " tokens/tool (" + mode + " loading), tool surface only; " +
			"server instructions and account connectors NOT MEASURED; local config only"},
	}
}

func SsStructObjVal(d pyx.JsonObj, k string) any { v, _ := pyx.JsonObjGet(d, k); return v }

// SsStructObjDel is d.pop(k, None).
func SsStructObjDel(d pyx.JsonObj, k string) pyx.JsonObj {
	for i, kv := range d {
		if kv.K == k {
			return append(d[:i:i], d[i+1:]...)
		}
	}
	return d
}
