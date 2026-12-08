package main

// toidx hook: the hook front door, which replaces hooks/python-launcher.sh and
// hooks/run.py (Windows only; see native/README.md, "Hook front door").
//
// hooks/hooks.json runs `toidx hook --root <plugin root> <script_rel> [args...]`
// directly (fd_front.go is the entry). planHook below decides, the way run.py
// does, what the hook should do, and the handlers start at most ONE Python for
// whatever they still hand off:
//
//   - exit: run.py would exit 0 without running anything (plugin disabled,
//     the Cowork copy standing down, consent opted out, a bad target path,
//     the prompt hook switched off): exit 0.
//   - fast: run.py would start module_runner.py with the environment it
//     builds. The native handlers answer first (posttool.go, prr_hook.go,
//     ups_run.go, rg_handoff.go); what they cannot answer goes to that Python.
//
// run.py's decisions that used to be left to `python run.py` (the consent
// backfill that rewrites config.json, a TOKEN_OPTIMIZER_RUNTIME other than
// "claude", an unusual CLAUDE_CONFIG_DIR) are decided in fd_run.go. The
// interpreter, when a hand-off needs one, comes from fd_python.go; no record
// and no exit code 75 are needed any more.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// hookNotHandled is what the native hook handlers return when their Python
// hand-off could not even start. The front door maps it to 0: there is no
// launcher left to fall back to, and a hook must never fail.
const hookNotHandled = 75

type hookPlanKind int

const (
	planExit hookPlanKind = iota
	planFast
)

type hookPlan struct {
	kind hookPlanKind
	args []string // fast: module_runner argv after the interpreter
	env  []string // fast: child environment
	root string   // fast: the resolved plugin root the target lives in
}

func pyStrip(s string) string {
	s = pyLstrip(s)
	for len(s) > 0 {
		r, n := utf8.DecodeLastRuneInString(s)
		if !isPySpace(r) {
			break
		}
		s = s[:len(s)-n]
	}
	return s
}

// ---- per-user native-hook directory -------------------------------------------

// hookRecordPath is the interpreter record's path (fd_python.go reads and
// writes it); its directory is also where the hand-off logs and the hash cache
// live, so every handler keys off it.
func hookRecordPath() (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte("v1\x00" + os.Getenv("PATH") + "\x00" + os.Getenv("TOKEN_OPTIMIZER_PYTHON")))
	name := "python-" + hex.EncodeToString(sum[:])[:24] + ".txt"
	return filepath.Join(home, ".cache", "token-optimizer", "native-hook", name), true
}

// ---- small Python-semantics helpers ------------------------------------------

func isDirFollow(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func isFileFollow(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func isSymlink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

// resolveStrict is Path.resolve(strict=True): absolute, symlinks resolved,
// error when missing.
func resolveStrict(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// resolvePlain is Path.resolve(strict=False) for paths without links: the
// absolute cleaned path, with changed=true when resolving links would move it
// (then the caller cannot be sure it matches Python and defers to run.py).
func resolvePlain(p string) (string, bool) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", true
	}
	// The deepest existing ancestor decides: Python resolves links there and
	// keeps the missing tail as written.
	dir := abs
	for {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return abs, !samePath(real, dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, false
		}
		dir = parent
	}
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// isRelativeTo is PurePath.is_relative_to (case-insensitive on Windows).
func isRelativeTo(child, base string) bool {
	rel, err := filepath.Rel(base, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// pyTruthy is bool() of a json.loads value (decoded with UseNumber).
func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case json.Number:
		// int(...) / float(...) of the literal: overflow is inf (truthy),
		// underflow is 0.0 (falsy), exactly what ParseFloat reports.
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil {
			if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
				return f != 0 || math.IsInf(f, 0)
			}
			return true
		}
		return f != 0
	}
	return true
}

// loadJSONObject reads a JSON object the way json.loads would, or reports that
// this port cannot be sure (invalid UTF-8, a BOM, NaN, anything Go rejects).
func loadJSONObject(p string, maxBytes int64) (map[string]any, bool) {
	st, err := os.Stat(p)
	if err != nil || st.Size() > maxBytes {
		return nil, false
	}
	data, err := os.ReadFile(p)
	if err != nil || !utf8.Valid(data) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, false
	}
	if dec.More() {
		return nil, false
	}
	m, ok := v.(map[string]any)
	return m, ok
}

