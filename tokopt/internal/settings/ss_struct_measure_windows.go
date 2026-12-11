//go:build windows

package settings

// ss_struct_measure_windows.go: audit.measure_components()
// (skills/token-optimizer/scripts/_measure/audit.py 655-1154) and what it
// calls: _has_paths_frontmatter, _detect_imports, _get_frontmatter_description_length,
// _scan_plugin_skills_and_commands (audit.py 442-652); runtime.py
// estimate_tokens_from_file / _frontmatter, count_lines, resolve_real_path,
// _project_claude_dir, _skill_scan_dirs, _agent_scan_dirs,
// _encode_project_dir_name, _unvirtualize_msix_path, find_projects_dir,
// _real_account_home, _same_path; project_md_walk.homes / is_home;
// lifecycle._settings_env_value / _resolve_settings_value / _is_plugin_installed.
// count_mcp_tools_and_servers is in ss_struct_mcp_windows.go.
//
// Read-only. An exception measure_components lets escape is dbcore.SsStructRaise
// (both callers swallow it).

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

// ssStructM is the facade state measure_components reads.
type ssStructM struct {
	c      *SsCtx
	e      *platform.Env
	claude string // CLAUDE_DIR
	home   string // HOME (Path.home())
	cwd    string // Path.cwd()

	verbose []any // skill_frontmatter_quality.verbose_skills, collected by skills()
}

// ssStructRealHome is runtime._real_account_home() ("" for None).
var ssStructRealHome = func() string {
	p, err := windows.KnownFolderPath(windows.FOLDERID_Profile, 0)
	if err != nil {
		return ""
	}
	return p
}

// NewSSStructM: nil when Path.cwd() raises (measure_components raises then).
func NewSSStructM(c *SsCtx) *ssStructM {
	if c.Env.Cwd == "" {
		return nil
	}
	home, _ := platform.UserHome()
	if home == "" {
		pyx.PtQFail("Path.home() without USERPROFILE")
	}
	return &ssStructM{c: c, e: c.Env, claude: c.Env.ClaudeDir, home: SsStructPathlib(home), cwd: c.Env.Cwd}
}

const ssStructClaudeMDOverhead = 75

// ssStructComp is one measured file component.
func ssStructFileComp(path string, exists bool, tokens int64) pyx.JsonObj {
	return pyx.JsonObj{{K: "path", V: path}, {K: "exists", V: exists}, {K: "tokens", V: tokens}, {K: "lines", V: ssStructCountLines(path)}}
}

// measure is measure_components().
func (m *ssStructM) Measure() pyx.JsonObj {
	comps := pyx.JsonObj{}
	seen := map[string]bool{}
	realKey := func(p string) string { return SsStructLower(platform.ResolveLoose(p)) }

	for _, nm := range []struct{ name, path string }{
		{"claude_md_global", filepath.Join(m.claude, "CLAUDE.md")},
		{"claude_md_home", filepath.Join(m.home, "CLAUDE.md")},
	} {
		real := realKey(nm.path)
		if seen[real] {
			comps = quality.JsonObjSet(comps, nm.name, pyx.JsonObj{{K: "path", V: nm.path}, {K: "exists", V: false}, {K: "tokens", V: int64(0)},
				{K: "lines", V: int64(0)}, {K: "note", V: "duplicate (symlink)"}})
			continue
		}
		exists := SsStructExists(nm.path)
		if exists {
			seen[real] = true
		}
		raw := SsStructTokensFromFile(nm.path)
		tok := raw
		if exists && raw > 0 {
			tok = raw + ssStructClaudeMDOverhead
		}
		comps = quality.JsonObjSet(comps, nm.name, ssStructFileComp(nm.path, exists, tok))
	}

	// Project CLAUDE.md files in cwd and up to three parents.
	homes := []string{m.home}
	if real := ssStructRealHome(); real != "" {
		homes = append(homes, SsStructPathlib(real))
	}
	walk := append([]string{m.cwd}, ssStructPureParents(m.cwd)...)
	if len(walk) > 4 {
		walk = walk[:4]
	}
	for _, parent := range walk {
		isHome := false
		for _, h := range homes {
			if ssStructPathKey(parent) == ssStructPathKey(h) || ssStructSamePath(parent, h) {
				isHome = true
				break
			}
		}
		if isHome {
			continue
		}
		name := quality.PtQPathName(parent)
		for _, cand := range []struct{ key, path string }{
			{"claude_md_project_" + name, filepath.Join(parent, "CLAUDE.md")},
			{"claude_md_project_" + name + "_dotclaude", filepath.Join(parent, ".claude", "CLAUDE.md")},
		} {
			if !SsStructExists(cand.path) {
				continue
			}
			real := realKey(cand.path)
			if seen[real] {
				continue
			}
			seen[real] = true
			raw := SsStructTokensFromFile(cand.path)
			tok := raw
			if raw > 0 {
				tok = raw + ssStructClaudeMDOverhead
			}
			comps = quality.JsonObjSet(comps, cand.key, ssStructFileComp(cand.path, true, tok))
		}
	}

	// MEMORY.md: the HOME project, then a confident cwd match.
	projectsBase := filepath.Join(m.claude, "projects")
	homeProject := UpsEncodeProjectDir(m.home)
	cands := []string{filepath.Join(projectsBase, homeProject, "memory", "MEMORY.md")}
	if pd, ok := m.FindProjectsDir(false); ok && quality.PtQPathName(pd) != homeProject {
		cands = append(cands, filepath.Join(pd, "memory", "MEMORY.md"))
	}
	mem := pyx.JsonObj{{K: "path", V: ""}, {K: "exists", V: false}, {K: "tokens", V: int64(0)}, {K: "lines", V: int64(0)}}
	for _, cand := range cands {
		if SsStructExists(cand) {
			mem = pyx.JsonObj{{K: "path", V: cand}, {K: "exists", V: true}, {K: "tokens", V: SsStructTokensFromFile(cand)}, {K: "lines", V: ssStructCountLines(cand)}}
			break
		}
	}
	comps = quality.JsonObjSet(comps, "memory_md", mem)

	m.skills(&comps)
	m.agents(&comps)
	m.commands(&comps)
	m.pluginComponents(&comps)
	comps = quality.JsonObjSet(comps, "mcp_tools", m.mcpComponent())
	m.settingsComponents(&comps)
	return comps
}

