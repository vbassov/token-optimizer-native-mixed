package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
		"go.sum":                     "x v1 h1:y\n", // the script assumes Go sources end in a newline
		"dbassets/dashboard.html":    "<html>\r\n<b>a\rb</b>\r\n</html>",
		"dbassets/a-b.js":            "var a = 1;\n",
		"dbassets/a/b.js":            "var b = 2;\n",
		"dbassets/fonts/f.woff2":     "\x00\r\n\x01wOF2\r\n",
		"dbassets/fonts/OFL-One.txt": "licence\r\nno final newline",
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
	}
}

// The embedded dashboard files are part of the release binary, so a change to
// one of them must change the digest (and with it the release tag).
func TestSourceDigestCoversDashboardAssets(t *testing.T) {
	dir := t.TempDir()
	writeDigestTree(t, dir, digestTreeFiles())
	base, ok := sourceDigest(dir)
	if !ok {
		t.Fatal("sourceDigest failed")
	}
	for _, name := range []string{"dbassets/dashboard.html", "dbassets/fonts/f.woff2", "dbassets/a/b.js"} {
		writeDigestTree(t, dir, map[string]string{name: "changed\n"})
		got, ok := sourceDigest(dir)
		if !ok || got == base {
			t.Fatalf("changing %s did not change the digest", name)
		}
		writeDigestTree(t, dir, map[string]string{name: digestTreeFiles()[name]})
		if again, _ := sourceDigest(dir); again != base {
			t.Fatalf("restoring %s did not restore the digest", name)
		}
	}
	writeDigestTree(t, dir, map[string]string{"dbassets/new.js": "x\n"})
	if got, _ := sourceDigest(dir); got == base {
		t.Fatal("adding an asset did not change the digest")
	}
	// CRLF in a text asset is not a change; in a font it is.
	writeDigestTree(t, dir, map[string]string{"dbassets/new.js": "x\r\n"})
	withCRLF, _ := sourceDigest(dir)
	writeDigestTree(t, dir, map[string]string{"dbassets/new.js": "x\n"})
	if lf, _ := sourceDigest(dir); lf != withCRLF {
		t.Fatal("CRLF in a text asset changed the digest")
	}
	// Files go:embed skips and OS or editor junk are not assets: they must not
	// change the digest, or an installed copy would look stale.
	for name := range digestJunkFiles() {
		writeDigestTree(t, dir, map[string]string{name: "junk\n"})
		if got, _ := sourceDigest(dir); got != withCRLF {
			t.Fatalf("junk file %s changed the digest", name)
		}
	}
	// The cached digest (the hook front door's) must agree and track assets.
	if c, ok := cachedSourceDigest(dir); !ok || c != withCRLF {
		t.Fatalf("cachedSourceDigest = %q, want %q", c, withCRLF)
	}
}

// native/source-digest.sh is what native-release.yml tags a release with; it
// must give what the binary computes (native.yml checks the real tree too).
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
	script, err := filepath.Abs(filepath.Join("..", "source-digest.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(script); err != nil {
		t.Skip("no source-digest.sh")
	}
	root := t.TempDir()
	native := filepath.Join(root, "native")
	dir := filepath.Join(native, "toidx")
	writeDigestTree(t, dir, digestTreeFiles())
	writeDigestTree(t, dir, digestJunkFiles())
	data, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	writeDigestTree(t, native, map[string]string{"source-digest.sh": string(data)})
	out, err := exec.Command(bash, filepath.ToSlash(filepath.Join(native, "source-digest.sh"))).Output()
	if err != nil {
		t.Skipf("bash cannot run the script here: %v", err)
	}
	want, ok := sourceDigest(dir)
	if !ok {
		t.Fatal("sourceDigest failed")
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("source-digest.sh = %s, sourceDigest = %s", got, want)
	}
}
