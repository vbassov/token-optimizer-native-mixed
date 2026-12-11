package main

// tokopt hook: the hook front door (Windows only; see tokopt/README.md,
// "Hooks").
//
// hooks/hooks.json runs `tokopt hook --root <plugin root> <script_rel> [args...]`
// directly (fd_front.go is the entry). planHook below decides what the hook
// should do:
//
//   - exit: exit 0 without running anything (plugin disabled, the Cowork copy
//     standing down, consent opted out, a bad target path, the prompt hook
//     switched off).
//   - fast: run the handler (posttool.go, prr_hook.go, ups_run.go,
//     rg_handoff.go). What it cannot judge it leaves alone and logs why.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

type hookPlanKind int

const (
	planExit hookPlanKind = iota
	planFast
)

type hookPlan struct {
	kind hookPlanKind
	env  []string // fast: environment for processes the handler starts
	root string   // fast: the resolved plugin root the target lives in
}

func stripSpace(s string) string {
	s = stripSpaceLeft(s)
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

// hookStateDir is where the hand-off logs and the hash cache live.
func hookStateDir() (string, bool) {
	home, ok := userHome()
	if !ok {
		return "", false
	}
	return filepath.Join(home, ".cache", "token-optimizer", "native-hook"), true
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

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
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

// loadJSONObject reads a JSON object the way json.loads would (readJSONFile),
// in encoding/json shapes; ok=false for anything else (missing, over
// maxBytes, invalid UTF-8, a BOM, bad JSON, not an object).
func loadJSONObject(p string, maxBytes int64) (map[string]any, bool) {
	f := readJSONFile(p, jsonFileOpts{maxBytes: maxBytes})
	if f.state != jsonFileOK {
		return nil, false
	}
	m, ok := jsonPlain(f.v).(map[string]any)
	return m, ok
}

// run.py's own checks (host disable switch, Cowork stand-down, consent, the
// runtime override) are in fd_run.go.

var safeMarketplaceName = lazyRe(`^[A-Za-z0-9._-]+\n?$`)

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

// claudePluginDataIdentity is plugin_env.resolve_claude_plugin_data_env for
// the Claude runtime: the CLAUDE_PLUGIN_DATA dir when installed_plugins.json
// declares it as this plugin's, else "".
func claudePluginDataIdentity(home string) (string, bool) {
	dir, _ := claudeConfigDir()
	if dir == "" {
		dir = filepath.Join(home, ".claude")
	}
	envVal := os.Getenv("CLAUDE_PLUGIN_DATA")
	if envVal == "" {
		return "", true
	}
	resolved := resolveLoose(envVal)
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
		return "", true // not JSON or not an object -> no candidates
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
		if !safeMarketplaceName().MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if !isSafeSubdir(cand, base) {
			continue
		}
		if samePath(resolveLoose(cand), resolved) {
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

func setEnv(env []string, key, value string) []string {
	return append(unsetEnv(env, key), key+"="+value)
}

func unsetEnv(env []string, key string) []string {
	out := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func pathParts(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
}

// pathStem is PurePath.stem.
func pathStem(p string) string {
	base := filepath.Base(p)
	if i := strings.LastIndex(base, "."); i > 0 && i < len(base)-1 {
		return base[:i]
	}
	return base
}

// planHook mirrors run.py main() up to the dispatch (fd_run.go has its
// checks). root is the plugin root the command line names.
func planHook(root, scriptRel string, scriptArgs []string) hookPlan {
	exit := hookPlan{kind: planExit}

	hooksDir, err := resolveStrict(filepath.Join(root, "hooks"))
	if err != nil {
		return exit // no hooks directory: nothing to dispatch
	}
	selfRoot := filepath.Dir(hooksDir)
	prRaw := stripSpace(os.Getenv("CLAUDE_PLUGIN_ROOT"))

	if fdPluginDisabledByHost(prRaw) || fdCoworkStandDown(prRaw) {
		return exit
	}
	if scriptRel == "hooks/userpromptsubmit_runner.py" && stripSpace(os.Getenv("TOKEN_OPTIMIZER_HOOKS_USERPROMPTSUBMIT")) == "0" {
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
	// gone, one that tokopt serves keeps its place (rp_pyfree.go).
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
	st := pathStem(scriptPath)
	if st == "stop_runner" || (len(scriptArgs) > 0 && scriptArgs[0] == "session-end-flush") {
		env = setEnv(env, "TOKEN_OPTIMIZER_HOOK_PARENT_PID", strconv.Itoa(os.Getppid()))
		// run.py drops an inherited start stamp; it sets one only on POSIX.
		env = unsetEnv(env, "TOKEN_OPTIMIZER_HOOK_PARENT_START")
	}
	if stale {
		env = setEnv(env, "CLAUDE_PLUGIN_ROOT", rootResolved)
	}
	fdRuntimeWarn()
	env = setEnv(env, "TOKEN_OPTIMIZER_RUNTIME", "claude")
	return hookPlan{kind: planFast, env: env, root: rootResolved}
}

// sourceDigestInputs lists the files a release binary is built from, as paths
// relative to dir (the module root) with "/" separators, in two sorted groups:
//
//   - code: every *.go file at any depth, plus go.mod and go.sum;
//   - assets: every file under a directory named dbassets, which
//     //go:embed dbassets embeds.
//
// The walk skips names starting with "." or "_" at any depth (the go tool and
// go:embed ignore them), and outside dbassets also directories named testdata
// and any subdirectory holding its own go.mod (a nested module such as
// pricerefresh, which ./... leaves out too). Under dbassets it also skips OS
// and editor junk (sourceDigestJunk) that a scanner or Explorer may drop into
// an installed copy: the binary never reads those, so they must not make it
// look stale. On a flat module this is exactly the set the rule had before
// subdirectories existed. The same set, order and rules live in
// tokopt/source-digest.sh; native.yml fails when the two disagree, and
// TestSourceDigestCoversBuild checks the set against `go list`.
func sourceDigestInputs(dir string) ([]string, bool) {
	var code, assets []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == dir {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		name := d.Name()
		if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		inAssets := sourceDigestUnderAssets(rel)
		if d.IsDir() {
			if inAssets {
				return nil
			}
			if name == "testdata" {
				return filepath.SkipDir
			}
			if _, err := os.Lstat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		switch {
		case inAssets:
			if !sourceDigestJunk(name) {
				assets = append(assets, rel)
			}
		case strings.HasSuffix(name, ".go"):
			code = append(code, rel)
		}
		return nil
	})
	if err != nil {
		return nil, false
	}
	code = append(code, "go.mod", "go.sum")
	sort.Strings(code)
	sort.Strings(assets)
	return append(code, assets...), true
}

// sourceDigestUnderAssets reports a path (relative, "/"-separated) that lies
// inside a directory named dbassets.
func sourceDigestUnderAssets(rel string) bool {
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		if part == "dbassets" {
			return true
		}
	}
	return false
}

// sourceDigestJunk reports an asset name that is OS or editor junk, never a
// real asset: desktop.ini, Thumbs.db (any case) and backups ending in "~".
func sourceDigestJunk(name string) bool {
	return strings.EqualFold(name, "desktop.ini") || strings.EqualFold(name, "Thumbs.db") || strings.HasSuffix(name, "~")
}

// sourceDigest is native_index.source_digest(): SHA-256 over the files
// sourceDigestInputs lists, each as its name, NUL, content, NUL. Line endings
// are normalized (CRLF to LF) except in .woff2 fonts, which are hashed as is.
func sourceDigest(dir string) (string, bool) {
	names, ok := sourceDigestInputs(dir)
	if !ok {
		return "", false
	}
	h := sha256.New()
	for _, n := range names {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(n)))
		if err != nil {
			return "", false
		}
		h.Write([]byte(n + "\x00"))
		if strings.HasSuffix(n, ".woff2") {
			h.Write(data)
		} else {
			h.Write(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// pluginExeRel is the binary under the plugin root: hooks/hooks.json runs it,
// hooks/tokopt-bootstrap.ps1 installs it (git-ignored). Up to 6.0.x it was
// legacyExeRel (legacy.go).
const pluginExeRel = "tokopt/bin/tokopt.exe"

// pluginExe is root's binary.
func pluginExe(root string) string { return filepath.Join(root, filepath.FromSlash(pluginExeRel)) }

// binaryMatchesSources: a release copy installed by hooks/tokopt-bootstrap.ps1
// carries a "<exe>.digest" marker (the source digest the committed
// tokopt/tokopt.lock.json names); it may only run while the plugin's Go sources
// are the ones it was built from. A local build has no marker. The binary is
// installed at <plugin>/tokopt/bin/tokopt.exe and the sources are
// <plugin>/tokopt, its parent's parent.
func binaryMatchesSources() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	want, err := os.ReadFile(exe + ".digest")
	if err != nil {
		return os.IsNotExist(err)
	}
	got, ok := cachedSourceDigest(filepath.Dir(filepath.Dir(exe)))
	hookCacheSave()
	return ok && strings.TrimSpace(string(want)) == got
}

// hookTrace is a test hook (tokopt/rehearsal.ps1): it records
// which path was taken.
func hookTrace(kind string) {
	if trace := os.Getenv("TOKOPT_HOOK_TRACE"); trace != "" {
		_ = os.WriteFile(trace, []byte(kind+"\n"), 0o600)
	}
}

// runHook is `tokopt hook --root DIR script [args]` (fd_front.go). The exit
// code is always 0.
func runHook(args []string) int { return fdRunHook(args) }