// ---- project dirs ----------------------------------------------------------------------------

// findProjectsDir is runtime.find_projects_dir(allow_mtime_guess=guess)
// without a payload cwd or transcript.
func (m *ssStructM) FindProjectsDir(guess bool) (string, bool) {
	base := filepath.Join(m.claude, "projects")
	if !SsStructExists(base) {
		return "", false
	}
	bases := []string{m.cwd}
	if v, _ := m.e.Getenv("CLAUDE_PROJECT_DIR"); v != "" {
		bases = append(bases, v)
	}
	for _, b := range bases {
		texts := []string{SsStructUnvirtualize(b)}
		if raw := b; raw != texts[0] {
			texts = append(texts, raw)
		}
		for _, text := range texts {
			if p := filepath.Join(base, UpsEncodeProjectDir(text)); SsStructExists(p) {
				return p, true
			}
			// PureWindowsPath and WindowsPath parse alike on Windows.
			parents := ssStructPureParents(text)
			if len(parents) > 5 {
				parents = parents[:5]
			}
			for _, par := range parents {
				if p := filepath.Join(base, UpsEncodeProjectDir(par)); SsStructExists(p) {
					return p, true
				}
			}
		}
	}
	if !guess {
		return "", false
	}
	names, ok := SsStructListDir(base)
	if !ok {
		SsStructRaiseNow("OSError: iterdir")
	}
	best, bestM, have := "", 0.0, false
	for _, n := range names {
		p := filepath.Join(base, n)
		if !SsStructIsDir(p) {
			continue
		}
		mt := 0.0
		if st, err := os.Stat(p); err == nil {
			mt = ssStructMtime(st)
		}
		if !have || mt > bestM {
			best, bestM, have = p, mt, true
		}
	}
	if !have {
		return "", false
	}
	m.c.Warn("  [Warning] Could not match cwd to project dir. Using most recent: " + quality.PtQPathName(best) + "\n")
	return best, true
}

// projectClaudeDir is runtime._project_claude_dir() ("" for None).
func (m *ssStructM) projectClaudeDir() string {
	p := filepath.Join(m.cwd, ".claude")
	if SsStructIsDir(p) && !SsStructIsLink(p) {
		return p
	}
	return ""
}

// scanDirs is _skill_scan_dirs / _agent_scan_dirs.
func (m *ssStructM) scanDirs(sub string) []string {
	dirs := []string{filepath.Join(m.claude, sub)}
	if proj := m.projectClaudeDir(); proj != "" {
		if SsStructLower(platform.ResolveLoose(proj)) != SsStructLower(platform.ResolveLoose(m.claude)) {
			dirs = append(dirs, filepath.Join(proj, sub))
		}
	}
	return dirs
}

// ---- skills / agents / commands ----------------------------------------------------------

// ssStructDescLength is audit._get_frontmatter_description_length.
func ssStructDescLength(p string) int64 {
	s, ok := SsStructReadText(p)
	if !ok {
		return 0
	}
	s = pyx.RuneHead(s, 8192)
	fm, ok := ssStructFrontmatter(s)
	if !ok {
		return 0
	}
	lines := strings.Split(fm, "\n")
	var total int64
	for _, target := range []string{"description:", "when_to_use:"} {
		text := ""
		inField := false
		for _, line := range lines {
			if strings.HasPrefix(line, target) {
				value := pyx.StripSpace(line[len(target):])
				switch value {
				case "|", ">", "|+", "|-", ">+", ">-":
					inField = true
					continue
				}
				switch {
				case strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`) && len(value) >= 2:
					text = value[1 : len(value)-1]
				case strings.HasPrefix(value, `'`) && strings.HasSuffix(value, `'`) && len(value) >= 2:
					text = value[1 : len(value)-1]
				case value == `"` || value == `'`:
					text = "" // value[1:-1] of a single quote
				default:
					text = value
				}
				break
			} else if inField {
				if line != "" && (line[0] == ' ' || line[0] == '\t') {
					text += pyx.StripSpace(line) + " "
				} else {
					break
				}
			}
		}
		total += int64(utf8.RuneCountInString(pyx.StripSpace(text)))
	}
	return total
}

