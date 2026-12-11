//go:build windows

package dashboard

// dsh_serve_windows.go: `tokopt dashboard --serve [--host H] [--port P]`,
// _measure/dashboard.py _serve_dashboard: one page over HTTP, served only at
// localhost, single-threaded like socketserver.TCPServer (one request at a
// time, HTTP/1.0-style: the connection closes after each response).
//
// The checks, in Python's order and no looser in any mode (--host 0.0.0.0
// included):
//   - GET /api/token: the client address is loopback (127.0.0.0/8, ::1 or an
//     IPv4-mapped 127.0.0.0/8; else a 403 JSON "loopback-only"), the Origin is
//     absent or exactly http://127.0.0.1:<digits>, http://localhost:<digits> or
//     http://[::1]:<digits>, and the Host header is localhost, 127.0.0.1 or
//     [::1] with an optional numeric port; else 403. This is the only way the
//     token leaves the machine process, so a foreign page or a LAN client
//     never gets it.
//   - GET /api/savings and the page (GET/HEAD): Host must be localhost (421).
//   - POST: a loopback client (403 JSON), a local Origin as above (403), a
//     localhost Host (421), then X-TO-Token equal to the per-install token in
//     constant time (403; an empty token file refuses everything); then the
//     64 KiB body cap (413).
//   - Access-Control-Allow-Origin is only ever http://127.0.0.1:<port>,
//     http://localhost:<port> or http://[::1]:<port>, echoed when the Origin is
//     exactly that.
//   - Every response carries nosniff, X-Frame-Options DENY, no-referrer and
//     the dashboard CSP; only the page file itself is served (403 otherwise).
//   - POST /api/session-turns reads only a file that Windows opens under
//     <claude>\projects, junctions followed (403 otherwise).

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"golang.org/x/sys/windows"
)

const dshMaxBody = 65536

// dshLocalOriginRe is _local_origin: the Origins /api/token and POST accept.
var dshLocalOriginRe = pyx.LazyRe(`^http://(localhost|127\.0\.0\.1|\[::1\]):[0-9]+$`)

type dshServer struct {
	mu        sync.Mutex // TCPServer handles one request at a time
	dir, name string     // the served page: realpath's parent and name
	port      int
	tokenPath string
	claudeDir string
}

// dshServe serves file until Ctrl+C.
func dshServe(c *dbcore.DbCtx, file string, port int64, host string) int {
	real := dmRealpath(file)
	s := &dshServer{dir: filepath.Dir(real), name: filepath.Base(real),
		tokenPath: filepath.Join(c.SnapshotDir, sessionstart.SsDmn2TokenName), claudeDir: c.ClaudeDir}
	sessionstart.SsDmn2EnsureToken(&settings.SsCtx{Snap: c.SnapshotDir}) // _get_or_create_daemon_token()
	var ln net.Listener
	for p := port; p < port+20 && p <= 65535; p++ {
		l, err := net.Listen("tcp4", net.JoinHostPort(host, strconv.FormatInt(p, 10)))
		if err == nil {
			ln, s.port = l, int(p)
			break
		}
	}
	if ln == nil {
		sessionstart.DshPrint(fmt.Sprintf("  Error: no available port in range %d-%d", port, port+19))
		return 1
	}
	display := host
	if host == "127.0.0.1" || host == "0.0.0.0" {
		display = "localhost"
	}
	sessionstart.DshPrint("\n  Serving dashboard at:")
	sessionstart.DshPrint(fmt.Sprintf("    http://%s:%d/", display, s.port))
	if host != "127.0.0.1" && host != "localhost" {
		sessionstart.DshPrint("    (the page opens only at localhost, but a proxy on your network can still forward it.\n" +
			"     Use --host 127.0.0.1 to keep it on this machine; for another device use setup-daemon)")
	}
	sessionstart.DshPrint("\n  Press Ctrl+C to stop.\n")

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	srv.SetKeepAlivesEnabled(false)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case <-stop:
		sessionstart.DshPrint("\n  Server stopped.")
		_ = srv.Close()
		return 0
	case err := <-failed:
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
}

