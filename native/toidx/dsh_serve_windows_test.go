//go:build windows

package main

// Security checks of `dashboard --serve`. Everything lives under t.TempDir();
// no server listens and no process is started.

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDshSessionTurnsRefusesAJunctionOutOfProjects(t *testing.T) {
	dir := t.TempDir()
	claude := filepath.Join(dir, "claude")
	projects := filepath.Join(claude, "projects")
	outside := filepath.Join(dir, "outside")
	t.Setenv("USERPROFILE", dir)
	t.Setenv("LOCALAPPDATA", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	own := filepath.Join(projects, "own", "a.jsonl")
	token := filepath.Join(dir, "token")
	for path, text := range map[string]string{own: "{}\n", filepath.Join(outside, "secret.jsonl"): "{}\n",
		token: "0123456789abcdef0123"} {
		if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	pgTestJunction(t, filepath.Join(projects, "link"), outside)

	s := &dshServer{claudeDir: claude, tokenPath: token, port: 8080}
	body := pyDumps(pyObj{{"jsonl_path", filepath.Join(projects, "link", "secret.jsonl")}}, true, false)
	r := httptest.NewRequest(http.MethodPost, "/api/session-turns", strings.NewReader(body))
	r.Host = "localhost:8080"
	r.Header.Set("Origin", "http://localhost:8080")
	r.Header.Set("X-TO-Token", "0123456789abcdef0123")
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "invalid session path") {
		t.Errorf("transcript behind a junction: %d %s", w.Code, w.Body)
	}

	if !dshOpensUnder(own, projects) {
		t.Error("a transcript inside projects was refused")
	}
	// A relocated projects directory (itself a junction) stays usable.
	moved := filepath.Join(dir, "moved")
	pgTestJunction(t, moved, projects)
	if !dshOpensUnder(filepath.Join(moved, "own", "a.jsonl"), moved) {
		t.Error("a transcript under a junctioned projects directory was refused")
	}
}

func TestDshBatchInterpreterRefusesShellCharacters(t *testing.T) {
	for _, c := range []struct {
		program, arg string
		unsafe       bool
	}{
		{`C:\py\python.bat`, "x&calc", true},
		{`C:\py\python.CMD`, `x" | calc`, true},
		{`C:\py\python.bat. `, "%PATH%", true},
		{`C:\py\python.bat`, "my-server", false},
		{`C:\py\python.exe`, "x&calc", false},
	} {
		if got := dshBatchArgsUnsafe(c.program, []string{"mcp/disable", c.arg}); got != c.unsafe {
			t.Errorf("dshBatchArgsUnsafe(%q, %q) = %v", c.program, c.arg, got)
		}
	}
}