func ssStructStrList(xs []string) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

// skillDetail is the per-skill detail block of measure_components.
func ssStructSkillDetail(item, name string, fmTokens, descLen int64, nameToDir, dirToName *pyx.JsonObj) pyx.JsonObj {
	d := pyx.JsonObj{{K: "name", V: name}, {K: "frontmatter_tokens", V: fmTokens}, {K: "description_chars", V: descLen}}
	if names, ok := SsStructListDir(item); ok {
		var kids []string
		for _, n := range names {
			if !strings.HasPrefix(n, ".") {
				kids = append(kids, n)
			}
		}
		d = append(d, pyx.JsonKV{K: "files", V: ssStructStrList(ssStructSortCodepoint(kids))})
	} else {
		d = append(d, pyx.JsonKV{K: "files", V: []any{}})
	}
	content, ok := ssStructReadStrictHead(filepath.Join(item, "SKILL.md"), 4000)
	if !ok {
		return d
	}
	if fm, ok := ssStructFrontmatter(content); ok {
		lines := strings.Split(fm, "\n")
		for _, line := range lines {
			stripped := pyx.StripSpace(line)
			if strings.HasPrefix(stripped, "name:") {
				fmName := strings.Trim(strings.Trim(pyx.StripSpace(stripped[5:]), `"`), `'`)
				if fmName != "" && fmName != name {
					d = quality.JsonObjSet(d, "skill_name", fmName)
					*nameToDir = quality.JsonObjSet(*nameToDir, fmName, name)
					*dirToName = quality.JsonObjSet(*dirToName, name, fmName)
				}
			} else if strings.HasPrefix(stripped, "description:") {
				desc := pyx.StripSpace(strings.Trim(strings.Trim(pyx.StripSpace(stripped[12:]), "|"), ">"))
				if desc == "" {
					at := 0
					for i, l := range lines {
						if l == line {
							at = i
							break
						}
					}
					var parts []string
					for _, dl := range lines[at+1:] {
						if dl != "" && (dl[0] == ' ' || dl[0] == '\t') {
							parts = append(parts, pyx.StripSpace(dl))
						} else {
							break
						}
					}
					desc = strings.Join(parts, " ")
				}
				d = quality.JsonObjSet(d, "description", pyx.RuneHead(desc, 200))
			}
		}
	}
	if _, has := pyx.JsonObjGet(d, "description"); !has {
		for _, line := range strings.Split(content, "\n") {
			stripped := pyx.StripSpace(line)
			if stripped != "" && !strings.HasPrefix(stripped, "#") && !strings.HasPrefix(stripped, "---") {
				d = quality.JsonObjSet(d, "description", pyx.RuneHead(stripped, 200))
				break
			}
		}
	}
	return d
}

// ssStructSortCodepoint is sorted() of str names.
func ssStructSortCodepoint(xs []string) []string {
	out := append([]string(nil), xs...)
	sort.Strings(out) // UTF-8 byte order is code point order
	return out
}

func (m *ssStructM) skills(comps *pyx.JsonObj) {
	var count, tokens int64
	var names []string
	var verbose []any
	detail := pyx.JsonObj{}
	nameToDir, dirToName := pyx.JsonObj{}, pyx.JsonObj{}
	for _, sdir := range m.scanDirs("skills") {
		if !SsStructExists(sdir) {
			continue
		}
		kids, ok := SsStructListDir(sdir)
		if !ok {
			SsStructRaiseNow("OSError: iterdir skills")
		}
		for _, n := range ssStructSortNames(kids) {
			item := filepath.Join(sdir, n)
			skillMD := filepath.Join(item, "SKILL.md")
			if !SsStructIsDir(item) || !SsStructExists(skillMD) {
				continue
			}
			count++
			names = append(names, n)
			fm := SsStructTokensFromFrontmatter(skillMD)
			tokens += fm
			desc := ssStructDescLength(skillMD)
			if desc > 1536 {
				verbose = append(verbose, pyx.JsonObj{{K: "name", V: n}, {K: "description_chars", V: desc}, {K: "truncated", V: true}})
			} else if desc > 200 {
				verbose = append(verbose, pyx.JsonObj{{K: "name", V: n}, {K: "description_chars", V: desc}, {K: "truncated", V: false}})
			}
			detail = quality.JsonObjSet(detail, n, ssStructSkillDetail(item, n, fm, desc, &nameToDir, &dirToName))
		}
	}
	*comps = quality.JsonObjSet(*comps, "skills", pyx.JsonObj{{K: "count", V: count}, {K: "tokens", V: tokens}, {K: "names", V: ssStructStrList(names)},
		{K: "name_to_dir", V: nameToDir}, {K: "dir_to_name", V: dirToName}})
	*comps = quality.JsonObjSet(*comps, "skills_detail", detail)
	if verbose == nil {
		verbose = []any{}
	}
	m.verbose = verbose
}

