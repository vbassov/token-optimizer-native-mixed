package dashboard

import (
	"fmt"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
)

func dmWantHeader(t *testing.T, r dmResp, key, want string) {
	t.Helper()
	if got := r.Header.Get(key); got != want {
		t.Errorf("header %s = %q, want %q", key, got, want)
	}
}

func dmWantStatus(t *testing.T, r dmResp, want int) {
	t.Helper()
	if r.Status != want {
		t.Fatalf("status = %d, want %d (body %q)", r.Status, want, r.Body)
	}
}

func dmWantError(t *testing.T, r dmResp, code int, message string) {
	t.Helper()
	dmWantStatus(t, r, code)
	if !strings.Contains(r.Body, "<p>Message: "+message+".</p>") || !strings.Contains(r.Body, fmt.Sprintf("<p>Error code: %d</p>", code)) {
		t.Errorf("error page lacks code %d / message %q: %q", code, message, r.Body)
	}
	dmWantHeader(t, r, "Content-Type", "text/html;charset=utf-8")
	if !r.Closed {
		t.Error("an error response must close the connection")
	}
}

func TestDmIdentityAndHealth(t *testing.T) {
	e := newDmEnv(t, nil)
	r := e.do("GET", "/__to_ping", map[string]string{"Host": "evil.example"}, "")
	dmWantStatus(t, r, 200)
	if r.Body != "token-optimizer-dashboard-v1" {
		t.Errorf("magic = %q", r.Body)
	}
	dmWantHeader(t, r, "Content-Type", "text/plain; charset=utf-8")
	dmWantHeader(t, r, "X-Content-Type-Options", "nosniff")
	dmWantHeader(t, r, "X-Frame-Options", "DENY")
	dmWantHeader(t, r, "Cache-Control", "no-cache")
	dmWantHeader(t, r, "Referrer-Policy", "no-referrer")
	dmWantHeader(t, r, "Content-Security-Policy", dmCSP)

	r = e.do("GET", "/__to_ping?x=1", nil, "")
	dmWantStatus(t, r, 200)

	r = e.do("GET", "/api/health", nil, "")
	dmWantStatus(t, r, 200)
	if want := `{"ok": true, "server": "token-optimizer-daemon", "version": "9.9.9"}`; r.Body != want {
		t.Errorf("health = %q", r.Body)
	}
	dmWantHeader(t, r, "Content-Type", "application/json; charset=utf-8")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:24842")
	dmWantHeader(t, r, "Access-Control-Allow-Credentials", "true")

	r = e.do("GET", "/api/health", map[string]string{"Origin": "http://127.0.0.1:5000"}, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://127.0.0.1:5000")
	r = e.do("GET", "/api/health", map[string]string{"Origin": "http://127.0.0.1.evil.com"}, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:24842")
}

func TestDmToken(t *testing.T) {
	e := newDmEnv(t, nil)
	r := e.do("GET", "/api/token", nil, "")
	dmWantStatus(t, r, 200)
	if r.Body != `{"token": "`+e.token+`"}` {
		t.Errorf("token body = %q", r.Body)
	}
	r = e.do("GET", "/api/token", map[string]string{"Origin": "http://localhost:3000"}, "")
	dmWantStatus(t, r, 200)
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:3000")
	dmWantError(t, e.do("GET", "/api/token", map[string]string{"Origin": "http://evil.example"}, ""), 403, "Forbidden")
	dmWantError(t, e.do("GET", "/api/token", map[string]string{"Host": "evil.example"}, ""), 403, "Forbidden")
	// a missing token file is an empty token, not an error
	if err := os.Remove(e.cfg.TokenPath); err != nil {
		t.Fatal(err)
	}
	r = e.do("GET", "/api/token", nil, "")
	dmWantStatus(t, r, 200)
	if r.Body != `{"token": ""}` {
		t.Errorf("empty token body = %q", r.Body)
	}
}

func TestDmDashboardPage(t *testing.T) {
	e := newDmEnv(t, nil)
	e.child("dashboard --quiet", dmFakeChild{})
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e.writeDashboard("<html>dash</html>", mtime)
	for _, p := range []string{"/", "/token-optimizer", "/token-optimizer?x=1", "/dashboard.html", "dashboard.html"} {
		if p == "dashboard.html" {
			continue
		}
		r := e.do("GET", p, nil, "")
		dmWantStatus(t, r, 200)
		if r.Body != "<html>dash</html>" {
			t.Errorf("%s body = %q", p, r.Body)
		}
		dmWantHeader(t, r, "Content-Type", "text/html")
		dmWantHeader(t, r, "Content-Length", "17")
		dmWantHeader(t, r, "Last-Modified", "Fri, 02 Jan 2026 03:04:05 GMT")
		dmWantHeader(t, r, "Content-Security-Policy", dmCSP)
		e.waitIdle()
	}
	r := e.do("HEAD", "/", nil, "")
	dmWantStatus(t, r, 200)
	if r.Body != "" {
		t.Errorf("HEAD body = %q", r.Body)
	}
	dmWantHeader(t, r, "Content-Length", "17")

	ims := "Fri, 02 Jan 2026 03:04:05 GMT"
	r = e.do("GET", "/", map[string]string{"If-Modified-Since": ims}, "")
	dmWantStatus(t, r, 304)
	if r.Body != "" {
		t.Errorf("304 body = %q", r.Body)
	}
	dmWantHeader(t, r, "X-Frame-Options", "DENY")
	r = e.do("GET", "/", map[string]string{"If-Modified-Since": "Thu, 01 Jan 2026 00:00:00 GMT"}, "")
	dmWantStatus(t, r, 200)
	r = e.do("GET", "/", map[string]string{"If-Modified-Since": ims, "If-None-Match": "x"}, "")
	dmWantStatus(t, r, 200)
	r = e.do("GET", "/", map[string]string{"If-Modified-Since": "garbage"}, "")
	dmWantStatus(t, r, 200)
	e.waitIdle()

	dmWantError(t, e.do("GET", "/", map[string]string{"Host": "evil.example"}, ""), 421, "Misdirected Request")
	dmWantError(t, e.do("GET", "/nope", nil, ""), 403, "Forbidden")
	dmWantError(t, e.do("GET", "/api/regenerate", nil, ""), 403, "Forbidden")
	if err := os.Remove(e.cfg.Dashboard); err != nil {
		t.Fatal(err)
	}
	dmWantError(t, e.do("GET", "/", nil, ""), 404, "File not found")
}

func TestDmOptionsAndMethods(t *testing.T) {
	e := newDmEnv(t, nil)
	r := e.do("OPTIONS", "/api/regenerate", map[string]string{"Origin": "http://localhost:3000"}, "")
	dmWantStatus(t, r, 200)
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:3000")
	dmWantHeader(t, r, "Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	dmWantHeader(t, r, "Access-Control-Allow-Headers", "Content-Type, X-TO-Token")
	dmWantHeader(t, r, "Access-Control-Allow-Credentials", "true")
	r = e.do("OPTIONS", "/x", map[string]string{"Origin": "http://evil.example"}, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:24842")

	r = e.do("PUT", "/x", nil, "")
	dmWantError(t, r, 501, "Unsupported method ('PUT')")
	r = e.do("DELETE", "/", nil, "")
	dmWantStatus(t, r, 501)
}

// Network mode: LAN clients may view the page at a viewable Host; the CORS
// rule, the Host and Origin checks on changes and the token are those of
// localhost mode.
func TestDmNetworkMode(t *testing.T) {
	e := newDmEnv(t, func(c *dmConfig) { c.NetworkMode = true })
	e.child("dashboard --quiet", dmFakeChild{})
	own, _ := os.Hostname()
	label, _, _ := strings.Cut(strings.ToLower(own), ".")
	for _, host := range []string{"localhost:24842", "192.168.1.20:24842", "192.168.1.20", "[fe80::1]:24842",
		"[::ffff:10.0.0.1]", "box.tail1234.ts.net", "box.tail1234.ts.net:443", label, label + ".local:24842"} {
		r := e.do("GET", "/", map[string]string{"Host": host}, "")
		if r.Status != 200 {
			t.Errorf("viewable Host %q: status %d", host, r.Status)
		}
		e.waitIdle()
	}
	// a rebound DNS name (or anything else) never gets the page, nor starts a refresh
	before := len(e.fake.callList())
	for _, host := range []string{"lan.example", "evil.example:24842", "192.168.1.20:65536", "192.168.1.020",
		"[1.2.3.4]", "ts.net", "x.ts.net.evil.example", "-x.ts.net", "localhost:", "localhost:12a"} {
		dmWantError(t, e.do("GET", "/", map[string]string{"Host": host}, ""), 421, "Misdirected Request")
		dmWantStatus(t, e.do("HEAD", "/", map[string]string{"Host": host}, ""), 421) // HEAD has no body
	}
	if got := e.fake.callList(); len(got) != before {
		t.Errorf("a refused Host started a refresh: %v", got[before:])
	}

	// CORS names only a local origin, with credentials, as in localhost mode
	r := e.do("GET", "/api/health", nil, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:24842")
	dmWantHeader(t, r, "Access-Control-Allow-Credentials", "true")
	r = e.do("GET", "/api/health", map[string]string{"Origin": "http://lan.example"}, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:24842")
	r = e.do("OPTIONS", "/", map[string]string{"Origin": "http://lan.example"}, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://localhost:24842")
	dmWantHeader(t, r, "Access-Control-Allow-Credentials", "true")
	r = e.do("OPTIONS", "/", map[string]string{"Origin": "http://[::1]:24842"}, "")
	dmWantHeader(t, r, "Access-Control-Allow-Origin", "http://[::1]:24842")

	// a change needs a localhost Host and Origin before the token is even read
	body := `{"name":"alpha","enabled":true}`
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Host": "lan.example"}), 421, "Misdirected Request")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Host": "192.168.1.20:24842"}), 421, "Misdirected Request")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Origin": ""}), 403, "Forbidden: invalid origin")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Origin": "http://lan.example"}), 403, "Forbidden: invalid origin")
	dmWantError(t, e.post("/api/regenerate", "{}", map[string]string{"X-TO-Token": "wrong"}), 403, "Forbidden: invalid token")
	if got := e.fake.callList(); len(got) != before {
		t.Errorf("a refused change ran a child: %v", got[before:])
	}
	e.child("v5 enable alpha --json", dmFakeChild{Stdout: `{"v5_features": {}}`})
	dmWantStatus(t, e.post("/api/v5/toggle", body, nil), 200)

	// a LAN client is refused every change, whatever headers it sends
	for _, path := range []string{"/api/v5/toggle", "/api/regenerate", "/api/skill/archive"} {
		req := httptest.NewRequest("POST", path, strings.NewReader(body))
		req.RemoteAddr, req.Host = "192.0.2.7:5000", "localhost:24842"
		req.Header.Set("Origin", "http://localhost:24842")
		req.Header.Set("X-TO-Token", e.token)
		rec := httptest.NewRecorder()
		e.srv.ServeHTTP(rec, req)
		if rec.Code != 403 || rec.Body.String() != `{"ok": false, "msg": "loopback-only"}` {
			t.Errorf("LAN POST %s: status %d, body %q", path, rec.Code, rec.Body.String())
		}
	}
	// outside network mode the peer is not checked (the bind is loopback already)
	e2 := newDmEnv(t, nil)
	req := httptest.NewRequest("POST", "/api/regenerate/status", strings.NewReader(`{"job_id":"x"}`))
	req.RemoteAddr, req.Host = "192.0.2.7:5000", "localhost:24842"
	req.Header.Set("Origin", "http://localhost:24842")
	req.Header.Set("X-TO-Token", e2.token)
	rec := httptest.NewRecorder()
	e2.srv.ServeHTTP(rec, req)
	if rec.Code != 404 {
		t.Errorf("localhost mode, non-loopback peer: status %d, want the route's 404", rec.Code)
	}
}

func TestDmHostOriginPeerRules(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost": true, "LOCALHOST:24842": true, " 127.0.0.1:80 ": true, "[::1]": true, "[::1]:24842": true,
		"": false, "localhost:": false, "localhost:8x": false, "localhost:-1": false, "127.0.0.1:80:90": false,
		"localhost.evil.example": false, "127.0.0.2": false, "[::1]x": false, "[::2]": false, "evil.example": false,
	} {
		if got := dmIsLocalhostHost(host); got != want {
			t.Errorf("dmIsLocalhostHost(%q) = %v, want %v", host, got, want)
		}
	}
	for origin, want := range map[string]bool{
		"http://localhost": true, "http://localhost:3000": true, "https://127.0.0.1/x": true, "http://[::1]:1/": true,
		"file://": true, "": false, "null": false, "http://localhost:": false, "http://localhost:3000x": false,
		"http://127.0.0.1.evil.example": false, "http://localhost@evil.example": false, "ftp://localhost": false,
	} {
		if got := dmIsLocalhostOrigin(origin); got != want {
			t.Errorf("dmIsLocalhostOrigin(%q) = %v, want %v", origin, got, want)
		}
	}
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "127.8.9.10": true, "::1": true, "::ffff:127.0.0.1": true,
		"192.0.2.7": false, "::ffff:192.0.2.7": false, "fe80::1%12": false, "::1%1": false, "": false, "localhost": false,
	} {
		if got := dmIsLoopbackPeer(addr); got != want {
			t.Errorf("dmIsLoopbackPeer(%q) = %v, want %v", addr, got, want)
		}
	}
}

