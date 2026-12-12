package platform

// hook.go: what the hook front door (the root package's hook.go) needs below
// the handlers: the hook state dir, path tests that follow or refuse links,
// the plugin-data identity, environment edits for child processes, and the
// source digest a release binary is matched against (sourceDigestInputs must
// agree with tokopt/source-digest.sh).

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// HookStateDir is where the hand-off logs and the hash cache live.
func HookStateDir() (string, bool) {
	home, ok := UserHome()
	if !ok {
		return "", false
	}
	return filepath.Join(home, ".cache", "token-optimizer", "native-hook"), true
}

func IsDirFollow(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func IsFileFollow(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

func IsSymlink(p string) bool {
	st, err := os.Lstat(p)
	return err == nil && st.Mode()&os.ModeSymlink != 0
}

func SamePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// IsRelativeTo is PurePath.is_relative_to (case-insensitive on Windows).
func IsRelativeTo(child, base string) bool {
	rel, err := filepath.Rel(base, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// LoadJSONObject reads a JSON object the way json.loads would (ReadJSONFile),
// in encoding/json shapes; ok=false for anything else (missing, over
// maxBytes, invalid UTF-8, a BOM, bad JSON, not an object).
func LoadJSONObject(p string, maxBytes int64) (map[string]any, bool) {
	f := readJSONFile(p, JSONFileOpts{MaxBytes: maxBytes})
	if f.State != JsonFileOK {
		return nil, false
	}
	m, ok := jsonPlain(f.V).(map[string]any) // new containers: the memo's value is not shared
	return m, ok
}

var SafeMarketplaceName = pyx.LazyRe(`^[A-Za-z0-9._-]+\n?$`)

// IsSafeSubdir is plugin_env._is_safe_subdir for link-free paths.
func IsSafeSubdir(candidate, base string) bool {
	if !IsDirFollow(candidate) || IsSymlink(candidate) {
		return false
	}
	res, err := ResolveStrict(candidate)
	if err != nil {
		return false
	}
	return !SamePath(res, ResolveLoose(base)) && IsRelativeTo(res, ResolveLoose(base))
}

// claudePluginDataIdentity is plugin_env.resolve_claude_plugin_data_env for
// the Claude runtime: the CLAUDE_PLUGIN_DATA dir when installed_plugins.json
// declares it as this plugin's, else "".
func claudePluginDataIdentity(home string) (string, bool) {
	dir, _ := ClaudeConfigDir()
	if dir == "" {
		dir = filepath.Join(home, ".claude")
	}
	envVal := os.Getenv("CLAUDE_PLUGIN_DATA")
	if envVal == "" {
		return "", true
	}
	resolved := ResolveLoose(envVal)
	base := filepath.Join(dir, "plugins", "data")
	if !IsSafeSubdir(resolved, base) {
		return "", true
	}
	registry := filepath.Join(dir, "plugins", "installed_plugins.json")
	if !IsFileFollow(registry) {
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
	reg, ok := LoadJSONObject(registry, 1_048_576)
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
		if !SafeMarketplaceName().MatchString(mkt) {
			continue
		}
		cand := filepath.Join(base, "token-optimizer-"+mkt)
		if !IsSafeSubdir(cand, base) {
			continue
		}
		if SamePath(ResolveLoose(cand), resolved) {
			return resolved, true
		}
	}
	return "", true
}

func SetEnv(env []string, key, value string) []string {
	return append(UnsetEnv(env, key), key+"="+value)
}

func UnsetEnv(env []string, key string) []string {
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

func PathParts(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' })
}

// PathStem is PurePath.stem.
func PathStem(p string) string {
	base := filepath.Base(p)
	if i := strings.LastIndex(base, "."); i > 0 && i < len(base)-1 {
		return base[:i]
	}
	return base
}

// sourceDigestInputs lists the files a release binary is built from, as paths
// relative to dir (the module root) with "/" separators, in two sorted groups:
//
//   - code: every *.go file at any depth, plus go.mod and go.sum, and the
//     PGO profile default.pgo at the root when there is one;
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
	inputs, ok := sourceDigestWalk(dir, false)
	if !ok {
		return nil, false
	}
	names := make([]string, len(inputs))
	for i, in := range inputs {
		names[i] = in.rel
	}
	return names, true
}

// sourceInput is one file sourceDigestInputs lists. info is the walk's
// DirEntry.Info (on Windows it comes from the directory listing, no extra
// syscall); it is nil when not asked for, when Info failed, and for go.mod and
// go.sum, which are added outside the walk.
type sourceInput struct {
	rel  string
	info fs.FileInfo
}

// sourceDigestWalk is sourceDigestInputs with each file's DirEntry.Info when
// withInfo is set (CachedSourceDigest's fingerprint).
func sourceDigestWalk(dir string, withInfo bool) ([]sourceInput, bool) {
	var code, assets []sourceInput
	entry := func(rel string, d fs.DirEntry) sourceInput {
		in := sourceInput{rel: rel}
		if withInfo {
			if info, err := d.Info(); err == nil {
				in.info = info
			}
		}
		return in
	}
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
				assets = append(assets, entry(rel, d))
			}
		case strings.HasSuffix(name, ".go"), rel == sourceDigestPGO:
			code = append(code, entry(rel, d))
		}
		return nil
	})
	if err != nil {
		return nil, false
	}
	code = append(code, sourceInput{rel: "go.mod"}, sourceInput{rel: "go.sum"})
	byRel := func(s []sourceInput) func(i, j int) bool {
		return func(i, j int) bool { return s[i].rel < s[j].rel }
	}
	sort.Slice(code, byRel(code))
	sort.Slice(assets, byRel(assets))
	return append(code, assets...), true
}

// sourceDigestPGO is the profile `go build` (-pgo=auto, the default) reads
// from the main package's directory, the module root: it changes the code the
// compiler emits, so it is a source. Hashed as is (it is binary).
const sourceDigestPGO = "default.pgo"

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

// SourceDigest is native_index.source_digest(): SHA-256 over the files
// sourceDigestInputs lists, each as its name, NUL, content, NUL. Line endings
// are normalized (CRLF to LF) except in .woff2 fonts and default.pgo, which
// are hashed as is.
func SourceDigest(dir string) (string, bool) {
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
		if strings.HasSuffix(n, ".woff2") || n == sourceDigestPGO {
			h.Write(data)
		} else {
			h.Write(bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n")))
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), true
}

// PluginExeRel is the binary under the plugin root: hooks/hooks.json runs it,
// hooks/tokopt-bootstrap.ps1 installs it (git-ignored). Up to 6.0.x it was
// LegacyExeRel (legacy.go).
const PluginExeRel = "tokopt/bin/tokopt.exe"

// PluginExe is root's binary.
func PluginExe(root string) string { return filepath.Join(root, filepath.FromSlash(PluginExeRel)) }