func (m *ssStructM) agents(comps *pyx.JsonObj) {
	var count, tokens int64
	var names []string
	for _, adir := range m.scanDirs("agents") {
		if !SsStructExists(adir) {
			continue
		}
		kids, ok := SsStructListDir(adir)
		if !ok {
			continue // OSError caught
		}
		for _, n := range ssStructSortNames(kids) {
			p := filepath.Join(adir, n)
			if SsStructIsFile(p) && ssStructSuffix(n) == ".md" {
				count++
				names = append(names, platform.PathStem(n))
				tokens += SsStructTokensFromFrontmatter(p)
			}
		}
	}
	*comps = quality.JsonObjSet(*comps, "agents", pyx.JsonObj{{K: "count", V: count}, {K: "tokens", V: tokens}, {K: "names", V: ssStructStrList(names)}})
}

// ssStructGlobMDNames is sorted(dir.glob("*.md")) names (errors: nothing).
func ssStructGlobMDNames(dir string) []string {
	kids, ok := SsStructListDir(dir)
	if !ok {
		return nil
	}
	var out []string
	for _, n := range kids {
		if ssStructGlobMD(n) {
			out = append(out, n)
		}
	}
	return ssStructSortNames(out)
}

func (m *ssStructM) commands(comps *pyx.JsonObj) {
	var count, tokens int64
	var names []string
	dir := filepath.Join(m.claude, "commands")
	if SsStructExists(dir) {
		if !SsStructIsDir(dir) {
			pyx.PtQFail("commands is not a directory")
		}
		for _, n := range ssStructGlobMDNames(dir) {
			count++
			names = append(names, platform.PathStem(n))
			tokens += SsStructTokensFromFrontmatter(filepath.Join(dir, n))
		}
		kids, ok := SsStructListDir(dir)
		if !ok {
			SsStructRaiseNow("OSError: iterdir commands")
		}
		for _, sub := range ssStructSortNames(kids) {
			sp := filepath.Join(dir, sub)
			if !SsStructIsDir(sp) {
				continue
			}
			for _, n := range ssStructGlobMDNames(sp) {
				count++
				names = append(names, sub+"/"+platform.PathStem(n))
				tokens += SsStructTokensFromFrontmatter(filepath.Join(sp, n))
			}
		}
	}
	*comps = quality.JsonObjSet(*comps, "commands", pyx.JsonObj{{K: "count", V: count}, {K: "tokens", V: tokens}, {K: "names", V: ssStructStrList(names)}})
}

// ---- plugin skills and commands --------------------------------------------------------------