// Network mode must not hand the token to whoever can reach it over loopback:
// a foreign page in a local browser, a rebound DNS name or a local proxy.
func TestDmNetworkModeToken(t *testing.T) {
	e := newDmEnv(t, func(c *dmConfig) { c.NetworkMode = true })
	refused := func(name string, hdr map[string]string) {
		r := e.do("GET", "/api/token", hdr, "")
		if r.Status != 403 || strings.Contains(r.Body, e.token) {
			t.Errorf("%s: status %d, body %q", name, r.Status, r.Body)
		}
		if got := r.Header.Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("%s: Access-Control-Allow-Origin = %q", name, got)
		}
	}
	refused("foreign origin", map[string]string{"Origin": "http://evil.example"})
	refused("opaque origin", map[string]string{"Origin": "null"})
	refused("lookalike origin", map[string]string{"Origin": "http://127.0.0.1.evil.example"})
	refused("foreign host", map[string]string{"Host": "evil.example"})
	refused("rebound name", map[string]string{"Host": "evil.example:24842", "Origin": "http://evil.example:24842"})
	refused("foreign host, local origin", map[string]string{"Host": "lan.example", "Origin": "http://localhost:24842"})

	// the local dashboard page: same origin (no Origin header) or another localhost spelling
	for origin, want := range map[string]string{"": "http://localhost:24842", "http://127.0.0.1:24842": "http://127.0.0.1:24842"} {
		r := e.do("GET", "/api/token", map[string]string{"Origin": origin}, "")
		dmWantStatus(t, r, 200)
		if r.Body != `{"token": "`+e.token+`"}` {
			t.Errorf("local token body = %q", r.Body)
		}
		dmWantHeader(t, r, "Access-Control-Allow-Origin", want)
	}

	// a LAN client is refused whatever Host it claims
	req := httptest.NewRequest("GET", "/api/token", nil)
	req.RemoteAddr, req.Host = "192.0.2.7:5000", "localhost:24842"
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Code != 403 || strings.Contains(rec.Body.String(), e.token) {
		t.Errorf("LAN client: status %d, body %q", rec.Code, rec.Body.String())
	}
}

