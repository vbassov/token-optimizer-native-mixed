package dashboard

// dm_http.go: the HTTP side of `tokopt serve`, the Go port of the generated
// dashboard-server.py (daemon._generate_daemon_script): routes, headers, status
// codes and the static dashboard page. The contract was daemon-spec.md
// (`git show dc0a5264:docs/archive/native/daemon-spec.md`).
//
// Python's BaseHTTPRequestHandler answers HTTP/1.0 and closes after each
// response; this server disables keep-alive for the same reason (a worker
// permit is one request). Deliberate differences: the reason phrase of an error
// status line (Go cannot customise it), the Server and Date header values, and
// HEAD requests to the JSON/ping routes (net/http never sends a HEAD body).

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dashui"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dmMagic          = "token-optimizer-dashboard-v1"
	dmDefaultPort    = 24842
	dmFreshSeconds   = 120.0
	dmRegenBGTimeout = 300 * time.Second
	dmCSP            = "default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; font-src data:; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"
)

// dmConfig is everything the generator baked into the script, plus the paths
// derived from the snapshot dir.
type dmConfig struct {
	Dashboard   string // DASHBOARD
	TokenPath   string // TOKEN_PATH
	HostPath    string // HOST_PATH
	ThrashPath  string // THRASH_PATH
	LogDir      string // LOG_DIR
	Port        int    // PORT
	Version     string // TOKEN_OPTIMIZER_DAEMON_VERSION
	NetworkMode bool   // HOST == "0.0.0.0"
}

type dmJob struct{ id, state, progress string }

func (j dmJob) obj() pyx.Dict {
	return pyx.Dict{{K: "ok", V: true}, {K: "job_id", V: j.id}, {K: "state", V: j.state}, {K: "progress", V: j.progress}}
}

type dmServer struct {
	cfg   dmConfig
	exec  dmExecer
	clock func() float64 // time.time()

	mu            sync.Mutex // _STATE_LOCK
	lastRegen     float64
	regenInflight bool
	regenWhat     string  // what holds the guard (for the busy log line); "" when free
	regenSince    float64 // when it took the guard
	busyLogLast   float64 // last "refused: busy" log line (throttle)
	job           *dmJob  // nil is _regen_job == {}
	rejectLast    map[string]float64
	regenLog      string
}

func newDmServer(cfg dmConfig) *dmServer {
	return &dmServer{
		cfg:        cfg,
		exec:       dmOSExec{},
		clock:      func() float64 { return float64(time.Now().UnixNano()) / 1e9 },
		rejectLast: map[string]float64{},
		regenLog:   dmJoin(dmDir(cfg.Dashboard), "daemon-regen.log"),
	}
}

// dmAbort drops the connection without a response: what an exception that
// escapes do_GET/do_POST does in BaseHTTPRequestHandler.
func dmAbort() { panic(http.ErrAbortHandler) }

// ---- error pages and common headers ------------------------------------------

var dmReasons = map[int][2]string{
	400: {"Bad Request", "Bad request syntax or unsupported method"},
	403: {"Forbidden", "Request forbidden -- authorization will not help"},
	404: {"Not Found", "Nothing matches the given URI"},
	421: {"Misdirected Request", "Server is not able to produce a response"},
	501: {"Not Implemented", "Server does not support this operation"},
}

const dmErrorPage = `<!DOCTYPE HTML>
<html lang="en">
    <head>
        <meta charset="utf-8">
        <style type="text/css">
            :root {
                color-scheme: light dark;
            }
        </style>
        <title>Error response</title>
    </head>
    <body>
        <h1>Error response</h1>
        <p>Error code: %d</p>
        <p>Message: %s.</p>
        <p>Error code explanation: %d - %s.</p>
    </body>
</html>
`

// end_headers() of Handler: sent with every response.
func dmCommonHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", dmCSP)
}

func dmEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// sendError is BaseHTTPRequestHandler.send_error(code, message).
func (s *dmServer) sendError(w http.ResponseWriter, r *http.Request, code int, message string) {
	short, long := "???", "???"
	if rs, ok := dmReasons[code]; ok {
		short, long = rs[0], rs[1]
	}
	if message == "" {
		message = short
	}
	body := fmt.Sprintf(dmErrorPage, code, dmEsc(message), code, dmEsc(long))
	h := w.Header()
	dmCommonHeaders(h)
	h.Set("Connection", "close")
	h["Content-Type"] = []string{"text/html;charset=utf-8"}
	h.Set("Content-Length", fmt.Sprint(len(body)))
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// ---- header checks ------------------------------------------------------------

var (
	dmLocalhostHostRe   = pyx.LazyRe(`^(localhost|127\.0\.0\.1|\[::1\])(:[0-9]+)?$`)
	dmLocalhostOriginRe = pyx.LazyRe(`^https?://(localhost|127\.0\.0\.1|\[::1\])(:[0-9]+)?(/.*)?$`)
	dmViewableHostRe    = pyx.LazyRe(`^(\[[0-9A-Fa-f:.]+\]|[0-9A-Za-z._-]+)(?::([0-9]{1,5}))?$`)
	dmTailnetNameRe     = pyx.LazyRe(`^(?:[0-9a-z](?:[0-9a-z-]*[0-9a-z])?\.)+ts\.net$`)
)

// _is_localhost_host: localhost, 127.0.0.1 or [::1], with or without a port of
// digits only. Any other name is refused (H-1, DNS rebinding).
func dmIsLocalhostHost(host string) bool {
	return dmLocalhostHostRe().MatchString(strings.ToLower(pyx.StripSpace(host)))
}

// _is_localhost_origin: http(s)://localhost|127.0.0.1|[::1], ending there or
// followed by a numeric port and/or a path; or any file:// origin.
func dmIsLocalhostOrigin(origin string) bool {
	return dmLocalhostOriginRe().MatchString(origin) || strings.HasPrefix(origin, "file://")
}

// _is_loopback_peer: the client address is in 127.0.0.0/8, is ::1, or is an
// IPv4-mapped 127.0.0.0/8 address. A zoned address is never loopback.
func dmIsLoopbackPeer(addr string) bool {
	if strings.Contains(addr, "%") {
		return false
	}
	ip := net.ParseIP(addr)
	return ip != nil && ip.IsLoopback()
}

// _is_viewable_host: the page in network mode is served when the Host is
// localhost, an IP address, this machine's name (or <name>.local) or a *.ts.net
// name, with an optional port up to 65535. Anything else (a rebound DNS name)
// gets 421.
func dmIsViewableHost(host string) bool {
	m := dmViewableHostRe().FindStringSubmatch(host)
	if m == nil {
		return false
	}
	if m[2] != "" {
		if p, err := strconv.Atoi(m[2]); err != nil || p > 65535 {
			return false
		}
	}
	name := strings.ToLower(m[1])
	if strings.HasPrefix(name, "[") {
		a, err := netip.ParseAddr(name[1 : len(name)-1])
		return err == nil && a.Is6() && a.Zone() == ""
	}
	if a, err := netip.ParseAddr(name); err == nil && a.Is4() {
		return true
	}
	label := ""
	if own, err := os.Hostname(); err == nil {
		label, _, _ = strings.Cut(strings.ToLower(own), ".")
	}
	return name == "localhost" || (label != "" && (name == label || name == label+".local")) ||
		dmTailnetNameRe().MatchString(name)
}

// localOrigin is the Access-Control-Allow-Origin value of every response, in
// both modes: the Origin when it is local, else the daemon's own localhost URL.
// It never names a foreign origin.
func (s *dmServer) localOrigin(r *http.Request) string {
	if origin := r.Header.Get("Origin"); dmIsLocalhostOrigin(origin) {
		return origin
	}
	return fmt.Sprintf("http://localhost:%d", s.cfg.Port)
}

// readToken is _read_token(): "" when missing, a dropped connection when the
// file is not UTF-8 (UnicodeDecodeError is not an OSError).
func (s *dmServer) readToken() string {
	data, err := os.ReadFile(s.cfg.TokenPath)
	if err != nil {
		return ""
	}
	return pyx.StripSpace(dmDecodeText(data))
}

// dmDecodeText is open(..., "r", encoding="utf-8").read(): strict UTF-8,
// universal newlines.
func dmDecodeText(data []byte) string {
	if !dmUTF8Valid(data) {
		dmAbort()
	}
	return dmUniversalNewlines(string(data))
}

// sendAllowedOrigin is _send_allowed_origin: one rule for both modes, only a
// local Origin is ever named.
func (s *dmServer) sendAllowedOrigin(h http.Header, r *http.Request) {
	h.Set("Access-Control-Allow-Origin", s.localOrigin(r))
	h.Set("Access-Control-Allow-Credentials", "true")
}

// jsonResponse is _json_response(code, data).
func (s *dmServer) jsonResponse(w http.ResponseWriter, r *http.Request, code int, data any) {
	body := pyx.Dumps(data, true, false)
	h := w.Header()
	dmCommonHeaders(h)
	h["Content-Type"] = []string{"application/json; charset=utf-8"}
	h.Set("Content-Length", fmt.Sprint(len(body)))
	s.sendAllowedOrigin(h, r)
	w.WriteHeader(code)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// ---- routing --------------------------------------------------------------------

func dmClean(path string) string {
	c := strings.TrimLeft(path, "/")
	if i := strings.Index(c, "?"); i >= 0 {
		c = c[:i]
	}
	return c
}

// ServeHTTP dispatches like BaseHTTPRequestHandler: do_GET, do_HEAD, do_POST
// and do_OPTIONS exist, everything else is a 501.
func (s *dmServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.serveOrRedirect(w, r)
	case http.MethodPost:
		s.doPost(w, r)
	case http.MethodOptions:
		s.doOptions(w, r)
	default:
		s.sendError(w, r, 501, fmt.Sprintf("Unsupported method (%s)", dmPyRepr(r.Method)))
	}
}

// requireLocalhost is the H-1 Host rule for the page: localhost, or in network
// mode a viewable Host (dmIsViewableHost). It runs before any refresh starts.
func (s *dmServer) requireLocalhost(w http.ResponseWriter, r *http.Request) bool {
	ok := dmIsLocalhostHost(r.Host)
	if s.cfg.NetworkMode {
		ok = dmIsViewableHost(r.Host)
	}
	if !ok {
		s.sendError(w, r, 421, "Misdirected Request")
	}
	return ok
}

// requireLoopbackPeer: on a network bind, the token and every change are for
// this machine only (a LAN client can view the page, never change anything).
func (s *dmServer) requireLoopbackPeer(w http.ResponseWriter, r *http.Request) bool {
	ok := !s.cfg.NetworkMode || dmIsLoopbackPeer(dmClientIP(r))
	if !ok {
		s.jsonResponse(w, r, 403, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "loopback-only"}})
	}
	return ok
}

func dmClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *dmServer) serveOrRedirect(w http.ResponseWriter, r *http.Request) {
	clean := dmClean(r.RequestURI)
	if clean == "__to_ping" {
		body := dmMagic
		h := w.Header()
		dmCommonHeaders(h)
		h["Content-Type"] = []string{"text/plain; charset=utf-8"}
		h.Set("Content-Length", fmt.Sprint(len(body)))
		w.WriteHeader(200)
		_, _ = io.WriteString(w, body)
		return
	}
	if clean == "api/health" {
		s.jsonResponse(w, r, 200, pyx.Dict{{K: "ok", V: true}, {K: "server", V: "token-optimizer-daemon"}, {K: "version", V: s.cfg.Version}})
		return
	}
	if clean == "api/token" || clean == "api/savings" {
		// A loopback peer (network mode), then a localhost Host and no Origin
		// or a localhost one, in both modes: a loopback client alone proves
		// nothing, since a local browser or proxy connects from loopback for
		// anyone (rebound DNS name, foreign page).
		if !s.requireLoopbackPeer(w, r) {
			return
		}
		origin := r.Header.Get("Origin")
		if (origin != "" && !dmIsLocalhostOrigin(origin)) || !dmIsLocalhostHost(r.Host) {
			s.sendError(w, r, 403, "Forbidden")
			return
		}
		if clean == "api/savings" {
			// Reuse the daemon's guarded background refresh. The analytics
			// builder owns process globals and must not run in HTTP workers.
			if r.Method == http.MethodGet {
				s.maybeRefreshDashboard()
			}
			file, err := platform.OpenFileShared(s.cfg.Dashboard)
			if err == nil {
				defer file.Close()
				if st, err := file.Stat(); err == nil && st.Mode().IsRegular() {
					if data := dashui.ReadSummary(file, st.Size(), false); data != nil {
						s.jsonResponse(w, r, 200, data)
						return
					}
				}
			}
			s.jsonResponse(w, r, 503, pyx.Dict{{K: "ok", V: false}})
			return
		}
		s.jsonResponse(w, r, 200, pyx.Dict{{K: "token", V: s.readToken()}})
		return
	}
	if !s.requireLocalhost(w, r) {
		return
	}
	if clean == "" || clean == "token-optimizer" || clean == dmBase(s.cfg.Dashboard) {
		if r.Method == http.MethodGet {
			s.maybeRefreshDashboard()
		}
		s.serveDashboardFile(w, r)
		return
	}
	s.sendError(w, r, 403, "Forbidden")
}

func (s *dmServer) doOptions(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	dmCommonHeaders(h)
	s.sendAllowedOrigin(h, r)
	h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "Content-Type, X-TO-Token")
	w.WriteHeader(200)
}

// serveDashboardFile is SimpleHTTPRequestHandler.send_head for the dashboard
// page: 404 when it cannot be opened, 304 for a fresh If-Modified-Since,
// otherwise the bytes with Content-type, Content-Length and Last-Modified.
func (s *dmServer) serveDashboardFile(w http.ResponseWriter, r *http.Request) {
	// Shared delete: a rebuild can replace the page while it is being sent.
	f, err := platform.OpenFileShared(dmJoin(dmDir(s.cfg.Dashboard), dmBase(s.cfg.Dashboard)))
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
	if ims := r.Header.Get("If-Modified-Since"); ims != "" && r.Header.Get("If-None-Match") == "" {
		if t, err := http.ParseTime(ims); err == nil {
			if !st.ModTime().Truncate(time.Second).After(t) {
				dmCommonHeaders(w.Header())
				w.WriteHeader(304)
				return
			}
		}
	}
	h := w.Header()
	dmCommonHeaders(h)
	h["Content-Type"] = []string{dmGuessType(dmBase(s.cfg.Dashboard))}
	h.Set("Content-Length", fmt.Sprint(st.Size()))
	h.Set("Last-Modified", st.ModTime().UTC().Format(http.TimeFormat))
	w.WriteHeader(200)
	if r.Method != http.MethodHead {
		_, _ = io.Copy(w, f)
	}
}

func dmGuessType(name string) string {
	switch strings.ToLower(dmExt(name)) {
	case ".html", ".htm":
		return "text/html"
	case ".json":
		return "application/json"
	case ".js":
		return "text/javascript"
	case ".css":
		return "text/css"
	case ".txt":
		return "text/plain"
	}
	return "application/octet-stream"
}
