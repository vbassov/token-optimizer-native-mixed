package main

// pt_env.go: where the PostToolUse handlers keep their data
// (plugin_env.resolve_snapshot_dir, runtime_env.claude_home / remote_host),
// for the configurations this port resolves with certainty. ok=false means
// "Python might resolve this differently": the call is handed to Python.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ptHome is runtime_env._safe_home() when Path.home() works.
func ptHome() (string, bool) {
	h := pyHome()
	if h == "" || !filepath.IsAbs(h) {
		return "", false
	}
	return filepath.Clean(h), true
}

// ptExpandUser is ntpath.expanduser(p); ok=false where pathlib raises (no
// profile directory, or another user's home that cannot be derived).
func ptExpandUser(p string) (string, bool) {
	if !strings.HasPrefix(p, "~") {
		return p, true
	}
	i := strings.IndexAny(p, `/\`)
	if i < 0 {
		i = len(p)
	}
	home := pyHome()
	if home == "" {
		return "", false
	}
	if user := p[1:i]; user != "" {
		if current := os.Getenv("USERNAME"); user != current {
			if current != filepath.Base(home) {
				return "", false
			}
			home = filepath.Join(filepath.Dir(home), user)
		}
	}
	return home + p[i:], true
}

// ptResolveLoose is str(Path(p).resolve()) whether or not p exists: links and
// junctions are followed in the longest existing prefix.
func ptResolveLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	dir, tail := abs, ""
	for {
		if real, ok := ptResolveExisting(dir); ok {
			return filepath.Join(real, tail)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs
		}
		tail = filepath.Join(filepath.Base(dir), tail)
		dir = parent
	}
}

// ptConfigDir is the CLAUDE_CONFIG_DIR half of runtime_env.claude_home(): the
// resolved directory when the value is an absolute, existing, non-symlink
// directory, else "" (unset or rejected: ~/.claude is used).
func ptConfigDir() string {
	raw := pyStrip(os.Getenv("CLAUDE_CONFIG_DIR"))
	if raw == "" {
		return ""
	}
	p, ok := ptExpandUser(raw)
	if !ok || !filepath.IsAbs(p) || !isDirFollow(p) || isSymlink(p) {
		return ""
	}
	return ptResolveLoose(p)
}

// ptClaudeHome is runtime_env.claude_home().
func ptClaudeHome() (string, bool) {
	if dir := ptConfigDir(); dir != "" {
		return dir, true
	}
	h, ok := ptHome()
	if !ok {
		return "", false
	}
	return filepath.Join(h, ".claude"), true
}

// ptLocalHost: runtime_env.remote_host() is "" (not a cloud or Cowork VM) and
// no hosted-VM marker is set at all. Anything else goes to Python.
func ptLocalHost() bool {
	for _, k := range []string{"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION",
		"CLAUDE_CODE_REMOTE_SESSION_ID", "CLAUDE_CODE_CONTAINER_ID"} {
		if pyStrip(os.Getenv(k)) != "" {
			return false
		}
	}
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_REMOTE_HOST"))) {
	case "", "local", "none", "off":
	default:
		return false
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if strings.Contains(strings.ReplaceAll(os.Getenv(k), `\`, "/"), "/plugins/synced/") {
			return false
		}
	}
	switch strings.ToLower(pyStrip(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return false
	}
	return true
}

// ptPathOverride is Path(value).expanduser(). A relative value stays relative
// (to the working directory), as in Python.
func ptPathOverride(v string) (string, bool) {
	p, ok := ptExpandUser(v)
	if !ok {
		return "", false
	}
	return filepath.Clean(p), true
}

// ptRegisteredPluginDataDirs is plugin_env._registered_plugin_data_dirs.
func ptRegisteredPluginDataDirs(home string) ([]string, bool) {
	base := filepath.Join(home, "plugins", "data")
	registry := filepath.Join(home, "plugins", "installed_plugins.json")
	if !isFileFollow(registry) {
		return nil, true
	}
	st, err := os.Stat(registry)
	if err != nil {
		return nil, false
	}
	if st.Size() > 1_048_576 {
		return nil, true
	}
	reg, ok := loadJSONObject(registry, 1_048_576)
	if !ok {
		return nil, true // unreadable, not JSON or not an object: no candidates
	}
	plugins := map[string]any{}
	if pv, present := reg["plugins"]; present {
		m, ok := pv.(map[string]any)
		if !ok {
			return nil, true
		}
		plugins = m
	}
	seen := map[string]bool{}
	var out []string
	for key := range plugins {
		if !strings.HasPrefix(key, "token-optimizer@") {
			continue
		}
		mkt := key[len("token-optimizer@"):]
		if !safeMarketplaceName.MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if isSafeSubdir(cand, base) && !seen[cand] {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	sort.Slice(out, func(i, j int) bool { return filepath.Base(out[i]) < filepath.Base(out[j]) })
	return out, true
}

// ptPluginDataDir is plugin_env.resolve_plugin_data_dir() ("" = None).
func ptPluginDataDir() (string, bool) {
	home, ok := ptClaudeHome()
	if !ok {
		return "", false
	}
	base := filepath.Join(home, "plugins", "data")
	if v := os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"); v != "" {
		if res := ptResolveLoose(v); isSafeSubdir(res, base) {
			return res, true
		}
	}
	if os.Getenv("CLAUDE_PLUGIN_DATA") != "" {
		userHome, ok := ptHome()
		if !ok {
			return "", false
		}
		id, ok := claudePluginDataIdentity(userHome)
		if !ok {
			return "", false
		}
		if id != "" {
			return id, true
		}
	}
	cands, ok := ptRegisteredPluginDataDirs(home)
	if !ok {
		return "", false
	}
	if len(cands) == 0 && isDirFollow(base) {
		matches, err := filepath.Glob(filepath.Join(base, "token-optimizer-*"))
		if err != nil {
			return "", false
		}
		for _, m := range matches {
			if isSafeSubdir(m, base) {
				cands = append(cands, m)
			}
		}
		sort.Slice(cands, func(i, j int) bool { return filepath.Base(cands[i]) < filepath.Base(cands[j]) })
	}
	if len(cands) == 0 {
		return "", true
	}
	return cands[0], true
}

// ptSnapshotDir is plugin_env.resolve_snapshot_dir().
func ptSnapshotDir() (string, bool) {
	if ov := pyStrip(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		return ptPathOverride(ov)
	}
	pd, ok := ptPluginDataDir()
	if !ok {
		return "", false
	}
	if pd != "" {
		return filepath.Join(pd, "data"), true
	}
	home, ok := ptClaudeHome()
	if !ok {
		return "", false
	}
	return filepath.Join(home, "_backups", "token-optimizer"), true
}