func TestDmPostGuards(t *testing.T) {
	e := newDmEnv(t, nil)
	body := `{"name":"alpha","enabled":true}`
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Host": "evil.example"}), 421, "Misdirected Request")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Origin": ""}), 403, "Forbidden: invalid origin")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"Origin": "http://evil.example"}), 403, "Forbidden: invalid origin")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"X-TO-Token": ""}), 403, "Forbidden: invalid token")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"X-TO-Token": "nope"}), 403, "Forbidden: invalid token")
	dmWantError(t, e.post("/api/unknown", body, nil), 403, "Forbidden")
	// file:// pages are allowed origins
	e.child("v5 enable alpha --json", dmFakeChild{Stdout: `{"v5_features": {}}`})
	dmWantStatus(t, e.post("/api/v5/toggle", body, map[string]string{"Origin": "file://"}), 200)
	// an empty token file never authenticates, even an empty header
	e.writeFile(e.cfg.TokenPath, "\n")
	dmWantError(t, e.post("/api/v5/toggle", body, map[string]string{"X-TO-Token": ""}), 403, "Forbidden: invalid token")

	// the rejection leaves one throttled line per path in daemon-regen.log
	data, err := os.ReadFile(filepath.Join(e.snap, "daemon-regen.log"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\r\n"), "\r\n")
	re := regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d REJECT api/\* POST token-mismatch path=(.*)$`)
	var paths []string
	for _, l := range lines {
		if m := re.FindStringSubmatch(l); m != nil {
			paths = append(paths, m[1])
		} else {
			t.Errorf("unexpected log line %q", l)
		}
	}
	if len(paths) != 1 || paths[0] != "api/v5/toggle" {
		t.Errorf("reject log paths = %v, want one api/v5/toggle", paths)
	}
}

func TestDmV5Toggle(t *testing.T) {
	e := newDmEnv(t, nil)
	e.child("v5 enable alpha --json", dmFakeChild{Stdout: "note\n{\"x\": 1}"}) // not JSON as a whole
	e.child("v5 disable alpha-2 --json", dmFakeChild{Stdout: `{"v5_features": {"alpha-2": {"enabled": false}}, "z": 1}`})
	e.child("v5 enable boom --json", dmFakeChild{Code: 3, Stderr: "  nope \n"})

	r := e.post("/api/v5/toggle", `{"name":"alpha","enabled":1}`, nil)
	dmWantStatus(t, r, 200)
	if want := `{"ok": true, "msg": "ENABLED: alpha", "v5_features": {}}`; r.Body != want {
		t.Errorf("body = %q", r.Body)
	}
	r = e.post("/api/v5/toggle", `{"name":"alpha-2"}`, nil)
	dmWantStatus(t, r, 200)
	if want := `{"ok": true, "msg": "DISABLED: alpha-2", "v5_features": {"alpha-2": {"enabled": false}}}`; r.Body != want {
		t.Errorf("body = %q", r.Body)
	}
	r = e.post("/api/v5/toggle", `{"name":"boom","enabled":true}`, nil)
	dmWantStatus(t, r, 500)
	if r.Body != `{"ok": false, "msg": "nope"}` {
		t.Errorf("body = %q", r.Body)
	}
	for body, msg := range map[string]string{
		`{"name":"bad name","enabled":true}`:         "invalid feature name",
		`{"name":"","enabled":true}`:                 "invalid feature name",
		`{"enabled":true}`:                           "invalid feature name",
		`{"name":0}`:                                 "invalid feature name",
		`{"name":"` + strings.Repeat("a", 65) + `"}`: "invalid feature name",
		`not json`: "invalid json",
	} {
		r = e.post("/api/v5/toggle", body, nil)
		dmWantStatus(t, r, 400)
		if want := `{"ok": false, "msg": "` + msg + `"}`; r.Body != want {
			t.Errorf("%s: body = %q, want %q", body, r.Body, want)
		}
	}
	r = e.post("/api/v5/toggle", `{"name":"`+strings.Repeat("a", 5000)+`"}`, nil)
	dmWantStatus(t, r, 413)
	if r.Body != `{"ok": false, "msg": "payload too large"}` {
		t.Errorf("body = %q", r.Body)
	}
	// $ also matches before one trailing newline, so this name reaches the child
	r = e.post("/api/v5/toggle", `{"name":"gamma\n","enabled":true}`, nil)
	dmWantStatus(t, r, 500)
	if got := e.fake.callList(); got[len(got)-1] != "v5 enable gamma\n --json" {
		t.Errorf("child calls = %q", got)
	}
	// a body that is not an object drops the connection like Python's AttributeError
	for _, body := range []string{`[1]`, `"x"`, `null`, `5`, `{"name":["a"]}`} {
		if err := e.tryPost("/api/v5/toggle", body); err == nil {
			t.Errorf("body %s: expected a dropped connection", body)
		}
	}
}

func TestDmManage(t *testing.T) {
	e := newDmEnv(t, nil)
	e.child("api-manage skill/archive my-skill", dmFakeChild{Stdout: `{"ok": true, "manage": {"skills": {"active": []}}}`})
	e.child("api-manage mcp/disable srv.one", dmFakeChild{Stdout: `{"ok": false, "error": "no such server"}`})
	e.child("api-manage mcp/enable plain", dmFakeChild{Code: 1, Stderr: strings.Repeat("é", 300)})
	e.child("api-manage skill/restore empty", dmFakeChild{})

	r := e.post("/api/skill/archive", `{"name":"my-skill"}`, nil)
	dmWantStatus(t, r, 200)
	if r.Body != `{"ok": true, "manage": {"skills": {"active": []}}}` {
		t.Errorf("body = %q", r.Body)
	}
	r = e.post("/api/mcp/disable", `{"name":"srv.one"}`, nil)
	dmWantStatus(t, r, 500)
	if r.Body != `{"ok": false, "error": "no such server"}` {
		t.Errorf("body = %q", r.Body)
	}
	r = e.post("/api/mcp/enable", `{"name":"plain"}`, nil)
	dmWantStatus(t, r, 500)
	if want := `{"ok": false, "msg": "` + strings.Repeat(`\u00e9`, 200) + `"}`; r.Body != want {
		t.Errorf("body = %q", r.Body)
	}
	r = e.post("/api/skill/restore", `{"name":"empty"}`, nil)
	dmWantStatus(t, r, 500)
	if r.Body != `{"ok": false, "msg": "manage failed"}` {
		t.Errorf("body = %q", r.Body)
	}
	for body, want := range map[string]string{
		`{"name":"a;b"}`: `{"ok": false, "msg": "invalid name"}`,
		`{"name":""}`:    `{"ok": false, "msg": "invalid name"}`,
		`nope`:           `{"ok": false, "msg": "invalid json"}`,
	} {
		r = e.post("/api/skill/archive", body, nil)
		dmWantStatus(t, r, 400)
		if r.Body != want {
			t.Errorf("%s: body = %q", body, r.Body)
		}
	}
}

func TestDmRegenerateJob(t *testing.T) {
	e := newDmEnv(t, nil)
	e.child("collect --quiet", dmFakeChild{Sleep: 0.4})
	e.child("dashboard --quiet --force --days 30", dmFakeChild{})
	e.child("dashboard --quiet --force", dmFakeChild{})

	r := e.post("/api/regenerate", `{"days":30}`, nil)
	dmWantStatus(t, r, 202)
	m := regexp.MustCompile(`^\{"ok": true, "job_id": "([0-9a-f]{32})"\}$`).FindStringSubmatch(r.Body)
	if m == nil {
		t.Fatalf("202 body = %q", r.Body)
	}
	job := m[1]
	// while collect runs: a second start is refused, the status says running
	r2 := e.post("/api/regenerate", `{}`, nil)
	dmWantStatus(t, r2, 409)
	if r2.Body != `{"ok": false, "msg": "A regeneration is already running."}` {
		t.Errorf("409 body = %q", r2.Body)
	}
	st := e.post("/api/regenerate/status", `{"job_id":"`+job+`"}`, nil)
	dmWantStatus(t, st, 200)
	if want := `{"ok": true, "job_id": "` + job + `", "state": "running", "progress": "Collecting usage data."}`; st.Body != want {
		t.Errorf("running status = %q", st.Body)
	}
	e.waitIdle()
	st = e.post("/api/regenerate/status", `{"job_id":"`+job+`"}`, nil)
	dmWantStatus(t, st, 200)
	if want := `{"ok": true, "job_id": "` + job + `", "state": "done", "progress": "Dashboard updated."}`; st.Body != want {
		t.Errorf("done status = %q", st.Body)
	}
	if got := strings.Join(e.fake.callList(), "|"); got != "collect --quiet|dashboard --quiet --force --days 30" {
		t.Errorf("calls = %s", got)
	}
	for _, flag := range e.fake.envs {
		if !flag {
			t.Errorf("a regen child ran without TOKEN_OPTIMIZER_INTERACTIVE=1")
		}
	}
	r = e.post("/api/regenerate/status", `{"job_id":"other"}`, nil)
	dmWantStatus(t, r, 404)
	if r.Body != `{"ok": false, "msg": "Regeneration job not found."}` {
		t.Errorf("404 body = %q", r.Body)
	}

	// a failing step marks the job failed and logs it
	e.child("collect --quiet", dmFakeChild{Code: 1, Stderr: "boom"})
	r = e.post("/api/regenerate", `{"days":"all"}`, nil)
	dmWantStatus(t, r, 202)
	job = regexp.MustCompile(`[0-9a-f]{32}`).FindString(r.Body)
	e.waitIdle()
	st = e.post("/api/regenerate/status", `{"job_id":"`+job+`"}`, nil)
	if want := `{"ok": true, "job_id": "` + job + `", "state": "failed", "progress": "Could not update the dashboard. Please try again."}`; st.Body != want {
		t.Errorf("failed status = %q", st.Body)
	}
	data, _ := os.ReadFile(filepath.Join(e.snap, "daemon-regen.log"))
	if !strings.Contains(string(data), " MANUAL regen failed at collect: boom\r\n") || !strings.Contains(string(data), " MANUAL regen failed: regeneration failed\r\n") {
		t.Errorf("regen log = %q", data)
	}

	// request validation
	for _, body := range []string{`{"days":0}`, `{"days":365001}`, `{"days":true}`, `{"days":1.5}`, `{"days":"7"}`, `{"days":[1]}`, `[]`, `nope`} {
		r = e.post("/api/regenerate", body, nil)
		dmWantStatus(t, r, 400)
		if r.Body != `{"ok": false, "msg": "Invalid request."}` {
			t.Errorf("%s: body = %q", body, r.Body)
		}
	}
	r = e.post("/api/regenerate", strings.Repeat(" ", 4097), nil)
	dmWantStatus(t, r, 400)
	r = e.post("/api/regenerate/status", `{"job_id":1}`, nil)
	dmWantStatus(t, r, 404)
}

func TestDmSessionTurns(t *testing.T) {
	e := newDmEnv(t, nil)
	e.child("conversation abcdef12-3456 --json", dmFakeChild{Stdout: "notice line\n[{\"turn\": 1, \"cost\": 0.5}]\n"})
	e.child("conversation badjson1 --json", dmFakeChild{Stdout: "[1, 2\n"})
	e.child("conversation notlist1 --json", dmFakeChild{Stdout: "{\"a\": 1}"})
	e.child("conversation missing1 --json", dmFakeChild{Code: 1})

	r := e.post("/api/session-turns", `{"jsonl_path":"C:\\Users\\x\\.claude\\projects\\p\\abcdef12-3456.jsonl"}`, nil)
	dmWantStatus(t, r, 200)
	if r.Body != `{"ok": true, "turns": [{"turn": 1, "cost": 0.5}]}` {
		t.Errorf("body = %q", r.Body)
	}
	r = e.post("/api/session-turns", `{"jsonl_path":"/a/b/abcdef12-3456.jsonl"}`, nil)
	dmWantStatus(t, r, 200)
	r = e.post("/api/session-turns", `{"jsonl_path":"badjson1.jsonl"}`, nil)
	dmWantStatus(t, r, 500)
	if r.Body != `{"error": "Failed to load per-turn breakdown"}` {
		t.Errorf("body = %q", r.Body)
	}
	dmWantStatus(t, e.post("/api/session-turns", `{"jsonl_path":"notlist1.jsonl"}`, nil), 500)
	r = e.post("/api/session-turns", `{"jsonl_path":"missing1.jsonl"}`, nil)
	dmWantStatus(t, r, 404)
	if r.Body != `{"error": "Session log not found"}` {
		t.Errorf("body = %q", r.Body)
	}
	for body, want := range map[string][2]string{
		`{"jsonl_path":"..\\x.txt"}`:     {"403", `{"error": "Forbidden: invalid session path"}`},
		`{"jsonl_path":"ab.jsonl"}`:      {"403", `{"error": "Forbidden: invalid session path"}`},
		`{"jsonl_path":"-abcdef.jsonl"}`: {"403", `{"error": "Forbidden: invalid session path"}`},
		`{"jsonl_path":""}`:              {"400", `{"error": "Missing 'jsonl_path' field"}`},
		`{"jsonl_path":5}`:               {"400", `{"error": "Missing 'jsonl_path' field"}`},
		`{}`:                             {"400", `{"error": "Missing 'jsonl_path' field"}`},
		`nope`:                           {"400", `{"error": "Missing 'jsonl_path' field"}`},
		`[1]`:                            {"400", `{"error": "Missing 'jsonl_path' field"}`},
	} {
		r = e.post("/api/session-turns", body, nil)
		if r.Body != want[1] || r.Status != map[string]int{"403": 403, "400": 400}[want[0]] {
			t.Errorf("%s: %d %q, want %s %s", body, r.Status, r.Body, want[0], want[1])
		}
	}
	r = e.post("/api/session-turns", strings.Repeat(" ", 65537), nil)
	dmWantStatus(t, r, 413)
	if r.Body != `{"error": "Request body too large"}` {
		t.Errorf("body = %q", r.Body)
	}
}

func TestDmBackgroundRefresh(t *testing.T) {
	e := newDmEnv(t, nil)
	e.child("dashboard --quiet", dmFakeChild{Sleep: 0.2})
	// a stale page starts exactly one refresh, further GETs are throttled
	for i := 0; i < 3; i++ {
		dmWantStatus(t, e.do("GET", "/", nil, ""), 200)
	}
	e.waitCalls(1)
	e.waitIdle()
	dmWantStatus(t, e.do("GET", "/", nil, ""), 200)
	time.Sleep(50 * time.Millisecond)
	if got := e.fake.callList(); len(got) != 1 {
		t.Errorf("calls = %v, want one refresh", got)
	}
	// HEAD never refreshes; a fresh page never refreshes
	e2 := newDmEnv(t, nil)
	e2.child("dashboard --quiet", dmFakeChild{})
	dmWantStatus(t, e2.do("HEAD", "/", nil, ""), 200)
	e2.writeDashboard("<html>new</html>", time.Now())
	dmWantStatus(t, e2.do("GET", "/", nil, ""), 200)
	time.Sleep(50 * time.Millisecond)
	if got := e2.fake.callList(); len(got) != 0 {
		t.Errorf("calls = %v, want none", got)
	}
	// a refresh in flight blocks the manual regeneration
	e3 := newDmEnv(t, nil)
	e3.child("dashboard --quiet", dmFakeChild{Sleep: 0.5})
	dmWantStatus(t, e3.do("GET", "/", nil, ""), 200)
	e3.waitCalls(1)
	r := e3.post("/api/regenerate", `{}`, nil)
	dmWantStatus(t, r, 409)
	e3.waitIdle()
}

func TestDmThrashCheck(t *testing.T) {
	newCfg := func(t *testing.T) (dmConfig, string) {
		dir := t.TempDir()
		return dmConfig{Dashboard: filepath.Join(dir, "dashboard.html"), ThrashPath: filepath.Join(dir, ".daemon-thrash")}, dir
	}
	now := time.Now
	read := func(p string) (string, bool) {
		d, err := os.ReadFile(p)
		return string(d), err == nil
	}
	t.Run("dashboard present clears the counter", func(t *testing.T) {
		cfg, _ := newCfg(t)
		_ = os.WriteFile(cfg.Dashboard, []byte("x"), 0o666)
		_ = os.WriteFile(cfg.ThrashPath, []byte("2\r\n"), 0o666)
		if !dmThrashCheck(cfg, now) {
			t.Fatal("want serve")
		}
		if _, ok := read(cfg.ThrashPath); ok {
			t.Error("counter not cleared")
		}
	})
	t.Run("missing dashboard counts to three and then tombstones", func(t *testing.T) {
		cfg, _ := newCfg(t)
		for i, want := range []string{"1\r\n", "2\r\n", ""} {
			if dmThrashCheck(cfg, now) {
				t.Fatalf("run %d: want exit", i+1)
			}
			if got, ok := read(cfg.ThrashPath); !ok || got != want {
				t.Fatalf("run %d: thrash file = %q, want %q", i+1, got, want)
			}
			if i == 2 {
				break
			}
		}
	})
	t.Run("uninstall tombstone is honoured forever", func(t *testing.T) {
		cfg, _ := newCfg(t)
		_ = os.WriteFile(cfg.Dashboard, []byte("x"), 0o666)
		_ = os.WriteFile(cfg.ThrashPath, []byte("uninstalled\n"), 0o666)
		old := time.Now().Add(-48 * time.Hour)
		_ = os.Chtimes(cfg.ThrashPath, old, old)
		if dmThrashCheck(cfg, now) {
			t.Fatal("want exit")
		}
		if _, ok := read(cfg.ThrashPath); !ok {
			t.Error("tombstone removed")
		}
	})
	t.Run("empty tombstone self-heals after 60 s", func(t *testing.T) {
		cfg, _ := newCfg(t)
		_ = os.WriteFile(cfg.Dashboard, []byte("x"), 0o666)
		_ = os.WriteFile(cfg.ThrashPath, nil, 0o666)
		if dmThrashCheck(cfg, now) {
			t.Fatal("fresh tombstone: want exit")
		}
		old := time.Now().Add(-2 * time.Minute)
		_ = os.Chtimes(cfg.ThrashPath, old, old)
		if !dmThrashCheck(cfg, now) {
			t.Fatal("stale tombstone: want serve")
		}
		if _, ok := read(cfg.ThrashPath); ok {
			t.Error("tombstone not removed")
		}
	})
}

func TestDmHostResolution(t *testing.T) {
	dir := t.TempDir()
	hostFile := filepath.Join(dir, "dashboard-host")
	t.Setenv("TOKEN_OPTIMIZER_DASHBOARD_HOST", "")
	os.Unsetenv("TOKEN_OPTIMIZER_DASHBOARD_HOST")
	t.Setenv("TOKEN_OPTIMIZER_HOST", "")
	if got := dmResolveHost(hostFile); got != "127.0.0.1" {
		t.Errorf("default = %s", got)
	}
	_ = os.WriteFile(hostFile, []byte("0.0.0.0\r\n"), 0o666)
	if got := dmResolveHost(hostFile); got != "0.0.0.0" {
		t.Errorf("file = %s", got)
	}
	_ = os.WriteFile(hostFile, []byte("10.1.2.3\n"), 0o666)
	if got := dmResolveHost(hostFile); got != "127.0.0.1" {
		t.Errorf("unknown host = %s", got)
	}
	t.Setenv("TOKEN_OPTIMIZER_HOST", "localhost")
	if got := dmResolveHost(hostFile); got != "localhost" {
		t.Errorf("env fallback = %s", got)
	}
	t.Setenv("TOKEN_OPTIMIZER_DASHBOARD_HOST", "") // present but empty: the second variable is NOT consulted
	if got := dmResolveHost(hostFile); got != "127.0.0.1" {
		t.Errorf("empty primary = %s", got)
	}
}

func TestDmWorkerCap(t *testing.T) {
	e := newDmEnv(t, nil)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go dmServe(ln, e.srv)
	defer ln.Close()
	var idle []net.Conn
	for i := 0; i < dmMaxWorkers; i++ {
		c, err := net.Dial("tcp4", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		idle = append(idle, c) // connected, never sends a request line
	}
	time.Sleep(100 * time.Millisecond)
	c, err := net.Dial("tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 256)
	n, _ := c.Read(buf)
	if got := string(buf[:n]); got != dmBusyResponse {
		t.Errorf("saturated reply = %q", got)
	}
	for _, c := range idle {
		c.Close()
	}
}

// The page's own JavaScript is the real client: every API path it uses must be
// a route the server knows, and the token header it sends must be the one the
// server checks.
func TestDmDashboardJSContract(t *testing.T) {
	data, err := analytics.DbRender(analytics.DbAssets(), nil)
	if err != nil {
		t.Fatalf("embedded dashboard template: %v", err)
	}
	js := string(data)
	if !strings.Contains(js, "'X-TO-Token'") {
		t.Error("the page no longer sends X-TO-Token")
	}
	e := newDmEnv(t, nil)
	paths := map[string]bool{}
	for _, m := range regexp.MustCompile(`['"](/api/[A-Za-z0-9/_-]+)['"]`).FindAllStringSubmatch(js, -1) {
		paths[m[1]] = true
	}
	if len(paths) < 6 {
		t.Fatalf("found only %v", paths)
	}
	for p := range paths {
		switch p {
		case "/api/health", "/api/token":
			if r := e.do("GET", p, nil, ""); r.Status != 200 {
				t.Errorf("GET %s = %d", p, r.Status)
			}
		case "/api/savings":
			e.writeDashboard(js, time.Now())
			e.child("dashboard --quiet", dmFakeChild{})
			if r := e.do("GET", p, nil, ""); r.Status != 200 || !strings.Contains(r.Body, `"savings"`) {
				t.Errorf("GET %s = %d, missing summary", p, r.Status)
			}
			for _, headers := range []map[string]string{{"Host": "evil.example"}, {"Origin": "https://evil.example"}} {
				dmWantStatus(t, e.do("GET", p, headers, ""), 403)
			}
		default:
			// an authenticated POST must get past the router: nothing but the
			// endpoint's own answer (never the unknown-route 403 page)
			r := e.post(p, `{}`, nil)
			if r.Status == 403 && strings.Contains(r.Body, "<p>Message: Forbidden.</p>") {
				t.Errorf("POST %s is not a route of the server", p)
			}
		}
	}
	if !strings.Contains(js, "/api/regenerate/status") {
		t.Error("the page no longer polls /api/regenerate/status")
	}
}

func TestDmPyHelpers(t *testing.T) {
	for in, want := range map[string]int64{"12": 12, " 7\n": 7, "+5": 5, "-3": -3, "1_0": 10, "007": 7} {
		if got, ok := dmPyInt(in); !ok || got != want {
			t.Errorf("int(%q) = %d,%v want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "abc", "1__0", "_1", "1_", "1.5", "0x10", "--1", "٣"} {
		if _, ok := dmPyInt(in); ok {
			t.Errorf("int(%q) accepted", in)
		}
	}
	for in, want := range map[string]string{
		`C:\a\b\x.jsonl`: "x.jsonl", `/a/b/x.jsonl`: "x.jsonl", `x.jsonl`: "x.jsonl", `C:x.jsonl`: "x.jsonl",
		`\\host\share\d\x.jsonl`: "x.jsonl", `\\host\share`: "", `\\host\x.jsonl`: "", `a\b/`: "", ``: "",
	} {
		if got := dmNtBasename(in); got != want {
			t.Errorf("basename(%q) = %q, want %q", in, got, want)
		}
	}
	re := regexp.MustCompile(`^[a-z]{1,3}$`)
	for in, want := range map[string]bool{"abc": true, "abc\n": true, "abc\n\n": false, "abcd": false, "": false, "a\nb": false} {
		if got := dmMatchDollar(re, in); got != want {
			t.Errorf("match(%q) = %v, want %v", in, got, want)
		}
	}
	if got := dmUniversalNewlines("a\r\nb\rc\n"); got != "a\nb\nc\n" {
		t.Errorf("newlines = %q", got)
	}
	if got := dmPyListRepr([]string{`C:\x y\p.exe`, "it's", "a\nb"}); got != `['C:\\x y\\p.exe', "it's", 'a\nb']` {
		t.Errorf("repr = %s", got)
	}
}