// pluginComponents is _scan_plugin_skills_and_commands + its two components.
func (m *ssStructM) pluginComponents(comps *pyx.JsonObj) {
	var skillCount, skillTokens, cmdCount, cmdTokens int64
	skillNames, cmdNames, found, skipped := []any{}, []any{}, []any{}, []any{}
	dupes := pyx.JsonObj{}
	suspicious := []any{}
	emit := func() {
		*comps = quality.JsonObjSet(*comps, "plugin_skills", pyx.JsonObj{{K: "count", V: skillCount}, {K: "tokens", V: skillTokens},
			{K: "names", V: skillNames}, {K: "plugins", V: found}, {K: "disabled_plugins", V: skipped},
			{K: "duplicate_skills", V: dupes}, {K: "suspicious_paths", V: suspicious}})
		*comps = quality.JsonObjSet(*comps, "plugin_commands", pyx.JsonObj{{K: "count", V: cmdCount}, {K: "tokens", V: cmdTokens}, {K: "names", V: cmdNames}})
	}
	registry := filepath.Join(m.claude, "plugins", "installed_plugins.json")
	if !SsStructExists(registry) {
		emit()
		return
	}
	reg := ssStructLoadJSON(registry)
	switch reg.state {
	case platform.JsonFileBadUTF8:
		SsStructRaiseNow("UnicodeDecodeError")
	case platform.JsonFileOK:
	default:
		emit()
		return
	}
	pv := SsStructGet(reg.v, "plugins")
	if !pyx.PtQTruthy(pv) {
		pv = pyx.JsonObj{}
	}
	plugins, ok := pv.(pyx.JsonObj)
	if !ok {
		emit()
		return
	}
	var enabled any
	haveEnabled := false
	settingsPath := filepath.Join(m.claude, "settings.json")
	if SsStructIsFile(settingsPath) {
		st := ssStructLoadJSON(settingsPath)
		switch st.state {
		case platform.JsonFileBadUTF8:
			SsStructRaiseNow("UnicodeDecodeError")
		case platform.JsonFileOK:
			enabled = SsStructGet(st.v, "enabledPlugins")
			haveEnabled = enabled != nil
		}
	}
	seen := map[string]bool{}
	sources := pyx.JsonObj{} // "plugin:skill" -> []any of install paths
	for _, kv := range plugins {
		installs, ok := kv.V.([]any)
		if !ok {
			continue
		}
		pluginName, _, _ := strings.Cut(kv.K, "@")
		if pluginName == "" {
			pluginName = kv.K
		}
		if haveEnabled && !pyx.PtQTruthy(ssStructGetDef(enabled, kv.K, false)) {
			skipped = append(skipped, pluginName)
			continue
		}
		for _, inst := range installs {
			raw := SsStructGet(inst, "installPath")
			if !pyx.PtQTruthy(raw) {
				continue
			}
			rawS, isStr := raw.(string)
			if !isStr {
				SsStructRaiseNow("TypeError: Path()")
			}
			ip := SsStructPathlib(rawS)
			if !filepath.IsAbs(ip) || !SsStructExists(ip) {
				continue
			}
			resolved := platform.ResolveLoose(ip)
			key := SsStructLower(resolved)
			if seen[key] {
				continue
			}
			seen[key] = true
			if !ssStructAnyHas(found, pluginName) {
				found = append(found, pluginName)
			}
			if strings.Contains(resolved, "/node_modules/") {
				suspicious = append(suspicious, pyx.JsonObj{{K: "path", V: resolved}, {K: "reason", V: "node_modules"}, {K: "plugin", V: pluginName}})
			}
			if strings.Contains(resolved, "/.worktrees/") || strings.Contains(SsStructLower(resolved), "/worktrees/") {
				suspicious = append(suspicious, pyx.JsonObj{{K: "path", V: resolved}, {K: "reason", V: "worktree"}, {K: "plugin", V: pluginName}})
			}
			// try: ... except OSError: continue
			func() {
				sd := filepath.Join(ip, "skills")
				if SsStructExists(sd) {
					kids, ok := SsStructListDir(sd)
					if !ok {
						return
					}
					for _, n := range ssStructSortNames(kids) {
						item := filepath.Join(sd, n)
						md := filepath.Join(item, "SKILL.md")
						if SsStructIsDir(item) && SsStructExists(md) {
							skillCount++
							k := pluginName + ":" + n
							skillNames = append(skillNames, k)
							skillTokens += SsStructTokensFromFrontmatter(md)
							prev, _ := pyx.JsonObjGet(sources, k)
							list, _ := prev.([]any)
							sources = quality.JsonObjSet(sources, k, append(list, resolved))
						}
					}
				}
				cd := filepath.Join(ip, "commands")
				if SsStructExists(cd) {
					for _, n := range ssStructGlobMDNames(cd) {
						cmdCount++
						cmdNames = append(cmdNames, pluginName+":"+platform.PathStem(n))
						cmdTokens += SsStructTokensFromFrontmatter(filepath.Join(cd, n))
					}
					kids, ok := SsStructListDir(cd)
					if !ok {
						return
					}
					for _, sub := range ssStructSortNames(kids) {
						sp := filepath.Join(cd, sub)
						if !SsStructIsDir(sp) {
							continue
						}
						for _, n := range ssStructGlobMDNames(sp) {
							cmdCount++
							cmdNames = append(cmdNames, pluginName+":"+sub+"/"+platform.PathStem(n))
							cmdTokens += SsStructTokensFromFrontmatter(filepath.Join(sp, n))
						}
					}
				}
			}()
		}
	}
	for _, kv := range sources {
		if l := kv.V.([]any); len(l) > 1 {
			dupes = append(dupes, kv)
		}
	}
	emit()
}

// ssStructGetDef is d.get(k, def) where d must be a dict (AttributeError raises).
func ssStructGetDef(d any, k string, def any) any {
	o, ok := d.(pyx.JsonObj)
	if !ok {
		SsStructRaiseNow("AttributeError")
	}
	if v, ok := pyx.JsonObjGet(o, k); ok {
		return v
	}
	return def
}