// claudeConfigDir is the CLAUDE_CONFIG_DIR rule shared by run.py and
// runtime_env.claude_home(): an absolute, existing, non-symlink directory
// ("" when unset). ok=false when it is set but not plainly usable: Python then
// expands ~ or warns and falls back, so this port defers to run.py.
func claudeConfigDir() (dir string, ok bool) {
	raw := pyStrip(os.Getenv("CLAUDE_CONFIG_DIR"))
	if raw == "" {
		return "", true
	}
	if strings.HasPrefix(raw, "~") || !filepath.IsAbs(raw) || !isDirFollow(raw) || isSymlink(raw) {
		return "", false
	}
	res, changed := resolvePlain(raw)
	if changed {
		return "", false
	}
	return res, true
}

// run.py's own checks (host disable switch, Cowork stand-down, consent, the
// runtime override) are in fd_run.go.

var safeMarketplaceName = regexp.MustCompile(`^[A-Za-z0-9._-]+\n?$`)

// isSafeSubdir is plugin_env._is_safe_subdir for link-free paths.
func isSafeSubdir(candidate, base string) bool {
	if !isDirFollow(candidate) || isSymlink(candidate) {
		return false
	}
	res, err := resolveStrict(candidate)
	if err != nil {
		return false
	}
	return !samePath(res, resolveLoose(base)) && isRelativeTo(res, resolveLoose(base))
}

