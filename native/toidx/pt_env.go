package main

// pt_env.go: where the PostToolUse handlers keep their data
// (plugin_env.resolve_snapshot_dir, runtime_env.remote_host). ok=false means
// the folder cannot be found (no profile folder): the caller skips its work.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The profile folder, "~" and the Claude folder are in paths.go.

// ptLocalHost: runtime_env.remote_host() is neither "cloud" nor "cowork".
// Only those two change what the hooks do (is_claude_code_cloud: the lean
// profile and the project config layer; is_cowork: the per-session state
// base); "" and "remote" (a bare CLAUDE_CODE_REMOTE) run the local code, and
// differ only in the origin column (ptRunOrigin). Cloud and Cowork go to
// Python. The UserPromptSubmit runner's harness guard reads the raw markers
// itself (upsHarnessContext).
func ptLocalHost() bool {
	switch ptRemoteHost() {
	case "cloud", "cowork":
		return false
	}
	return true
}

// ptRemoteHost is runtime_env.remote_host(): "cloud", "cowork", "remote" or
// "" (a local machine), in the order runtime_env documents.
func ptRemoteHost() string {
	switch pinned := strings.ToLower(stripSpace(os.Getenv("TOKEN_OPTIMIZER_REMOTE_HOST"))); pinned {
	case "cloud", "cowork":
		return pinned
	case "local", "none", "off":
		return ""
	}
	envType := strings.ToLower(stripSpace(os.Getenv("CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE")))
	if strings.HasPrefix(envType, "cloud") {
		return "cloud"
	}
	if strings.Contains(envType, "cowork") {
		return "cowork"
	}
	if stripSpace(os.Getenv("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION")) != "" || stripSpace(os.Getenv("CLAUDE_CODE_REMOTE_SESSION_ID")) != "" {
		return "cloud"
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if strings.Contains(strings.ReplaceAll(os.Getenv(k), `\`, "/"), "/plugins/synced/") {
			return "cowork"
		}
	}
	if stripSpace(os.Getenv("CLAUDE_CODE_CONTAINER_ID")) != "" {
		return "cowork"
	}
	switch strings.ToLower(stripSpace(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return "remote"
	}
	return ""
}

// ptRunOrigin is runtime_env.run_origin(): the origin column of the trends
// rows a hook writes.
func ptRunOrigin() string {
	if h := ptRemoteHost(); h != "" {
		return h
	}
	return "local"
}

// ptPathOverride is Path(value).expanduser(). A relative value stays relative
// (to the working directory), as in Python.
func ptPathOverride(v string) (string, bool) {
	p, ok := expandUser(v)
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
		if !safeMarketplaceName().MatchString(mkt) {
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
	home, ok := claudeHome()
	if !ok {
		return "", false
	}
	base := filepath.Join(home, "plugins", "data")
	if v := os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"); v != "" {
		if res := resolveLoose(v); isSafeSubdir(res, base) {
			return res, true
		}
	}
	if os.Getenv("CLAUDE_PLUGIN_DATA") != "" {
		userHome, ok := userHome()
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
	if ov := stripSpace(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		return ptPathOverride(ov)
	}
	pd, ok := ptPluginDataDir()
	if !ok {
		return "", false
	}
	if pd != "" {
		return filepath.Join(pd, "data"), true
	}
	home, ok := claudeHome()
	if !ok {
		return "", false
	}
	return filepath.Join(home, "_backups", "token-optimizer"), true
}
