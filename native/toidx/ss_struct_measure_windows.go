//go:build windows

package main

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
// Read-only. An exception measure_components lets escape is ssStructRaise
// (both callers swallow it).

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"golang.org/x/sys/windows"
)

// ssStructM is the facade state measure_components reads.
type ssStructM struct {
	c      *ssCtx
	e      *ptQEnv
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

// newSSStructM: nil when Path.cwd() raises (measure_components raises then).
func newSSStructM(c *ssCtx) *ssStructM {
	if c.env.cwd == "" {
		return nil
	}
	if strings.HasPrefix(c.env.cwd, `\\`) {
		ptQFail("UNC cwd")
	}
	home := pyHome()
	if home == "" {
		ptQFail("Path.home() without USERPROFILE")
	}
	return &ssStructM{c: c, e: c.env, claude: c.env.claudeDir, home: ssStructPathlib(home), cwd: c.env.cwd}
}

const ssStructClaudeMDOverhead = 75

// ssStructComp is one measured file component.
func ssStructFileComp(path string, exists bool, tokens int64) pyObj {
	return pyObj{{"path", path}, {"exists", exists}, {"tokens", tokens}, {"lines", ssStructCountLines(path)}}
}

// measure is measure_components().
func (m *ssStructM) measure() pyObj {
	comps := pyObj{}
	seen := map[string]bool{}
	realKey := func(p string) string { return ssStructLower(ssStructResolve(p)) }

	for _, nm := range []struct{ name, path string }{
		{"claude_md_global", filepath.Join(m.claude, "CLAUDE.md")},
		{"claude_md_home", filepath.Join(m.home, "CLAUDE.md")},
	} {
		real := realKey(nm.path)
		if seen[real] {
			comps = pyObjSet(comps, nm.name, pyObj{{"path", nm.path}, {"exists", false}, {"tokens", int64(0)},
				{"lines", int64(0)}, {"note", "duplicate (symlink)"}})
			continue
		}
		exists := ssStructExists(nm.path)
		if exists {
			seen[real] = true
		}
		raw := ssStructTokensFromFile(nm.path)
		tok := raw
		if exists && raw > 0 {
			tok = raw + ssStructClaudeMDOverhead
		}
		comps = pyObjSet(comps, nm.name, ssStructFileComp(nm.path, exists, tok))
	}

	// Project CLAUDE.md files in cwd and up to three parents.
	homes := []string{m.home}
	if real := ssStructRealHome(); real != "" {
		homes = append(homes, ssStructPathlib(real))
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
		name := ptQPathName(parent)
		for _, cand := range []struct{ key, path string }{
			{"claude_md_project_" + name, filepath.Join(parent, "CLAUDE.md")},
			{"claude_md_project_" + name + "_dotclaude", filepath.Join(parent, ".claude", "CLAUDE.md")},
		} {
			if !ssStructExists(cand.path) {
				continue
			}
			real := realKey(cand.path)
			if seen[real] {
				continue
			}
			seen[real] = true
			raw := ssStructTokensFromFile(cand.path)
			tok := raw
			if raw > 0 {
				tok = raw + ssStructClaudeMDOverhead
			}
			comps = pyObjSet(comps, cand.key, ssStructFileComp(cand.path, true, tok))
		}
	}

	// MEMORY.md: the HOME project, then a confident cwd match.
	projectsBase := filepath.Join(m.claude, "projects")
	homeProject := upsEncodeProjectDir(m.home)
	cands := []string{filepath.Join(projectsBase, homeProject, "memory", "MEMORY.md")}
	if pd, ok := m.findProjectsDir(false); ok && ptQPathName(pd) != homeProject {
		cands = append(cands, filepath.Join(pd, "memory", "MEMORY.md"))
	}
	mem := pyObj{{"path", ""}, {"exists", false}, {"tokens", int64(0)}, {"lines", int64(0)}}
	for _, cand := range cands {
		if ssStructExists(cand) {
			mem = pyObj{{"path", cand}, {"exists", true}, {"tokens", ssStructTokensFromFile(cand)}, {"lines", ssStructCountLines(cand)}}
			break
		}
	}
	comps = pyObjSet(comps, "memory_md", mem)

	m.skills(&comps)
	m.agents(&comps)
	m.commands(&comps)
	m.pluginComponents(&comps)
	comps = pyObjSet(comps, "mcp_tools", m.mcpComponent())
	m.settingsComponents(&comps)
	return comps
}

// ---- project dirs ----------------------------------------------------------------------------

var ssStructMSIXRe = regexp.MustCompile(`(?i)^([A-Za-z]:[\\/]Users[\\/][^\\/]+)[\\/]AppData[\\/]Local[\\/]Packages[\\/][^\\/]+[\\/]LocalCache[\\/](Roaming|Local)((?:[\\/].*)?)$`)

// ssStructUnvirtualize is runtime._unvirtualize_msix_path.
func ssStructUnvirtualize(text string) string {
	if strings.Contains(text, "\n") {
		ptQFail("path with a newline")
	}
	g := ssStructMSIXRe.FindStringSubmatch(text)
	if g == nil {
		return text
	}
	sep := "/"
	if strings.Contains(text, `\`) {
		sep = `\`
	}
	return g[1] + sep + "AppData" + sep + g[2] + g[3]
}

// findProjectsDir is runtime.find_projects_dir(allow_mtime_guess=guess)
// without a payload cwd or transcript.
func (m *ssStructM) findProjectsDir(guess bool) (string, bool) {
	base := filepath.Join(m.claude, "projects")
	if !ssStructExists(base) {
		return "", false
	}
	bases := []string{m.cwd}
	if v, _ := m.e.env("CLAUDE_PROJECT_DIR"); v != "" {
		bases = append(bases, v)
	}
	for _, b := range bases {
		texts := []string{ssStructUnvirtualize(b)}
		if raw := b; raw != texts[0] {
			texts = append(texts, raw)
		}
		for _, text := range texts {
			if p := filepath.Join(base, upsEncodeProjectDir(text)); ssStructExists(p) {
				return p, true
			}
			// PureWindowsPath and WindowsPath parse alike on Windows.
			parents := ssStructPureParents(text)
			if len(parents) > 5 {
				parents = parents[:5]
			}
			for _, par := range parents {
				if p := filepath.Join(base, upsEncodeProjectDir(par)); ssStructExists(p) {
					return p, true
				}
			}
		}
	}
	if !guess {
		return "", false
	}
	names, ok := ssStructListDir(base)
	if !ok {
		ssStructRaiseNow("OSError: iterdir")
	}
	best, bestM, have := "", 0.0, false
	for _, n := range names {
		p := filepath.Join(base, n)
		if !ssStructIsDir(p) {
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
	m.c.Warn("  [Warning] Could not match cwd to project dir. Using most recent: " + ptQPathName(best) + "\n")
	return best, true
}

// projectClaudeDir is runtime._project_claude_dir() ("" for None).
func (m *ssStructM) projectClaudeDir() string {
	p := filepath.Join(m.cwd, ".claude")
	if ssStructIsDir(p) && !ssStructIsLink(p) {
		return p
	}
	return ""
}

// scanDirs is _skill_scan_dirs / _agent_scan_dirs.
func (m *ssStructM) scanDirs(sub string) []string {
	dirs := []string{filepath.Join(m.claude, sub)}
	if proj := m.projectClaudeDir(); proj != "" {
		if ssStructLower(ssStructResolve(proj)) != ssStructLower(ssStructResolve(m.claude)) {
			dirs = append(dirs, filepath.Join(proj, sub))
		}
	}
	return dirs
}

// ---- skills / agents / commands ----------------------------------------------------------

// ssStructDescLength is audit._get_frontmatter_description_length.
func ssStructDescLength(p string) int64 {
	s, ok := ssStructReadText(p)
	if !ok {
		return 0
	}
	s = pyHead(s, 8192)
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
				value := pyStrip(line[len(target):])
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
					text += pyStrip(line) + " "
				} else {
					break
				}
			}
		}
		total += int64(utf8.RuneCountInString(pyStrip(text)))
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
func ssStructSkillDetail(item, name string, fmTokens, descLen int64, nameToDir, dirToName *pyObj) pyObj {
	d := pyObj{{"name", name}, {"frontmatter_tokens", fmTokens}, {"description_chars", descLen}}
	if names, ok := ssStructListDir(item); ok {
		var kids []string
		for _, n := range names {
			if !strings.HasPrefix(n, ".") {
				kids = append(kids, n)
			}
		}
		d = append(d, pyKV{"files", ssStructStrList(ssStructSortCodepoint(kids))})
	} else {
		d = append(d, pyKV{"files", []any{}})
	}
	content, ok := ssStructReadStrictHead(filepath.Join(item, "SKILL.md"), 4000)
	if !ok {
		return d
	}
	if fm, ok := ssStructFrontmatter(content); ok {
		lines := strings.Split(fm, "\n")
		for _, line := range lines {
			stripped := pyStrip(line)
			if strings.HasPrefix(stripped, "name:") {
				fmName := strings.Trim(strings.Trim(pyStrip(stripped[5:]), `"`), `'`)
				if fmName != "" && fmName != name {
					d = pyObjSet(d, "skill_name", fmName)
					*nameToDir = pyObjSet(*nameToDir, fmName, name)
					*dirToName = pyObjSet(*dirToName, name, fmName)
				}
			} else if strings.HasPrefix(stripped, "description:") {
				desc := pyStrip(strings.Trim(strings.Trim(pyStrip(stripped[12:]), "|"), ">"))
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
							parts = append(parts, pyStrip(dl))
						} else {
							break
						}
					}
					desc = strings.Join(parts, " ")
				}
				d = pyObjSet(d, "description", pyHead(desc, 200))
			}
		}
	}
	if _, has := pyObjGet(d, "description"); !has {
		for _, line := range strings.Split(content, "\n") {
			stripped := pyStrip(line)
			if stripped != "" && !strings.HasPrefix(stripped, "#") && !strings.HasPrefix(stripped, "---") {
				d = pyObjSet(d, "description", pyHead(stripped, 200))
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

func (m *ssStructM) skills(comps *pyObj) {
	var count, tokens int64
	var names []string
	var verbose []any
	detail := pyObj{}
	nameToDir, dirToName := pyObj{}, pyObj{}
	for _, sdir := range m.scanDirs("skills") {
		if !ssStructExists(sdir) {
			continue
		}
		kids, ok := ssStructListDir(sdir)
		if !ok {
			ssStructRaiseNow("OSError: iterdir skills")
		}
		for _, n := range ssStructSortNames(kids) {
			item := filepath.Join(sdir, n)
			skillMD := filepath.Join(item, "SKILL.md")
			if !ssStructIsDir(item) || !ssStructExists(skillMD) {
				continue
			}
			count++
			names = append(names, n)
			fm := ssStructTokensFromFrontmatter(skillMD)
			tokens += fm
			desc := ssStructDescLength(skillMD)
			if desc > 1536 {
				verbose = append(verbose, pyObj{{"name", n}, {"description_chars", desc}, {"truncated", true}})
			} else if desc > 200 {
				verbose = append(verbose, pyObj{{"name", n}, {"description_chars", desc}, {"truncated", false}})
			}
			detail = pyObjSet(detail, n, ssStructSkillDetail(item, n, fm, desc, &nameToDir, &dirToName))
		}
	}
	*comps = pyObjSet(*comps, "skills", pyObj{{"count", count}, {"tokens", tokens}, {"names", ssStructStrList(names)},
		{"name_to_dir", nameToDir}, {"dir_to_name", dirToName}})
	*comps = pyObjSet(*comps, "skills_detail", detail)
	if verbose == nil {
		verbose = []any{}
	}
	m.verbose = verbose
}

func (m *ssStructM) agents(comps *pyObj) {
	var count, tokens int64
	var names []string
	for _, adir := range m.scanDirs("agents") {
		if !ssStructExists(adir) {
			continue
		}
		kids, ok := ssStructListDir(adir)
		if !ok {
			continue // OSError caught
		}
		for _, n := range ssStructSortNames(kids) {
			p := filepath.Join(adir, n)
			if ssStructIsFile(p) && ssStructSuffix(n) == ".md" {
				count++
				names = append(names, pyStem(n))
				tokens += ssStructTokensFromFrontmatter(p)
			}
		}
	}
	*comps = pyObjSet(*comps, "agents", pyObj{{"count", count}, {"tokens", tokens}, {"names", ssStructStrList(names)}})
}

// ssStructGlobMDNames is sorted(dir.glob("*.md")) names (errors: nothing).
func ssStructGlobMDNames(dir string) []string {
	kids, ok := ssStructListDir(dir)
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

func (m *ssStructM) commands(comps *pyObj) {
	var count, tokens int64
	var names []string
	dir := filepath.Join(m.claude, "commands")
	if ssStructExists(dir) {
		if !ssStructIsDir(dir) {
			ptQFail("commands is not a directory")
		}
		for _, n := range ssStructGlobMDNames(dir) {
			count++
			names = append(names, pyStem(n))
			tokens += ssStructTokensFromFrontmatter(filepath.Join(dir, n))
		}
		kids, ok := ssStructListDir(dir)
		if !ok {
			ssStructRaiseNow("OSError: iterdir commands")
		}
		for _, sub := range ssStructSortNames(kids) {
			sp := filepath.Join(dir, sub)
			if !ssStructIsDir(sp) {
				continue
			}
			for _, n := range ssStructGlobMDNames(sp) {
				count++
				names = append(names, sub+"/"+pyStem(n))
				tokens += ssStructTokensFromFrontmatter(filepath.Join(sp, n))
			}
		}
	}
	*comps = pyObjSet(*comps, "commands", pyObj{{"count", count}, {"tokens", tokens}, {"names", ssStructStrList(names)}})
}

// ---- plugin skills and commands --------------------------------------------------------------

// pluginComponents is _scan_plugin_skills_and_commands + its two components.
func (m *ssStructM) pluginComponents(comps *pyObj) {
	var skillCount, skillTokens, cmdCount, cmdTokens int64
	skillNames, cmdNames, found, skipped := []any{}, []any{}, []any{}, []any{}
	dupes := pyObj{}
	suspicious := []any{}
	emit := func() {
		*comps = pyObjSet(*comps, "plugin_skills", pyObj{{"count", skillCount}, {"tokens", skillTokens},
			{"names", skillNames}, {"plugins", found}, {"disabled_plugins", skipped},
			{"duplicate_skills", dupes}, {"suspicious_paths", suspicious}})
		*comps = pyObjSet(*comps, "plugin_commands", pyObj{{"count", cmdCount}, {"tokens", cmdTokens}, {"names", cmdNames}})
	}
	registry := filepath.Join(m.claude, "plugins", "installed_plugins.json")
	if !ssStructExists(registry) {
		emit()
		return
	}
	reg := ssStructLoadJSON(registry)
	switch reg.state {
	case ptQFileBadUTF8:
		ssStructRaiseNow("UnicodeDecodeError")
	case ptQFileOK:
	default:
		emit()
		return
	}
	pv := ssStructGet(reg.v, "plugins")
	if !ptQTruthy(pv) {
		pv = pyObj{}
	}
	plugins, ok := pv.(pyObj)
	if !ok {
		emit()
		return
	}
	var enabled any
	haveEnabled := false
	settingsPath := filepath.Join(m.claude, "settings.json")
	if ssStructIsFile(settingsPath) {
		st := ssStructLoadJSON(settingsPath)
		switch st.state {
		case ptQFileBadUTF8:
			ssStructRaiseNow("UnicodeDecodeError")
		case ptQFileOK:
			enabled = ssStructGet(st.v, "enabledPlugins")
			haveEnabled = enabled != nil
		}
	}
	seen := map[string]bool{}
	sources := pyObj{} // "plugin:skill" -> []any of install paths
	for _, kv := range plugins {
		installs, ok := kv.v.([]any)
		if !ok {
			continue
		}
		pluginName, _, _ := strings.Cut(kv.k, "@")
		if pluginName == "" {
			pluginName = kv.k
		}
		if haveEnabled && !ptQTruthy(ssStructGetDef(enabled, kv.k, false)) {
			skipped = append(skipped, pluginName)
			continue
		}
		for _, inst := range installs {
			raw := ssStructGet(inst, "installPath")
			if !ptQTruthy(raw) {
				continue
			}
			rawS, isStr := raw.(string)
			if !isStr {
				ssStructRaiseNow("TypeError: Path()")
			}
			ip := ssStructPathlib(rawS)
			if !filepath.IsAbs(ip) || !ssStructExists(ip) {
				continue
			}
			resolved := ssStructResolve(ip)
			key := ssStructLower(resolved)
			if seen[key] {
				continue
			}
			seen[key] = true
			if !ssStructAnyHas(found, pluginName) {
				found = append(found, pluginName)
			}
			if strings.Contains(resolved, "/node_modules/") {
				suspicious = append(suspicious, pyObj{{"path", resolved}, {"reason", "node_modules"}, {"plugin", pluginName}})
			}
			if strings.Contains(resolved, "/.worktrees/") || strings.Contains(ssStructLower(resolved), "/worktrees/") {
				suspicious = append(suspicious, pyObj{{"path", resolved}, {"reason", "worktree"}, {"plugin", pluginName}})
			}
			// try: ... except OSError: continue
			func() {
				sd := filepath.Join(ip, "skills")
				if ssStructExists(sd) {
					kids, ok := ssStructListDir(sd)
					if !ok {
						return
					}
					for _, n := range ssStructSortNames(kids) {
						item := filepath.Join(sd, n)
						md := filepath.Join(item, "SKILL.md")
						if ssStructIsDir(item) && ssStructExists(md) {
							skillCount++
							k := pluginName + ":" + n
							skillNames = append(skillNames, k)
							skillTokens += ssStructTokensFromFrontmatter(md)
							prev, _ := pyObjGet(sources, k)
							list, _ := prev.([]any)
							sources = pyObjSet(sources, k, append(list, resolved))
						}
					}
				}
				cd := filepath.Join(ip, "commands")
				if ssStructExists(cd) {
					for _, n := range ssStructGlobMDNames(cd) {
						cmdCount++
						cmdNames = append(cmdNames, pluginName+":"+pyStem(n))
						cmdTokens += ssStructTokensFromFrontmatter(filepath.Join(cd, n))
					}
					kids, ok := ssStructListDir(cd)
					if !ok {
						return
					}
					for _, sub := range ssStructSortNames(kids) {
						sp := filepath.Join(cd, sub)
						if !ssStructIsDir(sp) {
							continue
						}
						for _, n := range ssStructGlobMDNames(sp) {
							cmdCount++
							cmdNames = append(cmdNames, pluginName+":"+sub+"/"+pyStem(n))
							cmdTokens += ssStructTokensFromFrontmatter(filepath.Join(sp, n))
						}
					}
				}
			}()
		}
	}
	for _, kv := range sources {
		if l := kv.v.([]any); len(l) > 1 {
			dupes = append(dupes, kv)
		}
	}
	emit()
}

// ssStructGetDef is d.get(k, def) where d must be a dict (AttributeError raises).
func ssStructGetDef(d any, k string, def any) any {
	o, ok := d.(pyObj)
	if !ok {
		ssStructRaiseNow("AttributeError")
	}
	if v, ok := pyObjGet(o, k); ok {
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
	d, ok := obj.(pyObj)
	if !ok || len(d) == 0 {
		return []any{}
	}
	perms, has := pyObjGet(d, "permissions")
	if !has {
		perms = pyObj{}
	}
	p, ok := perms.(pyObj)
	if !ok {
		return []any{}
	}
	deny, has := pyObjGet(p, "deny")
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
	if !ssStructIsFile(path) {
		return nil
	}
	st := ssStructLoadJSON(path)
	switch st.state {
	case ptQFileBadUTF8:
		ssStructRaiseNow("UnicodeDecodeError")
	case ptQFileOK:
		return st.v
	}
	return nil
}

func (m *ssStructM) settingsComponents(comps *pyObj) {
	settingsPath := filepath.Join(m.claude, "settings.json")
	cached := ssStructLoadSettings(settingsPath)
	globalDeny := ssStructDenyRead(cached)
	projectDeny := ssStructDenyRead(ssStructLoadSettings(filepath.Join(m.cwd, ".claude", "settings.json")))
	*comps = pyObjSet(*comps, "file_exclusion", pyObj{{"global_deny_rules", globalDeny}, {"project_deny_rules", projectDeny},
		{"has_rules", len(globalDeny) > 0 || len(projectDeny) > 0}})

	// Hooks.
	configured := false
	names := map[string]bool{}
	warnings := []any{}
	var perTurn int64
	cachedTruthy := cached != nil && ptQTruthy(cached)
	if cachedTruthy {
		hooks := ssStructGetDef(cached, "hooks", pyObj{})
		if ptQTruthy(hooks) {
			configured = true
			h, ok := hooks.(pyObj)
			if !ok {
				ssStructRaiseNow("AttributeError: keys")
			}
			for _, ev := range h {
				names[ev.k] = true
			}
			for _, ev := range h {
				list, ok := ev.v.([]any)
				if !ok {
					continue
				}
				for _, entry := range list {
					var inner any = []any{}
					if d, ok := entry.(pyObj); ok {
						if v, has := pyObjGet(d, "hooks"); has {
							inner = v
						}
					}
					var items []any
					switch x := inner.(type) {
					case []any:
						items = x
					case pyObj, string:
						continue // iterates keys / characters: never a dict
					default:
						ssStructRaiseNow("TypeError: not iterable")
					}
					for _, hk := range items {
						hd, ok := hk.(pyObj)
						if !ok {
							continue
						}
						cmdV, has := pyObjGet(hd, "command")
						if !has {
							cmdV = ""
						}
						if !ptQTruthy(cmdV) {
							continue
						}
						cmd, ok := cmdV.(string)
						if !ok {
							ptQFail("hook command that is not a str")
						}
						if strings.Contains(cmd, `"decision"`) && strings.Contains(cmd, `"block"`) {
							perTurn += 80
							warnings = append(warnings, ev.k+" hook re-invokes model via decision:block (~80+ tok/turn)")
						}
						for _, kw := range []string{"curl ", "anthropic", "openai", "gemini"} {
							if strings.Contains(cmd, kw) {
								warnings = append(warnings, ev.k+" hook calls external API ("+pyHead(cmd, 60)+")")
								break
							}
						}
					}
				}
			}
		}
	}
	installed, err := ssPluginInstalled(m.c)
	if err != nil {
		ssStructRaiseNow("_is_plugin_installed raised")
	}
	if installed {
		configured = true
		cache := filepath.Join(m.claude, "plugins", "cache")
		if ssStructExists(cache) {
			for _, hf := range ssStructPluginHookFiles(cache) {
				st := ssStructLoadJSON(hf)
				switch st.state {
				case ptQFileBadUTF8:
					ssStructRaiseNow("UnicodeDecodeError")
				case ptQFileOK:
				default:
					continue
				}
				hv := ssStructGetDef(st.v, "hooks", pyObj{})
				switch x := hv.(type) {
				case pyObj:
					for _, kv := range x {
						names[kv.k] = true
					}
				default:
					ptQFail("plugin hooks.json hooks that are not a dict")
				}
			}
		}
	}
	var sortedNames []string
	for n := range names {
		sortedNames = append(sortedNames, n)
	}
	sort.Strings(sortedNames)
	*comps = pyObjSet(*comps, "hooks", pyObj{{"configured", configured}, {"names", ssStructStrList(sortedNames)},
		{"warnings", warnings}, {"est_per_turn_tokens", perTurn}})

	m.rules(comps)
	m.imports(comps)

	local := filepath.Join(m.cwd, "CLAUDE.local.md")
	le := ssStructExists(local)
	var lt, ll int64
	if le {
		lt, ll = ssStructTokensFromFile(local), ssStructCountLines(local)
	}
	*comps = pyObjSet(*comps, "claude_local_md", pyObj{{"path", local}, {"exists", le}, {"tokens", lt}, {"lines", ll}})

	found := pyObj{}
	for _, v := range ssStructTokenEnvVars {
		if val, ok := m.settingsEnvValue(v); ok {
			found = append(found, pyKV{v, val})
		}
	}
	*comps = pyObjSet(*comps, "settings_env", pyObj{{"found", found}, {"settings_exists", cachedTruthy || ssStructExists(settingsPath)}})

	sl := filepath.Join(m.claude, "settings.local.json")
	psl := filepath.Join(m.cwd, ".claude", "settings.local.json")
	*comps = pyObjSet(*comps, "settings_local", pyObj{{"global_exists", ssStructExists(sl)}, {"project_exists", ssStructExists(psl)},
		{"exists", ssStructExists(sl) || ssStructExists(psl)},
		{"includeGitInstructions", m.resolveSettingsValue("includeGitInstructions", true)},
		{"effortLevel", m.resolveSettingsValue("effortLevel", nil)},
		{"defaultModel", m.resolveSettingsValue("model", nil)}})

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
	*comps = pyObjSet(*comps, "compact_instructions", pyObj{{"exists", ci != ""}, {"tokens", ciTok},
		{"note", "Injected at compaction time, not startup. Included for completeness."}})
	*comps = pyObjSet(*comps, "skill_frontmatter_quality", pyObj{{"verbose_skills", m.verbose}})
	*comps = pyObjSet(*comps, "core_system", pyObj{{"tokens", int64(12900)},
		{"note", "System prompt (~7,400) + built-in tools (~5,500). Fixed. Measured against v2.1.94+."}})
}

// ssStructPluginHookFiles is glob.glob(cache/*/token-optimizer/*/hooks/hooks.json)
// (hidden names skipped by the wildcards; literal parts matched by the
// case-insensitive filesystem).
func ssStructPluginHookFiles(cache string) []string {
	var out []string
	visible := func(dir string) []string {
		kids, ok := ssStructListDir(dir)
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
		if !ssStructIsDir(to) {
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
	for _, p := range m.e.settingsEnvPaths() {
		loaded := m.e.loadSettingsFile(p)
		if loaded == nil {
			continue
		}
		env, _ := pyObjGet(loaded, "env")
		eb, ok := env.(pyObj)
		if !ok {
			continue
		}
		if v, has := pyObjGet(eb, name); has {
			if v == nil {
				return "", false
			}
			return ptQStr(v), true
		}
	}
	return "", false
}

// resolveSettingsValue is lifecycle._resolve_settings_value(key, default).
func (m *ssStructM) resolveSettingsValue(key string, def any) any {
	for _, p := range m.e.settingsEnvPaths() {
		loaded := m.e.loadSettingsFile(p)
		if loaded == nil {
			continue
		}
		if v, has := pyObjGet(loaded, key); has {
			return v
		}
	}
	return def
}

// ssStructHasPaths is audit._has_paths_frontmatter.
func ssStructHasPaths(p string) bool {
	s, ok := ssStructReadText(p)
	if !ok {
		return false
	}
	s = strings.TrimLeft(pyHead(s, 2048), string(rune(0xFEFF)))
	fm, ok := ssStructFrontmatter(s)
	return ok && strings.Contains(fm, "paths:")
}

// ssStructRGlob is sorted(dir.rglob("*")) as paths relative to dir
// (symlinked directories listed, not entered; unreadable ones skipped).
func ssStructRGlob(dir string) []string {
	var out []string
	var walk func(abs, rel string)
	walk = func(abs, rel string) {
		kids, ok := ssStructListDir(abs)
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
			if ssStructIsDir(p) && !ssStructIsLink(p) {
				walk(p, r)
			}
		}
	}
	walk(dir, "")
	ssStructSortRel(out)
	return out
}

func (m *ssStructM) rules(comps *pyObj) {
	var count, tokens, always, scoped, alwaysN int64
	files := []any{}
	for _, rd := range []struct{ scope, dir string }{
		{"global", filepath.Join(m.claude, "rules")},
		{"project", filepath.Join(m.cwd, ".claude", "rules")},
	} {
		if !ssStructIsDir(rd.dir) {
			continue
		}
		for _, rel := range ssStructRGlob(rd.dir) {
			p := filepath.Join(rd.dir, rel)
			if !ssStructIsFile(p) || ssStructSuffix(ssStructBasename(rel)) != ".md" {
				continue
			}
			count++
			t := ssStructTokensFromFile(p)
			tokens += t
			hp := ssStructHasPaths(p)
			if hp {
				scoped += t
			} else {
				always += t
				alwaysN++
			}
			files = append(files, pyObj{{"name", rel}, {"tokens", t}, {"path_scoped", hp}, {"scope", rd.scope}})
		}
	}
	*comps = pyObjSet(*comps, "rules", pyObj{{"count", count}, {"tokens", tokens}, {"always_loaded_tokens", always},
		{"path_scoped_tokens", scoped}, {"files", files}, {"always_loaded", alwaysN}})
}

var ssStructImportRe = mustPy(`^@(\S+\.(?:md|txt|yaml|yml|json))\s*$`, reM)

// ssStructDetectImports is audit._detect_imports(Path(path)).
func ssStructDetectImports(path string) []any {
	out := []any{}
	content, ok := ssStructReadText(path)
	if !ok {
		return out
	}
	if (strings.HasPrefix(content, "@") || strings.Contains(content, "\n@")) && pyUnicodeRisky(content) {
		ptQFail("import scan of text with characters whose class may differ")
	}
	root := ssStructResolve(ssStructDirname(ssStructPathlib(path)))
	rootKey := ssStructLower(root)
	for _, mt := range pyFindAll(ssStructImportRe, content) {
		imp, _, _, _ := pyreGroup(mt, 1)
		var joined string
		switch {
		case filepath.VolumeName(imp) != "":
			if !filepath.IsAbs(imp) {
				ptQFail("drive-relative import path")
			}
			joined = imp // Path / absolute: the absolute path
		case strings.HasPrefix(imp, "/") || strings.HasPrefix(imp, `\`):
			joined = filepath.VolumeName(root) + imp // rooted: keeps the drive
		default:
			joined = ssStructNtJoin(root, imp)
		}
		resolved := ssStructResolve(filepath.Clean(joined))
		rk := ssStructLower(resolved)
		if rk != rootKey && !strings.HasPrefix(rk, strings.TrimSuffix(rootKey, `\`)+`\`) {
			continue
		}
		exists := ssStructExists(resolved)
		var t int64
		if exists {
			t = ssStructTokensFromFile(resolved)
		}
		out = append(out, pyObj{{"pattern", "@" + imp}, {"resolved_path", resolved}, {"exists", exists}, {"tokens", t}})
	}
	return out
}

func (m *ssStructM) imports(comps *pyObj) {
	var tokens int64
	found := []any{}
	for _, kv := range *comps {
		if !strings.HasPrefix(kv.k, "claude_md") {
			continue
		}
		d := kv.v.(pyObj)
		if ex, _ := pyObjGet(d, "exists"); ex != true {
			continue
		}
		p, _ := pyObjGet(d, "path")
		for _, imp := range ssStructDetectImports(p.(string)) {
			t, _ := pyObjGet(imp.(pyObj), "tokens")
			tokens += t.(int64)
			found = append(found, imp)
		}
	}
	*comps = pyObjSet(*comps, "imports", pyObj{{"count", int64(len(found))}, {"tokens", tokens}, {"files", found}})
}
