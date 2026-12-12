package platform

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

func writeDigestTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func digestTreeFiles() map[string]string {
	return map[string]string{
		"a.go":                       "package main\n",
		"b.go":                       "package main\r\n// crlf\r\n",
		"go.mod":                     "module x\n",
		"go.sum":                     "x v1 h1:y\n",             // the script assumes Go sources end in a newline
		"default.pgo":                "\x1f\x8b\x00\r\n\x00pgo", // binary, hashed as is
		"dbassets/dashboard.html":    "<html>\r\n<b>a\rb</b>\r\n</html>",
		"dbassets/a-b.js":            "var a = 1;\n",
		"dbassets/a/b.js":            "var b = 2;\n",
		"dbassets/fonts/f.woff2":     "\x00\r\n\x01wOF2\r\n",
		"dbassets/fonts/OFL-One.txt": "licence\r\nno final newline",
		// Packages below the module root and an asset folder that moved with one.
		"internal/x/c.go":            "package x\n",
		"internal/x/c_test.go":       "package x\r\n",
		"internal/y/dbassets/z.js":   "var z = 3;\n",
		"internal/y/dbassets/b/w.js": "var w = 4;\r\n",
	}
}

// digestJunkFiles are files under dbassets/ that are not embedded or are junk.
func digestJunkFiles() map[string]string {
	return map[string]string{
		"dbassets/desktop.ini":          "[.ShellClassInfo]\r\n",
		"dbassets/fonts/Desktop.INI":    "x",
		"dbassets/Thumbs.db":            "\x00\x01",
		"dbassets/a/thumbs.DB":          "\x00",
		"dbassets/dashboard.html~":      "backup\n",
		"dbassets/a/b.js~":              "backup\n",
		"dbassets/.DS_Store":            "\x00",
		"dbassets/a/.hidden.js":         "x\n",
		"dbassets/_draft.js":            "x\n",
		"dbassets/.git/config":          "x\n",
		"dbassets/_old/kept-out.js":     "x\n",
		"dbassets/a/_tmp/deeper/one.js": "x\n",
		"internal/y/dbassets/Thumbs.db": "\x00",
		"internal/y/dbassets/_old.js":   "x\n",
		// Not part of the build: a nested module, testdata, names the go tool
		// ignores, and files that are neither Go nor under dbassets.
		"pricerefresh/go.mod":         "module p\n",
		"pricerefresh/main.go":        "package main\n",
		"pricerefresh/sub/more.go":    "package sub\n",
		"testdata/t.go":               "package main\n",
		"internal/x/testdata/t.go":    "package x\n",
		"_x/x.go":                     "package x\n",
		".git/hooks/h.go":             "package h\n",
		"internal/_y/y.go":            "package y\n",
		"internal/x/.z.go":            "package x\n",
		"_skip.go":                    "package main\n",
		"README.md":                   "readme\n",
		"tokopt.lock.json":            "{}\n",
		"dist/tokopt.exe":             "MZ\n",
		"internal/x/notes.txt":        "notes\n",
		"internal/x/assets/style.css": "x\n",
		"internal/x/default.pgo":      "x\n", // go build reads only the main package's
	}
}

// The embedded dashboard files are part of the release binary, so a change to
// one of them must change the digest (and with it the release tag).
func TestSourceDigestCoversDashboardAssets(t *testing.T) {
	dir := t.TempDir()
	writeDigestTree(t, dir, digestTreeFiles())
	base, ok := SourceDigest(dir)
	if !ok {
		t.Fatal("sourceDigest failed")
	}
	for _, name := range []string{"dbassets/dashboard.html", "dbassets/fonts/f.woff2", "dbassets/a/b.js",
		"a.go", "go.sum", "default.pgo", "internal/x/c.go", "internal/x/c_test.go", "internal/y/dbassets/z.js", "internal/y/dbassets/b/w.js"} {
		writeDigestTree(t, dir, map[string]string{name: "changed\n"})
		got, ok := SourceDigest(dir)
		if !ok || got == base {
			t.Fatalf("changing %s did not change the digest", name)
		}
		writeDigestTree(t, dir, map[string]string{name: digestTreeFiles()[name]})
		if again, _ := SourceDigest(dir); again != base {
			t.Fatalf("restoring %s did not restore the digest", name)
		}
	}
	writeDigestTree(t, dir, map[string]string{"internal/z/new.go": "package z\n"})
	if got, _ := SourceDigest(dir); got == base {
		t.Fatal("adding a Go file in a subdirectory did not change the digest")
	}
	if err := os.RemoveAll(filepath.Join(dir, "internal", "z")); err != nil {
		t.Fatal(err)
	}
	writeDigestTree(t, dir, map[string]string{"dbassets/new.js": "x\n"})
	if got, _ := SourceDigest(dir); got == base {
		t.Fatal("adding an asset did not change the digest")
	}
	// CRLF in a text asset is not a change; in a font it is.
	writeDigestTree(t, dir, map[string]string{"dbassets/new.js": "x\r\n"})
	withCRLF, _ := SourceDigest(dir)
	writeDigestTree(t, dir, map[string]string{"dbassets/new.js": "x\n"})
	if lf, _ := SourceDigest(dir); lf != withCRLF {
		t.Fatal("CRLF in a text asset changed the digest")
	}
	// Files go:embed skips and OS or editor junk are not assets, and files
	// outside the build are not sources: they must not change the digest, or an
	// installed copy would look stale. Sorted, so a nested module's go.mod is
	// in place before its Go files.
	junk := digestJunkFiles()
	names := make([]string, 0, len(junk))
	for name := range junk {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		writeDigestTree(t, dir, map[string]string{name: "junk\n"})
		if got, _ := SourceDigest(dir); got != withCRLF {
			t.Fatalf("junk file %s changed the digest", name)
		}
	}
	// The cached digest (the hook front door's) must agree and track assets.
	if c, ok := CachedSourceDigest(dir); !ok || c != withCRLF {
		t.Fatalf("cachedSourceDigest = %q, want %q", c, withCRLF)
	}
}