func ssStructAnyHas(xs []any, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// ---- settings, hooks, rules, imports ---------------------------------------------------------

var ssStructTokenEnvVars = []string{
	"CLAUDE_AUTOCOMPACT_PCT_OVERRIDE", "CLAUDE_CODE_MAX_THINKING_TOKENS", "CLAUDE_CODE_MAX_OUTPUT_TOKENS",
	"MAX_MCP_OUTPUT_TOKENS", "ENABLE_TOOL_SEARCH", "CLAUDE_CODE_DISABLE_AUTO_MEMORY",
	"CLAUDE_CODE_DISABLE_ADAPTIVE_THINKING", "BASH_MAX_OUTPUT_LENGTH", "ENABLE_CLAUDEAI_MCP_SERVERS",
}

// ssStructDenyRead is _extract_deny_read_rules.
func ssStructDenyRead(obj any) []any {
	d, ok := obj.(pyx.JsonObj)
	if !ok || len(d) == 0 {
		return []any{}
	}
	perms, has := pyx.JsonObjGet(d, "permissions")
	if !has {
		perms = pyx.JsonObj{}
	}
	p, ok := perms.(pyx.JsonObj)
	if !ok {
		return []any{}
	}
	deny, has := pyx.JsonObjGet(p, "deny")
	if !has {
		deny = []any{}
	}
	list, ok := deny.([]any)
	if !ok {
		return []any{}
	}
	out := []any{}
	for _, r := range list {
		if s, ok := r.(string); ok && strings.HasPrefix(s, "Read(") {
			out = append(out, s)
		}
	}
	return out
}

// ssStructLoadSettings is the try/open/json.load of measure_components:
// nil for None (UnicodeDecodeError raises).
func ssStructLoadSettings(path string) any {
	if !SsStructIsFile(path) {
		return nil
	}
	st := ssStructLoadJSON(path)
	switch st.state {
	case platform.JsonFileBadUTF8:
		SsStructRaiseNow("UnicodeDecodeError")
	case platform.JsonFileOK:
		return st.v
	}
	return nil
}

func (m *ssStructM) settingsComponents(comps *pyx.JsonObj) {
	settingsPath := filepath.Join(m.claude, "settings.json")
	cached := ssStructLoadSettings(settingsPath)
	globalDeny := ssStructDenyRead(cached)
	projectDeny := ssStructDenyRead(ssStructLoadSettings(filepath.Join(m.cwd, ".claude", "settings.json")))
	*comps = quality.JsonObjSet(*comps, "file_exclusion", pyx.JsonObj{{K: "global_deny_rules", V: globalDeny}, {K: "project_deny_rules", V: projectDeny},
		{K: "has_rules", V: len(globalDeny) > 0 || len(projectDeny) > 0}})

	// Hooks.
	configured := false
	names := map[string]bool{}
	warnings := []any{}
	var perTurn int64
	cachedTruthy := cached != nil && pyx.PtQTruthy(cached)
	if cachedTruthy {
		hooks := ssStructGetDef(cached, "hooks", pyx.JsonObj{})
		if pyx.PtQTruthy(hooks) {
			configured = true
			h, ok := hooks.(pyx.JsonObj)
			if !ok {
				SsStructRaiseNow("AttributeError: keys")
			}
			for _, ev := range h {
				names[ev.K] = true
			}
			for _, ev := range h {
				list, ok := ev.V.([]any)
				if !ok {
					continue
				}
				for _, entry := range list {
					var inner any = []any{}
					if d, ok := entry.(pyx.JsonObj); ok {
						if v, has := pyx.JsonObjGet(d, "hooks"); has {
							inner = v
						}
					}
					var items []any
					switch x := inner.(type) {
					case []any:
						items = x
					case pyx.JsonObj, string:
						continue // iterates keys / characters: never a dict
					default:
						SsStructRaiseNow("TypeError: not iterable")
					}
					for _, hk := range items {
						hd, ok := hk.(pyx.JsonObj)
						if !ok {
							continue
						}
						cmdV, has := pyx.JsonObjGet(hd, "command")
						if !has {
							cmdV = ""
						}
						if !pyx.PtQTruthy(cmdV) {
							continue
						}
						cmd, ok := cmdV.(string)
						if !ok {
							pyx.PtQFail("hook command that is not a str")
						}
						if strings.Contains(cmd, `"decision"`) && strings.Contains(cmd, `"block"`) {
							perTurn += 80
							warnings = append(warnings, ev.K+" hook re-invokes model via decision:block (~80+ tok/turn)")
						}
						for _, kw := range []string{"curl ", "anthropic", "openai", "gemini"} {
							if strings.Contains(cmd, kw) {
								warnings = append(warnings, ev.K+" hook calls external API ("+pyx.RuneHead(cmd, 60)+")")
								break
							}
						}
					}
				}
			}
		}
	}
	installed, err := SsPluginInstalled(m.c)
	if err != nil {
		SsStructRaiseNow("_is_plugin_installed raised")
	}
	if installed {
		configured = true
		cache := filepath.Join(m.claude, "plugins", "cache")
		if SsStructExists(cache) {
			for _, hf := range ssStructPluginHookFiles(cache) {
				st := ssStructLoadJSON(hf)
				switch st.state {
				case platform.JsonFileBadUTF8:
					SsStructRaiseNow("UnicodeDecodeError")
				case platform.JsonFileOK:
				default:
					continue
				}
				hv := ssStructGetDef(st.v, "hooks", pyx.JsonObj{})
				switch x := hv.(type) {
				case pyx.JsonObj:
					for _, kv := range x {
						names[kv.K] = true
					}
				default:
					pyx.PtQFail("plugin hooks.json hooks that are not a dict")
				}
			}
		}
	}
	var sortedNames []string
	for n := range names {
		sortedNames = append(sortedNames, n)
	}
	sort.Strings(sortedNames)
	*comps = quality.JsonObjSet(*comps, "hooks", pyx.JsonObj{{K: "configured", V: configured}, {K: "names", V: ssStructStrList(sortedNames)},
		{K: "warnings", V: warnings}, {K: "est_per_turn_tokens", V: perTurn}})

	m.rules(comps)
	m.imports(comps)

	local := filepath.Join(m.cwd, "CLAUDE.local.md")
	le := SsStructExists(local)
	var lt, ll int64
	if le {
		lt, ll = SsStructTokensFromFile(local), ssStructCountLines(local)
	}
	*comps = quality.JsonObjSet(*comps, "claude_local_md", pyx.JsonObj{{K: "path", V: local}, {K: "exists", V: le}, {K: "tokens", V: lt}, {K: "lines", V: ll}})

	found := pyx.JsonObj{}
	for _, v := range ssStructTokenEnvVars {
		if val, ok := m.settingsEnvValue(v); ok {
			found = append(found, pyx.JsonKV{K: v, V: val})
		}
	}
	*comps = quality.JsonObjSet(*comps, "settings_env", pyx.JsonObj{{K: "found", V: found}, {K: "settings_exists", V: cachedTruthy || SsStructExists(settingsPath)}})

	sl := filepath.Join(m.claude, "settings.local.json")
	psl := filepath.Join(m.cwd, ".claude", "settings.local.json")
	*comps = quality.JsonObjSet(*comps, "settings_local", pyx.JsonObj{{K: "global_exists", V: SsStructExists(sl)}, {K: "project_exists", V: SsStructExists(psl)},
		{K: "exists", V: SsStructExists(sl) || SsStructExists(psl)},
		{K: "includeGitInstructions", V: m.resolveSettingsValue("includeGitInstructions", true)},
		{K: "effortLevel", V: m.resolveSettingsValue("effortLevel", nil)},
		{K: "defaultModel", V: m.resolveSettingsValue("model", nil)}})

	ci := ""
	if cachedTruthy {
		if s, ok := ssStructGetDef(cached, "compactInstructions", nil).(string); ok {
			ci = s
		}
	}
	var ciTok int64
	if ci != "" {
		ciTok = int64(utf8.RuneCountInString(ci) / 4)
	}
	*comps = quality.JsonObjSet(*comps, "compact_instructions", pyx.JsonObj{{K: "exists", V: ci != ""}, {K: "tokens", V: ciTok},
		{K: "note", V: "Injected at compaction time, not startup. Included for completeness."}})
	*comps = quality.JsonObjSet(*comps, "skill_frontmatter_quality", pyx.JsonObj{{K: "verbose_skills", V: m.verbose}})
	*comps = quality.JsonObjSet(*comps, "core_system", pyx.JsonObj{{K: "tokens", V: int64(12900)},
		{K: "note", V: "System prompt (~7,400) + built-in tools (~5,500). Fixed. Measured against v2.1.94+."}})
}

// ssStructPluginHookFiles is glob.glob(cache/*/token-optimizer/*/hooks/hooks.json)
// (hidden names skipped by the wildcards; literal parts matched by the
// case-insensitive filesystem).
func ssStructPluginHookFiles(cache string) []string {
	var out []string
	visible := func(dir string) []string {
		kids, ok := SsStructListDir(dir)
		if !ok {
			return nil
		}
		var v []string
		for _, k := range kids {
			if !strings.HasPrefix(k, ".") {
				v = append(v, k)
			}
		}
		return v
	}
	for _, a := range visible(cache) {
		to := filepath.Join(cache, a, "token-optimizer")
		if !SsStructIsDir(to) {
			continue
		}
		for _, b := range visible(to) {
			hf := filepath.Join(to, b, "hooks", "hooks.json")
			if _, err := os.Lstat(hf); err == nil {
				out = append(out, hf)
			}
		}
	}
	return out
}

// settingsEnvValue is lifecycle._settings_env_value(var) (ok=false: None).
func (m *ssStructM) settingsEnvValue(name string) (string, bool) {
	for _, p := range quality.SettingsEnvPaths(m.e) {
		loaded := quality.LoadSettingsFile(m.e, p)
		if loaded == nil {
			continue
		}
		env, _ := pyx.JsonObjGet(loaded, "env")
		eb, ok := env.(pyx.JsonObj)
		if !ok {
			continue
		}
		if v, has := pyx.JsonObjGet(eb, name); has {
			if v == nil {
				return "", false
			}
			return pyx.PtQStr(v), true
		}
	}
	return "", false
}

// resolveSettingsValue is lifecycle._resolve_settings_value(key, default).
func (m *ssStructM) resolveSettingsValue(key string, def any) any {
	for _, p := range quality.SettingsEnvPaths(m.e) {
		loaded := quality.LoadSettingsFile(m.e, p)
		if loaded == nil {
			continue
		}
		if v, has := pyx.JsonObjGet(loaded, key); has {
			return v
		}
	}
	return def
}

// ssStructHasPaths is audit._has_paths_frontmatter.
func ssStructHasPaths(p string) bool {
	s, ok := SsStructReadText(p)
	if !ok {
		return false
	}
	s = strings.TrimLeft(pyx.RuneHead(s, 2048), string(rune(0xFEFF)))
	fm, ok := ssStructFrontmatter(s)
	return ok && strings.Contains(fm, "paths:")
}

// ssStructRGlob is sorted(dir.rglob("*")) as paths relative to dir
// (symlinked directories listed, not entered; unreadable ones skipped).
func ssStructRGlob(dir string) []string {
	var out []string
	var walk func(abs, rel string)
	walk = func(abs, rel string) {
		kids, ok := SsStructListDir(abs)
		if !ok {
			return
		}
		for _, k := range kids {
			r := k
			if rel != "" {
				r = rel + `\` + k
			}
			out = append(out, r)
			p := filepath.Join(abs, k)
			if SsStructIsDir(p) && !SsStructIsLink(p) {
				walk(p, r)
			}
		}
	}
	walk(dir, "")
	ssStructSortRel(out)
	return out
}

func (m *ssStructM) rules(comps *pyx.JsonObj) {
	var count, tokens, always, scoped, alwaysN int64
	files := []any{}
	for _, rd := range []struct{ scope, dir string }{
		{"global", filepath.Join(m.claude, "rules")},
		{"project", filepath.Join(m.cwd, ".claude", "rules")},
	} {
		if !SsStructIsDir(rd.dir) {
			continue
		}
		for _, rel := range ssStructRGlob(rd.dir) {
			p := filepath.Join(rd.dir, rel)
			if !SsStructIsFile(p) || ssStructSuffix(SsStructBasename(rel)) != ".md" {
				continue
			}
			count++
			t := SsStructTokensFromFile(p)
			tokens += t
			hp := ssStructHasPaths(p)
			if hp {
				scoped += t
			} else {
				always += t
				alwaysN++
			}
			files = append(files, pyx.JsonObj{{K: "name", V: rel}, {K: "tokens", V: t}, {K: "path_scoped", V: hp}, {K: "scope", V: rd.scope}})
		}
	}
	*comps = quality.JsonObjSet(*comps, "rules", pyx.JsonObj{{K: "count", V: count}, {K: "tokens", V: tokens}, {K: "always_loaded_tokens", V: always},
		{K: "path_scoped_tokens", V: scoped}, {K: "files", V: files}, {K: "always_loaded", V: alwaysN}})
}

var ssStructImportRe = pyx.LazyPy(`^@(\S+\.(?:md|txt|yaml|yml|json))\s*$`, pyx.ReM)

// ssStructDetectImports is audit._detect_imports(Path(path)).
func ssStructDetectImports(path string) []any {
	out := []any{}
	content, ok := SsStructReadText(path)
	if !ok {
		return out
	}
	if (strings.HasPrefix(content, "@") || strings.Contains(content, "\n@")) && pyx.HookTextUnsure(content) {
		pyx.PtQFail("import scan of text that is not UTF-8")
	}
	root := platform.ResolveLoose(SsStructDirname(SsStructPathlib(path)))
	rootKey := SsStructLower(root)
	for _, mt := range pyx.ReFindAll(ssStructImportRe(), content) {
		imp, _, _, _ := pyx.PyreGroup(mt, 1)
		var joined string
		switch {
		case filepath.VolumeName(imp) != "":
			if !filepath.IsAbs(imp) {
				pyx.PtQFail("drive-relative import path")
			}
			joined = imp // Path / absolute: the absolute path
		case strings.HasPrefix(imp, "/") || strings.HasPrefix(imp, `\`):
			joined = filepath.VolumeName(root) + imp // rooted: keeps the drive
		default:
			joined = SsStructNtJoin(root, imp)
		}
		resolved := platform.ResolveLoose(filepath.Clean(joined))
		rk := SsStructLower(resolved)
		if rk != rootKey && !strings.HasPrefix(rk, strings.TrimSuffix(rootKey, `\`)+`\`) {
			continue
		}
		exists := SsStructExists(resolved)
		var t int64
		if exists {
			t = SsStructTokensFromFile(resolved)
		}
		out = append(out, pyx.JsonObj{{K: "pattern", V: "@" + imp}, {K: "resolved_path", V: resolved}, {K: "exists", V: exists}, {K: "tokens", V: t}})
	}
	return out
}

func (m *ssStructM) imports(comps *pyx.JsonObj) {
	var tokens int64
	found := []any{}
	for _, kv := range *comps {
		if !strings.HasPrefix(kv.K, "claude_md") {
			continue
		}
		d := kv.V.(pyx.JsonObj)
		if ex, _ := pyx.JsonObjGet(d, "exists"); ex != true {
			continue
		}
		p, _ := pyx.JsonObjGet(d, "path")
		for _, imp := range ssStructDetectImports(p.(string)) {
			t, _ := pyx.JsonObjGet(imp.(pyx.JsonObj), "tokens")
			tokens += t.(int64)
			found = append(found, imp)
		}
	}
	*comps = quality.JsonObjSet(*comps, "imports", pyx.JsonObj{{K: "count", V: int64(len(found))}, {K: "tokens", V: tokens}, {K: "files", V: found}})
}
