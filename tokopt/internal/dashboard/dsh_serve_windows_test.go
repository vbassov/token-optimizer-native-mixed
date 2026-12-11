//go:build windows

package dashboard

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

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The token and every change are for a loopback client with a local Origin
// (scheme, host and port digits only) and a localhost Host, in any --host mode.
func TestDshTokenAndChangesNeedALoopbackPeer(t *testing.T) {
	const tok = "0123456789abcdef0123"
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte(tok), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &dshServer{tokenPath: tokenPath, port: 8080, claudeDir: t.TempDir()}
	do := func(method, path, peer string, hdr map[string]string, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.RemoteAddr, r.Host = peer, "localhost:8080"
		for k, v := range hdr {
			if k == "Host" {
				r.Host = v
			} else {
				r.Header.Set(k, v)
			}
		}
		if body != "" {
			r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	const local, lan = "127.0.0.1:50000", "192.0.2.7:50000"

	// the token
	for _, peer := range []string{local, "[::1]:50000", "[::ffff:127.0.0.1]:50000"} {
		w := do("GET", "/api/token", peer, nil, "")
		if w.Code != 200 || !strings.Contains(w.Body.String(), tok) {
			t.Errorf("token for loopback peer %s: %d %s", peer, w.Code, w.Body)
		}
	}
	w := do("GET", "/api/token", local, map[string]string{"Origin": "http://[::1]:8080"}, "")
	if w.Code != 200 || w.Header().Get("Access-Control-Allow-Origin") != "http://[::1]:8080" {
		t.Errorf("token for the [::1] page: %d, allow-origin %q", w.Code, w.Header().Get("Access-Control-Allow-Origin"))
	}
	for name, c := range map[string]struct {
		peer string
		hdr  map[string]string
	}{
		"LAN peer":          {lan, map[string]string{"Origin": "http://localhost:8080"}},
		"zoned peer":        {"[fe80::1%12]:50000", nil},
		"origin with path":  {local, map[string]string{"Origin": "http://localhost:8080/x"}},
		"origin, no digits": {local, map[string]string{"Origin": "http://localhost:"}},
		"https origin":      {local, map[string]string{"Origin": "https://localhost:8080"}},
		"foreign origin":    {local, map[string]string{"Origin": "http://localhost.evil.example:8080"}},
		"port not digits":   {local, map[string]string{"Host": "localhost:80a"}},
		"rebound name":      {local, map[string]string{"Host": "evil.example:8080"}},
	} {
		w := do("GET", "/api/token", c.peer, c.hdr, "")
		if w.Code != 403 || strings.Contains(w.Body.String(), tok) {
			t.Errorf("token, %s: %d %s", name, w.Code, w.Body)
		}
	}
	if w := do("GET", "/api/token", lan, nil, ""); w.Body.String() != `{"ok": false, "msg": "loopback-only"}` {
		t.Errorf("LAN token body = %s", w.Body)
	}

	// changes: an unknown route answers 404 only once every check passed
	good := map[string]string{"Origin": "http://localhost:8080", "X-TO-Token": tok}
	with := func(k, v string) map[string]string {
		h := map[string]string{}
		for a, b := range good {
			h[a] = b
		}
		h[k] = v
		return h
	}
	body := `{"name":"x"}`
	if w := do("POST", "/api/none", local, good, body); w.Code != 404 {
		t.Fatalf("authorised POST: %d %s", w.Code, w.Body)
	}
	for name, c := range map[string]struct {
		peer, hdrK, hdrV, want string
		code                   int
	}{
		"LAN peer":         {lan, "", "", "loopback-only", 403},
		"no origin":        {local, "Origin", "", "invalid origin", 403},
		"origin with path": {local, "Origin", "http://127.0.0.1:8080/", "invalid origin", 403},
		"foreign host":     {local, "Host", "lan.example:8080", "Misdirected Request", 421},
		"port not digits":  {local, "Host", "localhost:8080x", "Misdirected Request", 421},
		"wrong token":      {local, "X-TO-Token", "nope", "invalid token", 403},
	} {
		h := good
		if c.hdrK != "" {
			h = with(c.hdrK, c.hdrV)
		}
		w := do("POST", "/api/none", c.peer, h, body)
		if w.Code != c.code || !strings.Contains(w.Body.String(), c.want) {
			t.Errorf("POST, %s: %d %s", name, w.Code, w.Body)
		}
	}

	// CORS names only this server's own localhost origins
	for origin, want := range map[string]string{"http://[::1]:8080": "http://[::1]:8080",
		"http://localhost:8080": "http://localhost:8080", "http://localhost:9999": "", "http://lan.example:8080": ""} {
		w := do("OPTIONS", "/api/token", local, map[string]string{"Origin": origin}, "")
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("OPTIONS from %s: allow-origin %q, want %q", origin, got, want)
		}
	}
}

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
	testkit.PgTestJunction(t, filepath.Join(projects, "link"), outside)

	s := &dshServer{claudeDir: claude, tokenPath: token, port: 8080}
	body := pyx.JsonDumps(pyx.JsonObj{{K: "jsonl_path", V: filepath.Join(projects, "link", "secret.jsonl")}}, true, false)
	r := httptest.NewRequest(http.MethodPost, "/api/session-turns", strings.NewReader(body))
	r.RemoteAddr, r.Host = "127.0.0.1:50000", "localhost:8080"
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
	testkit.PgTestJunction(t, moved, projects)
	if !dshOpensUnder(filepath.Join(moved, "own", "a.jsonl"), moved) {
		t.Error("a transcript under a junctioned projects directory was refused")
	}
}