// tokopt/source-digest.sh is what native-release.yml tags a release with; it
// must give what the binary computes (native.yml checks the real tree too).
// It hashes its own folder, or the folder named as its argument.
func TestSourceDigestMatchesShellScript(t *testing.T) {
	bash := ""
	for _, c := range []string{`C:\Program Files\Git\bin\bash.exe`, "bash"} {
		if p, err := exec.LookPath(c); err == nil {
			bash = p
			break
		}
	}
	if bash == "" {
		t.Skip("no bash")
	}
	script := filepath.Join(testkit.ModuleDir(t), "source-digest.sh")
	data, err := os.ReadFile(script)
	if err != nil {
		t.Skip("no source-digest.sh")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "tokopt")
	writeDigestTree(t, dir, digestTreeFiles())
	writeDigestTree(t, dir, digestJunkFiles())
	writeDigestTree(t, dir, map[string]string{"source-digest.sh": string(data)})
	want, ok := SourceDigest(dir)
	if !ok {
		t.Fatal("sourceDigest failed")
	}
	out, err := exec.Command(bash, filepath.ToSlash(filepath.Join(dir, "source-digest.sh"))).Output()
	if err != nil {
		t.Skipf("bash cannot run the script here: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("source-digest.sh = %s, sourceDigest = %s", got, want)
	}
	// Another tree, named by argument (how a release copy is checked by hand).
	other := filepath.Join(root, "other")
	writeDigestTree(t, other, digestTreeFiles())
	writeDigestTree(t, other, map[string]string{"internal/x/c.go": "package x\n\n// other\n"})
	wantOther, _ := SourceDigest(other)
	if wantOther == want {
		t.Fatal("a changed tree kept its digest")
	}
	out, err = exec.Command(bash, filepath.ToSlash(script), filepath.ToSlash(other)).Output()
	if err != nil {
		t.Fatalf("source-digest.sh <dir>: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != wantOther {
		t.Fatalf("source-digest.sh <dir> = %s, sourceDigest = %s", got, wantOther)
	}
}

// The digest must cover every file the go tool compiles or embeds into the
// module, wherever a package or its go:embed folder lives. A file it missed
// could change without the release copy of the binary looking stale.
func TestSourceDigestCoversBuild(t *testing.T) {
	gotool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go tool")
	}
	root := testkit.ModuleDir(t)
	cmd := exec.Command(gotool, "list", "-json", "./...")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	inputs, ok := sourceDigestInputs(root)
	if !ok {
		t.Fatal("sourceDigestInputs failed")
	}
	have := map[string]bool{}
	for _, n := range inputs {
		have[n] = true
	}
	for _, n := range []string{"go.mod", "go.sum"} {
		if !have[n] {
			t.Errorf("%s is not in the digest", n)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	pkgs, embeds := 0, 0
	for dec.More() {
		var p struct {
			ImportPath                                   string
			Dir                                          string
			GoFiles, CgoFiles, TestGoFiles, XTestGoFiles []string
			IgnoredGoFiles, EmbedFiles                   []string
			TestEmbedFiles, XTestEmbedFiles              []string
		}
		if err := dec.Decode(&p); err != nil {
			t.Fatalf("go list output: %v", err)
		}
		pkgs++
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil || strings.HasPrefix(rel, "..") {
			t.Fatalf("package %s lies outside %s", p.ImportPath, root)
		}
		for _, list := range [][]string{p.GoFiles, p.CgoFiles, p.TestGoFiles, p.XTestGoFiles, p.IgnoredGoFiles,
			p.EmbedFiles, p.TestEmbedFiles, p.XTestEmbedFiles} {
			for _, f := range list {
				name := filepath.ToSlash(filepath.Join(rel, filepath.FromSlash(f)))
				if !have[name] {
					t.Errorf("%s (package %s) is built but not in the source digest", name, p.ImportPath)
				}
			}
		}
		embeds += len(p.EmbedFiles)
	}
	if pkgs == 0 || embeds == 0 {
		t.Fatalf("go list found %d packages and %d embedded files; expected some of both", pkgs, embeds)
	}
}

// The cache fingerprint takes size and mtime from the walk's DirEntry.Info;
// they must be what os.Stat reports, or a changed file could keep a stale digest.
func TestSourceDigestWalkInfoMatchesStat(t *testing.T) {
	root := testkit.ModuleDir(t)
	inputs, ok := sourceDigestWalk(root, true)
	if !ok {
		t.Fatal("sourceDigestWalk failed")
	}
	withInfo := 0
	for _, in := range inputs {
		if in.info == nil {
			if in.rel != "go.mod" && in.rel != "go.sum" {
				t.Errorf("%s has no walk info", in.rel)
			}
			continue
		}
		withInfo++
		st, err := os.Stat(filepath.Join(root, filepath.FromSlash(in.rel)))
		if err != nil {
			t.Fatalf("stat %s: %v", in.rel, err)
		}
		if st.Size() != in.info.Size() || !st.ModTime().Equal(in.info.ModTime()) {
			t.Errorf("%s: walk says %d bytes at %v, os.Stat %d bytes at %v",
				in.rel, in.info.Size(), in.info.ModTime(), st.Size(), st.ModTime())
		}
	}
	if withInfo == 0 {
		t.Fatal("no input carried walk info")
	}
}