func (s *dshServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer func() {
		// An exception escaping do_GET/do_POST drops the connection.
		if p := recover(); p != nil {
			switch p.(type) {
			case pyx.PtQUnsure, store.ColHandoff:
				panic(http.ErrAbortHandler)
			}
			panic(p)
		}
	}()
	path := r.RequestURI
	if strings.HasPrefix(path, "//") { // parse_request (gh-87389)
		path = "/" + strings.TrimLeft(path, "/")
	}
	switch r.Method {
	case http.MethodGet:
		s.doGet(w, r, path)
	case http.MethodHead:
		s.doHead(w, r, path)
	case http.MethodPost:
		s.doPost(w, r, path)
	case http.MethodOptions:
		s.doOptions(w, r)
	default:
		s.sendError(w, r, 501, "Unsupported method ("+dmPyRepr(r.Method)+")")
	}
}

// ---- responses ------------------------------------------------------------------------

// dshSecurity is DashboardHandler.end_headers.
func dshSecurity(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", dmCSP)
}

// sendError is BaseHTTPRequestHandler.send_error(code, message).
func (s *dshServer) sendError(w http.ResponseWriter, r *http.Request, code int, message string) {
	short, long := "???", "???"
	if rs, ok := dmReasons[code]; ok {
		short, long = rs[0], rs[1]
	} else if code == 413 {
		short, long = "Content Too Large", "Content is too large"
	}
	if message == "" {
		message = short
	}
	body := fmt.Sprintf(dmErrorPage, code, dmEsc(message), code, dmEsc(long))
	h := w.Header()
	h.Set("Connection", "close")
	h["Content-Type"] = []string{"text/html;charset=utf-8"}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	dshSecurity(h)
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// allowOrigin is _send_allowed_origin, the CORS echo of _json_response and
// do_OPTIONS.
func (s *dshServer) allowOrigin(h http.Header, r *http.Request) {
	origin, port := r.Header.Get("Origin"), strconv.Itoa(s.port)
	switch origin {
	case "http://127.0.0.1:" + port, "http://localhost:" + port, "http://[::1]:" + port:
		h.Set("Access-Control-Allow-Origin", origin)
	}
}

// json is _json_response(code, data).
func (s *dshServer) json(w http.ResponseWriter, r *http.Request, code int, data any) {
	body := pyx.JsonDumps(data, true, false)
	h := w.Header()
	h["Content-Type"] = []string{"application/json"}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	s.allowOrigin(h, r)
	dshSecurity(h)
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

func (s *dshServer) doOptions(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	s.allowOrigin(h, r)
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, X-TO-Token")
	dshSecurity(h)
	w.WriteHeader(204)
}

func dshOriginOK(origin string) bool { return dshLocalOriginRe().MatchString(origin) }

// requireLoopbackPeer: the token and every change are for this machine only.
func (s *dshServer) requireLoopbackPeer(w http.ResponseWriter, r *http.Request) bool {
	ok := dmIsLoopbackPeer(dmClientIP(r))
	if !ok {
		s.json(w, r, 403, pyx.JsonObj{{K: "ok", V: false}, {K: "msg", V: "loopback-only"}})
	}
	return ok
}

// readToken is _read_daemon_token(); a file that is not UTF-8 drops the request.
func (s *dshServer) readToken() string { return sessionstart.SsDmn2ReadStateFile(s.tokenPath) }

// ---- GET and HEAD -----------------------------------------------------------------------

func (s *dshServer) doGet(w http.ResponseWriter, r *http.Request, path string) {
	pathOnly, _, _ := strings.Cut(path, "?")
	switch pathOnly {
	case "/api/health":
		s.json(w, r, 200, pyx.JsonObj{{K: "ok", V: true}, {K: "server", V: "token-optimizer"}})
		return
	case "/__to_ping":
		s.json(w, r, 200, pyx.JsonObj{{K: "ok", V: true}, {K: "magic", V: dmMagic}})
		return
	case "/api/token":
		if !s.requireLoopbackPeer(w, r) {
			return
		}
		if origin := r.Header.Get("Origin"); !(origin == "" || dshOriginOK(origin)) || !dmIsLocalhostHost(r.Host) {
			s.sendError(w, r, 403, "Forbidden")
			return
		}
		s.json(w, r, 200, pyx.JsonObj{{K: "token", V: s.readToken()}})
		return
	case "/api/savings":
		if !dmIsLocalhostHost(r.Host) {
			s.sendError(w, r, 421, "Misdirected Request")
			return
		}
		payload, ok := dshLiveSavings()
		if !ok {
			s.json(w, r, 500, pyx.JsonObj{{K: "ok", V: false}})
			return
		}
		s.json(w, r, 200, payload)
		return
	}
	if s.redirectRoot(w, r, path) || !s.checkAllowed(w, r, path) {
		return
	}
	if !dmIsLocalhostHost(r.Host) { // H-1 DNS rebinding defense
		s.sendError(w, r, 421, "Misdirected Request")
		return
	}
	s.sendFile(w, r)
}

func (s *dshServer) doHead(w http.ResponseWriter, r *http.Request, path string) {
	if s.redirectRoot(w, r, path) || !s.checkAllowed(w, r, path) {
		return
	}
	if !dmIsLocalhostHost(r.Host) {
		s.sendError(w, r, 421, "Misdirected Request")
		return
	}
	s.sendFile(w, r)
}

func (s *dshServer) requested(path string) string {
	req, _, _ := strings.Cut(strings.TrimLeft(path, "/"), "?")
	return req
}

func (s *dshServer) isDashboard(path string) bool {
	req := s.requested(path)
	return req == "" || req == "token-optimizer" || req == s.name
}

func (s *dshServer) redirectRoot(w http.ResponseWriter, r *http.Request, path string) bool {
	if !s.isDashboard(path) || s.requested(path) == s.name {
		return false
	}
	h := w.Header()
	h.Set("Location", "/"+s.name)
	dshSecurity(h)
	w.WriteHeader(302)
	return true
}

func (s *dshServer) checkAllowed(w http.ResponseWriter, r *http.Request, path string) bool {
	if !s.isDashboard(path) {
		s.sendError(w, r, 403, "Forbidden")
		return false
	}
	return true
}

// sendFile is SimpleHTTPRequestHandler.send_head plus the copy for GET.
func (s *dshServer) sendFile(w http.ResponseWriter, r *http.Request) {
	f, err := os.Open(filepath.Join(s.dir, s.name))
	if err != nil {
		s.sendError(w, r, 404, "File not found")
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		s.sendError(w, r, 404, "File not found")
		return
	}
	_, noneMatch := r.Header["If-None-Match"]
	if ims := r.Header.Get("If-Modified-Since"); ims != "" && !noneMatch {
		if t, err := http.ParseTime(ims); err == nil && !st.ModTime().Truncate(time.Second).After(t) {
			dshSecurity(w.Header())
			w.WriteHeader(304)
			return
		}
	}
	h := w.Header()
	h["Content-Type"] = []string{dmGuessType(s.name)}
	h.Set("Content-Length", strconv.FormatInt(st.Size(), 10))
	h.Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	dshSecurity(h)
	w.WriteHeader(200)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
}

// dshLiveSavings is savings._live_savings_payload(days=30) on the units that
// deliver savings, cache_health and runway; ok=false where a unit hands off.
func dshLiveSavings() (out pyx.JsonObj, ok bool) {
	c, why := dshContext()
	if why != "" {
		return nil, false
	}
	built, err := analytics.DbBuild(c, dshUnitsFor(c, func(k string) bool {
		return k == "cache_health" || k == "runway" || strings.HasPrefix(k, "savings.")
	}))
	if err != nil || len(built.Failed) > 0 {
		return nil, false
	}
	savings, _ := dbcore.DbGet(built.Data, "savings")
	cache, _ := dbcore.DbGet(built.Data, "cache_health")
	runway, _ := dbcore.DbGet(built.Data, "runway")
	return pyx.JsonObj{{K: "ok", V: true}, {K: "savings", V: savings}, {K: "cache_health", V: cache}, {K: "runway", V: runway},
		{K: "generated_at", V: dbcore.DbISOFormat(c.Now(), c.Loc)}}, true
}

// ---- POST ----------------------------------------------------------------------------------

func (s *dshServer) doPost(w http.ResponseWriter, r *http.Request, path string) {
	if !s.requireLoopbackPeer(w, r) {
		return
	}
	if origin := r.Header.Get("Origin"); origin == "" || !dshOriginOK(origin) { // C-2
		s.sendError(w, r, 403, "Forbidden: invalid origin")
		return
	}
	if !dmIsLocalhostHost(r.Host) { // H-1
		s.sendError(w, r, 421, "Misdirected Request")
		return
	}
	expected := s.readToken() // M-4
	got := r.Header.Get("X-TO-Token")
	if expected == "" {
		s.sendError(w, r, 403, "Forbidden: invalid token")
		return
	}
	if !dmASCII(expected) || !dmASCII(got) {
		dmAbort() // hmac.compare_digest(str, str) raises TypeError
	}
	if subtle.ConstantTimeCompare([]byte(expected), []byte(got)) != 1 {
		s.sendError(w, r, 403, "Forbidden: invalid token")
		return
	}
	route, _, _ := strings.Cut(path, "?")
	length, ok := dmContentLength(r)
	if !ok {
		dmAbort() // int(Content-Length): ValueError
	}
	if length > dshMaxBody {
		s.sendError(w, r, 413, "Request body too large")
		return
	}
	var body any = pyx.JsonObj{}
	if length > 0 {
		if v, parsed := dmJSONBody(r, length); parsed && dmIsObj(v) {
			body = v
		}
	}
	switch route {
	case "/api/regenerate":
		s.postRegenerate(w, r, body)
		return
	case "/api/session-turns":
		s.postSessionTurns(w, r, body)
		return
	}
	nameV, _ := dmObjGet(body, "name")
	if !dmTruthy(nameV) {
		s.json(w, r, 400, pyx.JsonObj{{K: "error", V: "Missing 'name' field"}})
		return
	}
	switch route {
	case "/api/skill/archive", "/api/skill/restore", "/api/mcp/disable", "/api/mcp/enable":
		s.postManage(w, r, strings.TrimPrefix(route, "/api/"), nameV)
	case "/api/v5/toggle":
		s.postV5Toggle(w, r, body, nameV)
	default:
		s.json(w, r, 404, pyx.JsonObj{{K: "error", V: "Unknown endpoint"}})
	}
}

// postRegenerate is /api/regenerate: generate_standalone_dashboard(days,
// quiet=True, force=True) in this process; a build the port hands off runs
// `python measure.py dashboard --quiet --force [--days CHOICE]` (which saves
// an explicit window itself).
func (s *dshServer) postRegenerate(w http.ResponseWriter, r *http.Request, body any) {
	daysV, hasDays := dmObjGet(body, "days")
	if hasDays && !dshValidChoice(daysV) {
		s.json(w, r, 400, pyx.JsonObj{{K: "ok", V: false}, {K: "msg", V: "invalid history window"}})
		return
	}
	var choice any // nil: load(RUNTIME_DIR)
	if hasDays {
		if n, isNum := daysV.(json.Number); isNum {
			v, _ := strconv.ParseInt(string(n), 10, 64)
			choice = v
		} else {
			choice = "all"
		}
	}
	out, why := dshRegenNative(choice, hasDays)
	if why != "" {
		s.json(w, r, 500, pyx.JsonObj{{K: "ok", V: false}, {K: "msg", V: "regeneration failed: " + why}})
		return
	}
	code := 500
	if out {
		code = 200
	}
	s.json(w, r, code, pyx.JsonObj{{K: "ok", V: out}})
}

// dshValidChoice is dashboard_history.valid(value) for a JSON value.
func dshValidChoice(v any) bool {
	switch x := v.(type) {
	case string:
		return x == "all"
	case json.Number:
		if !pyx.NumberIsInt(x) {
			return false
		}
		n, err := strconv.ParseInt(string(x), 10, 64)
		return err == nil && n >= 1 && n <= analytics.DbMaxDays
	}
	return false
}

// dshRegenNative is the in-process rebuild: out is Python's bool(out), why is
// set when this binary cannot handle the build.
func dshRegenNative(choice any, save bool) (out bool, why string) {
	if err := platform.CatchSkip(func() { out, why = dshRegenNativeRaw(choice, save) }); err != nil {
		return false, platform.SkipWhy(err)
	}
	return out, why
}

func dshRegenNativeRaw(choice any, save bool) (out bool, why string) {
	c, why := dshContext()
	if why != "" {
		return false, why
	}
	c.Days, c.Quiet, c.Force = sessionstart.DshResolveChoice(c, choice), true, true
	path, err := sessionstart.DshGenerate(c, nil)
	if errors.Is(err, analytics.ErrDbFallback) {
		return false, err.Error()
	}
	if err != nil || path == "" {
		return false, ""
	}
	if save {
		dshSaveHistory(c.RuntimeDir, choice)
	}
	return true, ""
}

// dshChild runs `tokopt <sub> <args>`.
func dshChild(sub string, args, env []string, timeout time.Duration) dmExecResult {
	return dmOSExec{}.Run(dmChildArgv(sub, args...), env, timeout)
}

// postSessionTurns is /api/session-turns: a transcript under CLAUDE_DIR/projects only.
func (s *dshServer) postSessionTurns(w http.ResponseWriter, r *http.Request, body any) {
	rawV, _ := dmObjGet(body, "jsonl_path")
	if !dmTruthy(rawV) {
		s.json(w, r, 400, pyx.JsonObj{{K: "error", V: "Missing 'jsonl_path' field"}})
		return
	}
	raw, isStr := rawV.(string)
	if !isStr {
		dmAbort() // Path(non-str): TypeError
	}
	forbidden := func() { s.json(w, r, 403, pyx.JsonObj{{K: "error", V: "Forbidden: invalid session path"}}) }
	if strings.ContainsRune(raw, 0) {
		forbidden() // ValueError: embedded null character
		return
	}
	expanded, ok := platform.ExpandUser(raw)
	if !ok {
		dmAbort() // RuntimeError: Could not determine home directory.
	}
	path := platform.ResolveLoose(expanded)
	root := platform.ResolveLoose(filepath.Join(s.claudeDir, "projects"))
	if !dshUnder(path, root) {
		forbidden()
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		s.json(w, r, 404, pyx.JsonObj{{K: "error", V: "Session log not found"}})
		return
	}
	// Checked again on the opened handles: the file may be replaced between
	// the resolve above and the open.
	if !dshOpensUnder(path, filepath.Join(s.claudeDir, "projects")) {
		forbidden()
		return
	}
	if st.IsDir() {
		dmAbort() // open() of a directory raises
	}
	turns, ok := dshTurns(path)
	if !ok {
		s.json(w, r, 500, pyx.JsonObj{{K: "error", V: "Failed to load per-turn breakdown"}})
		return
	}
	s.json(w, r, 200, pyx.JsonObj{{K: "ok", V: true}, {K: "turns", V: turns}})
}

// dshTurns is parse_session_turns(path); ok=false where the port is unsure.
func dshTurns(path string) (turns any, ok bool) {
	if store.CatchHandoff(func() {
		if e, live := keepwarm.NewColEnvLive(time.Now()); live {
			turns, ok = keepwarm.ColTurns(e, path)
		}
	}) != nil {
		return nil, false
	}
	return turns, ok
}

// dshOpensUnder reports whether the file Windows opens for p lies under the
// directory it opens for root; false when either cannot be told.
func dshOpensUnder(p, root string) bool {
	final := func(name string) (string, bool) {
		f, err := os.Open(name)
		if err != nil {
			return "", false
		}
		defer f.Close()
		buf := make([]uint16, 32768)
		n, err := windows.GetFinalPathNameByHandle(windows.Handle(f.Fd()), &buf[0], uint32(len(buf)), 0)
		if err != nil || n == 0 || int(n) >= len(buf) {
			return "", false
		}
		return windows.UTF16ToString(buf[:n]), true
	}
	fp, ok := final(p)
	if !ok {
		return false
	}
	fr, ok := final(root)
	return ok && dshUnder(fp, fr)
}

// dshUnder is PureWindowsPath.relative_to succeeding (case-insensitive).
func dshUnder(p, root string) bool {
	lp, lr := strings.ToLower(p), strings.ToLower(strings.TrimRight(root, `\`))
	return lp == lr || strings.HasPrefix(lp, lr+`\`)
}

// postManage is /api/skill/* and /api/mcp/*: the api-manage command (this
// binary, its Python one where it hands off).
func (s *dshServer) postManage(w http.ResponseWriter, r *http.Request, endpoint string, nameV any) {
	name, isStr := nameV.(string)
	if !isStr {
		dmAbort()
	}
	failed := map[string]string{"skill/archive": "Failed to archive: ", "skill/restore": "Failed to restore: ",
		"mcp/disable": "Failed to disable: ", "mcp/enable": "Failed to enable: "}[endpoint] + name
	fail := func() {
		s.json(w, r, 500, pyx.JsonObj{{K: "ok", V: false}, {K: "message", V: failed}, {K: "manage", V: nil}})
	}
	res := dshChild("api-manage", []string{endpoint, name}, nil, 2*time.Minute)
	if res.TimedOut || res.StartErr != nil || res.Undecodable || res.Code != 0 {
		fail()
		return
	}
	payload, parsed, _ := dmLoads(res.Stdout)
	if !parsed || !dmIsObj(payload) {
		fail()
		return
	}
	okV, _ := dmObjGet(payload, "ok")
	code := 500
	if dmTruthy(okV) {
		code = 200
	}
	s.json(w, r, code, payload)
}

// postV5Toggle is /api/v5/toggle.
func (s *dshServer) postV5Toggle(w http.ResponseWriter, r *http.Request, body, nameV any) {
	enabledV, _ := dmObjGet(body, "enabled")
	enabled := dmTruthy(enabledV)
	switch nameV.(type) {
	case []any, pyx.JsonObj, map[string]any:
		dmAbort() // `name not in V5_FEATURES` of an unhashable value
	}
	name, isStr := nameV.(string)
	var feat *analytics.SsV5Feature
	for i := range analytics.SsV5Features {
		if analytics.SsV5Features[i].Name == name {
			feat = &analytics.SsV5Features[i]
		}
	}
	if !isStr || (feat == nil && name != dmV5Keepwarm) {
		text, ok := pyx.StrScalar(nameV)
		if !ok {
			dmAbort()
		}
		s.json(w, r, 400, pyx.JsonObj{{K: "error", V: "Unknown v5 feature: " + text}})
		return
	}
	code, payload, ok := dshV5Native(name, feat, enabled)
	if !ok {
		code, payload = dshV5Children(name, enabled)
	}
	s.json(w, r, code, payload)
}

func dshV5Envmsg(label, envVar string) pyx.JsonObj {
	return pyx.JsonObj{{K: "ok", V: false}, {K: "msg", V: label + " is set via an environment variable and cannot be toggled " +
		"from the dashboard. Change " + envVar + " in your settings."}}
}

func dshV5Msg(name, label string, ok, enabled bool) string {
	switch {
	case !ok:
		return "Failed to toggle " + name
	case enabled:
		return "Enabled: " + label
	}
	return "Disabled: " + label
}

// dshV5Native toggles in this process; ok=false (nothing written) where the
// port is unsure before the write.
func dshV5Native(name string, feat *analytics.SsV5Feature, enabled bool) (code int, payload pyx.JsonObj, ok bool) {
	if platform.CatchSkip(func() { code, payload, ok = dshV5NativeRaw(name, feat, enabled) }) != nil {
		return 0, nil, false
	}
	return code, payload, ok
}

func dshV5NativeRaw(name string, feat *analytics.SsV5Feature, enabled bool) (code int, payload pyx.JsonObj, ok bool) {
	e, live := quality.PtQualityEnvLive(time.Now())
	if !live {
		return 0, nil, false
	}
	c := &settings.SsCtx{Env: e, Home: e.ClaudeDir}
	envVar, label := "TOKEN_OPTIMIZER_KEEPWARM", "Keep-warm"
	if feat != nil {
		envVar, label = feat.EnvVar, feat.Label
	}
	analytics.DmV5Status(c) // a dry read: an unsure status hands off before the write
	if _, set := quality.ResolveFeatureEnv(c.Env, envVar); set {
		return 409, dshV5Envmsg(label, envVar), true
	}
	done := false
	if feat != nil { // keep-warm is paused: _set_v5_feature refuses it
		c.WriteConfigFlag(feat.ConfigKey, enabled)
		done = true
	}
	code = 500
	if done {
		code = 200
	}
	return code, pyx.JsonObj{{K: "ok", V: done}, {K: "msg", V: dshV5Msg(name, label, done, enabled)}, {K: "v5_features", V: dshV5StatusAfter(c)}}, true
}

// dshV5StatusAfter is the public status after a write; the `v5 status` command
// gives it where this process is unsure.
func dshV5StatusAfter(c *settings.SsCtx) pyx.JsonObj {
	status, err := platform.SkipValue(func() pyx.JsonObj { return dshV5Public(analytics.DmV5Status(c)) })
	if err != nil {
		return dshV5Public(dshV5StatusChild())
	}
	return status
}

// dshV5Public drops env_var and config_key from each feature.
func dshV5Public(status pyx.JsonObj) pyx.JsonObj {
	out := pyx.JsonObj{}
	for _, kv := range status {
		info, _ := kv.V.(pyx.JsonObj)
		pub := pyx.JsonObj{}
		for _, f := range info {
			if f.K != "env_var" && f.K != "config_key" {
				pub = append(pub, f)
			}
		}
		out = append(out, pyx.JsonKV{K: kv.K, V: pub})
	}
	return out
}

// dshV5StatusChild is `v5 status --json` (an empty status when it fails).
func dshV5StatusChild() pyx.JsonObj {
	res := dshChild("v5", []string{"status", "--json"}, nil, time.Minute)
	if res.TimedOut || res.StartErr != nil || res.Undecodable || res.Code != 0 {
		return pyx.JsonObj{}
	}
	v, parsed, _ := dmLoads(res.Stdout)
	o, isObj := v.(pyx.JsonObj)
	if !parsed || !isObj {
		return pyx.JsonObj{}
	}
	return o
}

// dshV5Children is the toggle through the `v5` commands, for a state this
// process cannot read: the env check from `v5 status --json`, then
// `v5 enable|disable NAME --json`.
func dshV5Children(name string, enabled bool) (int, pyx.JsonObj) {
	before := dshV5StatusChild()
	if info, ok := pyx.JsonObjGet(before, name); ok {
		src, _ := dmObjGet(info, "source")
		if src == "env" {
			label, _ := dmObjGet(info, "label")
			envVar, _ := dmObjGet(info, "env_var")
			ls, _ := label.(string)
			es, _ := envVar.(string)
			return 409, dshV5Envmsg(ls, es)
		}
	}
	done := false
	label := "Keep-warm"
	if name != dmV5Keepwarm {
		for _, f := range analytics.SsV5Features {
			if f.Name == name {
				label = f.Label
			}
		}
		action := "disable"
		if enabled {
			action = "enable"
		}
		res := dshChild("v5", []string{action, name, "--json"}, nil, time.Minute)
		done = !res.TimedOut && res.StartErr == nil && res.Code == 0
	}
	code := 500
	if done {
		code = 200
	}
	return code, pyx.JsonObj{{K: "ok", V: done}, {K: "msg", V: dshV5Msg(name, label, done, enabled)}, {K: "v5_features", V: dshV5Public(dshV5StatusChild())}}
}
