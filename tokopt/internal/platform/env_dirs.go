package platform

// pt_env.go: where the PostToolUse handlers keep their data
// (plugin_env.resolve_snapshot_dir, runtime_env.remote_host). ok=false means
// the folder cannot be found (no profile folder): the caller skips its work.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The profile folder, "~" and the Claude folder are in paths.go.

// LocalHost: runtime_env.remote_host() is neither "cloud" nor "cowork".
// Only those two change what the hooks do (is_claude_code_cloud: the lean
// profile and the project config layer; is_cowork: the per-session state
// base); "" and "remote" (a bare CLAUDE_CODE_REMOTE) run the local code, and
// differ only in the origin column (RunOrigin). Cloud and Cowork go to
// Python. The UserPromptSubmit runner's harness guard reads the raw markers
// itself (upsHarnessContext).
func LocalHost() bool {
	switch ptRemoteHost() {
	case "cloud", "cowork":
		return false
	}
	return true
}

// ptRemoteHost is runtime_env.remote_host(): "cloud", "cowork", "remote" or
// "" (a local machine), in the order runtime_env documents.
func ptRemoteHost() string {
	switch pinned := strings.ToLower(pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_REMOTE_HOST"))); pinned {
	case "cloud", "cowork":
		return pinned
	case "local", "none", "off":
		return ""
	}
	envType := strings.ToLower(pyx.StripSpace(os.Getenv("CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE")))
	if strings.HasPrefix(envType, "cloud") {
		return "cloud"
	}
	if strings.Contains(envType, "cowork") {
		return "cowork"
	}
	if pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION")) != "" || pyx.StripSpace(os.Getenv("CLAUDE_CODE_REMOTE_SESSION_ID")) != "" {
		return "cloud"
	}
	for _, k := range []string{"CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA"} {
		if strings.Contains(strings.ReplaceAll(os.Getenv(k), `\`, "/"), "/plugins/synced/") {
			return "cowork"
		}
	}
	if pyx.StripSpace(os.Getenv("CLAUDE_CODE_CONTAINER_ID")) != "" {
		return "cowork"
	}
	switch strings.ToLower(pyx.StripSpace(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return "remote"
	}
	return ""
}

// RunOrigin is runtime_env.run_origin(): the origin column of the trends
// rows a hook writes.
func RunOrigin() string {
	if h := ptRemoteHost(); h != "" {
		return h
	}
	return "local"
}

// PathOverride is Path(value).expanduser(). A relative value stays relative
// (to the working directory), as in Python.
func PathOverride(v string) (string, bool) {
	p, ok := ExpandUser(v)
	if !ok {
		return "", false
	}
	return filepath.Clean(p), true
}

// RegisteredPluginDataDirs is plugin_env._registered_plugin_data_dirs.
func RegisteredPluginDataDirs(home string) ([]string, bool) {
	base := filepath.Join(home, "plugins", "data")
	registry := filepath.Join(home, "plugins", "installed_plugins.json")
	if !IsFileFollow(registry) {
		return nil, true
	}
	st, err := os.Stat(registry)
	if err != nil {
		return nil, false
	}
	if st.Size() > 1_048_576 {
		return nil, true
	}
	reg, ok := LoadJSONObject(registry, 1_048_576)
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
		if !SafeMarketplaceName().MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if IsSafeSubdir(cand, base) && !seen[cand] {
			seen[cand] = true
			out = append(out, cand)
		}
	}
	sort.Slice(out, func(i, j int) bool { return filepath.Base(out[i]) < filepath.Base(out[j]) })
	return out, true
}

// dirMemoTTL bounds how long PluginDataDir and SnapshotDir keep an answer.
// A hook process asks 3-10 times and each answer costs a dozen file-system
// calls (symlink walks, the installed_plugins.json read); a long-running
// process (dashboard server, daemon) still sees a plugin update or a new data
// folder within a few seconds.
const dirMemoTTL = 5 * time.Second

// dirMemo keeps the last PluginDataDir and SnapshotDir answers with the
// inputs they were computed from (dirMemoKey) and when.
var dirMemo struct {
	sync.Mutex
	key            string
	pdAt, snapAt   time.Time
	pd, snap       string
	pdOK, snapOK   bool
	havePD, haveSn bool
}

// dirMemoKey is every process input PluginDataDir and SnapshotDir read
// besides the file system: the environment variables (set or unset, since
// USERPROFILE set but empty differs from unset) and the working directory a
// relative override resolves against.
func dirMemoKey() string {
	var b strings.Builder
	for _, k := range [...]string{
		"TOKEN_OPTIMIZER_PLUGIN_DATA", "CLAUDE_PLUGIN_DATA", "TOKEN_OPTIMIZER_SNAPSHOT_DIR",
		"CLAUDE_CONFIG_DIR", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "USERNAME",
	} {
		if v, ok := os.LookupEnv(k); ok {
			b.WriteByte('=')
			b.WriteString(v)
		}
		b.WriteByte(0)
	}
	wd, _ := os.Getwd()
	b.WriteString(wd)
	return b.String()
}

// PluginDataDir is plugin_env.resolve_plugin_data_dir() ("" = None),
// memoized per process for dirMemoTTL while its inputs are unchanged.
func PluginDataDir() (string, bool) {
	key := dirMemoKey()
	m := &dirMemo
	m.Lock()
	if m.havePD && m.key == key && time.Since(m.pdAt) < dirMemoTTL {
		dir, ok := m.pd, m.pdOK
		m.Unlock()
		return dir, ok
	}
	m.Unlock()
	dir, ok := pluginDataDirUncached()
	m.Lock()
	if m.key != key {
		m.key, m.haveSn = key, false
	}
	// A failure (e.g. installed_plugins.json caught mid-replace) is not
	// kept: the next call retries.
	m.pd, m.pdOK, m.pdAt, m.havePD = dir, ok, time.Now(), ok
	m.Unlock()
	return dir, ok
}

func pluginDataDirUncached() (string, bool) {
	home, ok := ClaudeHome()
	if !ok {
		return "", false
	}
	base := filepath.Join(home, "plugins", "data")
	if v := os.Getenv("TOKEN_OPTIMIZER_PLUGIN_DATA"); v != "" {
		if res := ResolveLoose(v); IsSafeSubdir(res, base) {
			return res, true
		}
	}
	if os.Getenv("CLAUDE_PLUGIN_DATA") != "" {
		userHome, ok := UserHome()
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
	cands, ok := RegisteredPluginDataDirs(home)
	if !ok {
		return "", false
	}
	if len(cands) == 0 && IsDirFollow(base) {
		matches, err := filepath.Glob(filepath.Join(base, "token-optimizer-*"))
		if err != nil {
			return "", false
		}
		for _, m := range matches {
			if IsSafeSubdir(m, base) {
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

// SnapshotDir is plugin_env.resolve_snapshot_dir(), memoized like
// PluginDataDir.
func SnapshotDir() (string, bool) {
	key := dirMemoKey()
	m := &dirMemo
	m.Lock()
	if m.haveSn && m.key == key && time.Since(m.snapAt) < dirMemoTTL {
		dir, ok := m.snap, m.snapOK
		m.Unlock()
		return dir, ok
	}
	m.Unlock()
	dir, ok := snapshotDirUncached()
	m.Lock()
	if m.key != key {
		m.key, m.havePD = key, false
	}
	// Built from a memoized PluginDataDir answer, the result is only as
	// fresh as that answer: age it from there so the TTL bounds the total
	// staleness. Failures are not kept.
	at := time.Now()
	if pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")) == "" && m.havePD && m.key == key && m.pdAt.Before(at) {
		at = m.pdAt
	}
	m.snap, m.snapOK, m.snapAt, m.haveSn = dir, ok, at, ok
	m.Unlock()
	return dir, ok
}

func snapshotDirUncached() (string, bool) {
	if ov := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		return PathOverride(ov)
	}
	pd, ok := PluginDataDir()
	if !ok {
		return "", false
	}
	if pd != "" {
		return filepath.Join(pd, "data"), true
	}
	home, ok := ClaudeHome()
	if !ok {
		return "", false
	}
	return filepath.Join(home, "_backups", "token-optimizer"), true
}

// PluginRoot is the resolved plugin root this process runs from (prices.json,
// the plugin's scripts and binary live under it). It is set once at start:
// main() sets exFindPluginRoot() for a command, the hook front door
// (fd_front.go) sets the hook plan's root. Only a command that names its root
// explicitly (--plugin-root, a dashboard context) replaces it afterwards.
var PluginRoot string

// Now is time.time().
func Now() float64 { return float64(time.Now().UnixNano()) / 1e9 }