// resolveLoose is Path.resolve(strict=False): the deepest existing ancestor is
// resolved (links, and on Windows 8.3 short names such as RUNNER~1), the
// missing tail is kept as written. resolvePlain only reports a move; this
// follows it, so a resolved candidate compares against a resolved base.
func resolveLoose(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	dir, tail := abs, ""
	for {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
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

// claudePluginDataIdentity is plugin_env.resolve_claude_plugin_data_env for
// the Claude runtime: the CLAUDE_PLUGIN_DATA dir when installed_plugins.json
// declares it as this plugin's, else "".
func claudePluginDataIdentity(home string) (string, bool) {
	dir, ok := claudeConfigDir()
	if !ok {
		return "", false
	}
	if dir == "" {
		dir = filepath.Join(home, ".claude")
	}
	envVal := os.Getenv("CLAUDE_PLUGIN_DATA")
	if envVal == "" {
		return "", true
	}
	resolved, changed := resolvePlain(envVal)
	if changed {
		return "", false
	}
	base := filepath.Join(dir, "plugins", "data")
	if !isSafeSubdir(resolved, base) {
		return "", true
	}
	registry := filepath.Join(dir, "plugins", "installed_plugins.json")
	if !isFileFollow(registry) {
		return "", true
	}
	st, err := os.Stat(registry)
	if err != nil {
		return "", false
	}
	if st.Size() > 1_048_576 {
		return "", true
	}
	data, err := os.ReadFile(registry)
	if err != nil {
		return "", false
	}
	if !utf8.Valid(data) {
		return "", true // json.load raises UnicodeDecodeError -> None
	}
	reg, ok := loadJSONObject(registry, 1_048_576)
	if !ok {
		var probe any
		if json.Unmarshal(data, &probe) == nil {
			return "", true // valid JSON, not a dict -> no candidates
		}
		return "", false
	}
	plugins := map[string]any{}
	if pv, present := reg["plugins"]; present {
		m, ok := pv.(map[string]any)
		if !ok {
			return "", true
		}
		plugins = m
	}
	for key := range plugins {
		if !strings.HasPrefix(key, "token-optimizer@") {
			continue
		}
		mkt := key[len("token-optimizer@"):]
		if !safeMarketplaceName.MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if !isSafeSubdir(cand, base) {
			continue
		}
		cres, changed := resolvePlain(cand)
		if changed {
			return "", false
		}
		if samePath(cres, resolved) {
			return resolved, true
		}
	}
	return "", true
}

// checkConsent is run.py's _check_consent, which the Python SessionStart and
// UserPromptSubmit runners import and call themselves (backfill write
// included). sure is always true now: every case fdConsent meets is decided.
func checkConsent() (allowed, sure bool) {
	return fdConsent(), true
}

// ---- run.py main() -------------------------------------------------------------

func remoteVMEnv() bool {
	switch strings.ToLower(pyStrip(os.Getenv("CLAUDE_CODE_REMOTE"))) {
	case "1", "true", "yes", "on":
		return true
	}
	if pyStrip(os.Getenv("CLAUDE_CODE_REMOTE_SESSION_ID")) != "" || pyStrip(os.Getenv("TOKEN_OPTIMIZER_CLOUD_KIT_VERSION")) != "" {
		return true
	}
	switch strings.ToLower(pyStrip(os.Getenv("TOKEN_OPTIMIZER_REMOTE_HOST"))) {
	case "cloud", "cowork":
		return true
	}
	return false
}

func insideGitWorkTree(p string) bool {
	cur := p
	for i := 0; i < 64; i++ {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
	return false
}

// bytecodePrefix is run.py's _bytecode_prefix_for ("" = none).
func bytecodePrefix(pluginRoot string) string {
	if pyStrip(os.Getenv("PYTHONPYCACHEPREFIX")) != "" {
		return ""
	}
	if !(remoteVMEnv() || insideGitWorkTree(pluginRoot)) {
		return ""
	}
	base := ""
	if runtime.GOOS == "windows" {
		if raw := pyStrip(os.Getenv("LOCALAPPDATA")); raw != "" && filepath.IsAbs(raw) {
			base = raw
		}
	} else if raw := pyStrip(os.Getenv("XDG_CACHE_HOME")); raw != "" && filepath.IsAbs(raw) {
		base = raw
	}
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		base = filepath.Join(home, ".cache")
	}
	return filepath.Join(base, "token-optimizer", "pycache")
}

func setEnv(env []string, key, value string) []string {
	return append(unsetEnv(env, key), key+"="+value)
}

func unsetEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == key || (runtime.GOOS == "windows" && strings.EqualFold(k, key)) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func pathParts(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
}

// pyStem is PurePath.stem.
func pyStem(p string) string {
	base := filepath.Base(p)
	if i := strings.LastIndex(base, "."); i > 0 && i < len(base)-1 {
		return base[:i]
	}
	return base
}

// planHook mirrors run.py main() up to the Popen. Every case is decided here:
// the front door has no run.py to ask (fd_run.go ports what used to be asked).
func planHook(runPy, scriptRel string, scriptArgs []string) hookPlan {
	exit := hookPlan{kind: planExit}

	runPyDir, err := resolveStrict(filepath.Dir(runPy))
	if err != nil {
		return exit // no hooks directory: nothing to dispatch
	}
	selfRoot := filepath.Dir(runPyDir)
	prRaw := pyStrip(os.Getenv("CLAUDE_PLUGIN_ROOT"))
	prefixRoot := selfRoot
	if prRaw != "" {
		prefixRoot = prRaw
	}
	prefix := bytecodePrefix(prefixRoot)

	if fdPluginDisabledByHost(prRaw) || fdCoworkStandDown(prRaw) {
		return exit
	}
	if scriptRel == "hooks/userpromptsubmit_runner.py" && pyStrip(os.Getenv("TOKEN_OPTIMIZER_HOOKS_USERPROMPTSUBMIT")) == "0" {
		return exit
	}
	if strings.ContainsRune(scriptRel, ':') {
		// A drive-relative path ("C:x.py"). hooks.json only ever names fixed
		// relative targets, so a colon never occurs; pathlib would at best
		// resolve it beside the root, and "do nothing" is the safe answer.
		return exit
	}
	if filepath.IsAbs(scriptRel) || strings.HasPrefix(scriptRel, "/") || strings.HasPrefix(scriptRel, "\\") {
		return exit
	}
	for _, part := range pathParts(scriptRel) {
		if part == ".." {
			return exit
		}
	}

	stale := prRaw != "" && !isDirFollow(prRaw)
	rootPath := selfRoot
	if prRaw != "" && !stale {
		rootPath = prRaw
	}
	rootResolved, err := resolveStrict(rootPath)
	if err != nil {
		return exit
	}
	// The script must be a file below the root; once the Python script is
	// gone, one that toidx serves keeps its place (rp_pyfree.go).
	scriptPath, ok := rpHookScriptPath(rootResolved, scriptRel, scriptArgs)
	if !ok {
		return exit
	}

	exempt := scriptRel == "hooks/userpromptsubmit_runner.py" || scriptRel == "hooks/sessionstart_runner.py"
	for i, a := range scriptArgs {
		if i >= 2 {
			break
		}
		if a == "ensure-health" || a == "consent" || a == "v5" {
			exempt = true
		}
	}
	if !exempt && !fdConsent() {
		return exit
	}

	env := os.Environ()
	env = setEnv(env, "PYTHONUTF8", "1")
	env = setEnv(env, "PYTHONIOENCODING", "utf-8")
	st := pyStem(scriptPath)
	if st == "stop_runner" || (len(scriptArgs) > 0 && scriptArgs[0] == "session-end-flush") {
		env = setEnv(env, "TOKEN_OPTIMIZER_HOOK_PARENT_PID", strconv.Itoa(os.Getppid()))
		// run.py drops an inherited start stamp; it sets one only on POSIX.
		env = unsetEnv(env, "TOKEN_OPTIMIZER_HOOK_PARENT_START")
	}
	if stale {
		env = setEnv(env, "CLAUDE_PLUGIN_ROOT", rootResolved)
	}
	if prefix != "" {
		env = setEnv(env, "PYTHONPYCACHEPREFIX", prefix)
	}
	// run.py resolves the runtime here (detect_runtime) and hands it to the
	// child; it only does so when the plugin's scripts directory exists.
	if isDirFollow(filepath.Join(rootResolved, "skills", "token-optimizer", "scripts")) {
		fdRuntimeWarn()
		env = setEnv(env, "TOKEN_OPTIMIZER_RUNTIME", "claude")
	}

	args := append([]string{filepath.Join(runPyDir, "module_runner.py"), filepath.Dir(scriptPath), st}, scriptArgs...)
	return hookPlan{kind: planFast, args: args, env: env, root: rootResolved}
}

// sourceDigest is native_index.source_digest(): SHA-256 over *.go, go.mod
// and go.sum of native/toidx, by name, line endings normalized.
func sourceDigest(dir string) (string, bool) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return "", false
	}
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	names = append(names, "go.mod", "go.sum")
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			return "", false
		}
		h.Write([]byte(n + "\x00"))
		h.Write(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// binaryMatchesSources: a release copy installed by hooks/toidx-bootstrap.ps1
// carries a "<exe>.digest" marker (the source digest the committed
// native/toidx.lock.json names); it may only run while the plugin's Go sources
// are the ones it was built from. A local build has no marker.
func binaryMatchesSources() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	want, err := os.ReadFile(exe + ".digest")
	if err != nil {
		return os.IsNotExist(err)
	}
	got, ok := cachedSourceDigest(filepath.Join(filepath.Dir(exe), "..", "toidx"))
	hookCacheSave()
	return ok && strings.TrimSpace(string(want)) == got
}

// hookTrace is a test hook (native/tests/hook_equivalence.py): it records
// which path was taken.
func hookTrace(kind string) {
	if trace := os.Getenv("TOIDX_HOOK_TRACE"); trace != "" {
		_ = os.WriteFile(trace, []byte(kind+"\n"), 0o600)
	}
}

// runHook is `toidx hook ...` (fd_front.go): `--root DIR script [args]`, or the
// legacy `run.py script [args]`. The exit code is always 0.
func runHook(args []string) int { return fdRunHook(args) }
