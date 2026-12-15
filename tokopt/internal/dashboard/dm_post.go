package dashboard

// dm_post.go: Handler.do_POST of the generated dashboard-server.py. Layered
// defence first (loopback peer, Host allowlist, Origin, per-install token),
// then the routes.
// Anything Python lets escape as an exception (a bad Content-Length outside a
// try, a JSON body that is not an object, a name that is not a string) drops the
// connection here too (dmAbort).

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var (
	dmFeatureName = pyx.LazyRe(`^[a-zA-Z0-9_-]{1,64}$`)
	dmManageName  = pyx.LazyRe(`^[A-Za-z0-9_.@:/ -]{1,160}$`)
	dmSessionStem = pyx.LazyRe(`^[A-Za-z0-9][A-Za-z0-9_-]{5,127}$`)
)

const (
	// The collect child ends itself after 20 s when it has no terminal (the hook
	// path), so this only bounds a stuck start-up (a held lock).
	dmRegenStepTimeout = 45 * time.Second
	dmDashboardTimeout = 180 * time.Second
	// The full-history build reads the whole history: 70 s with warm caches
	// and over 200 s with cold ones on ~1.3k transcripts (4.8 GB).
	dmDashboardAllTimeout = 600 * time.Second
)

// doPost: the same layered defence in both modes: a loopback peer (network
// mode), a localhost Host, a localhost Origin, then the token.
func (s *dmServer) doPost(w http.ResponseWriter, r *http.Request) {
	if !s.requireLoopbackPeer(w, r) {
		return
	}
	if !dmIsLocalhostHost(r.Host) {
		s.sendError(w, r, 421, "Misdirected Request")
		return
	}
	if origin := r.Header.Get("Origin"); origin == "" || !dmIsLocalhostOrigin(origin) {
		s.sendError(w, r, 403, "Forbidden: invalid origin")
		return
	}
	expected := s.readToken()
	got := r.Header.Get("X-TO-Token")
	clean := dmClean(r.RequestURI)
	// hmac.compare_digest(str, str) raises TypeError for a non-ASCII argument.
	if !dmASCII(expected) || !dmASCII(got) {
		dmAbort()
	}
	if expected == "" || subtle.ConstantTimeCompare([]byte(expected), []byte(got)) != 1 {
		s.logRejectRegen(clean)
		s.sendError(w, r, 403, "Forbidden: invalid token")
		return
	}

	switch clean {
	case "api/v5/toggle":
		s.postV5Toggle(w, r)
	case "api/skill/archive", "api/skill/restore", "api/mcp/disable", "api/mcp/enable":
		s.postManage(w, r, clean)
	case "api/regenerate", "api/regenerate/status":
		s.postRegenerate(w, r, clean)
	case "api/session-turns":
		s.postSessionTurns(w, r)
	default:
		s.sendError(w, r, 403, "Forbidden")
	}
}

func dmASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// contentLength is int(self.headers.get("Content-Length", 0)); ok=false is the
// ValueError of a value int() rejects.
func dmContentLength(r *http.Request) (int64, bool) {
	v, present := r.Header["Content-Length"]
	if !present || len(v) == 0 {
		return 0, true
	}
	return dmPyInt(v[0])
}

// readBody is self.rfile.read(length): up to length bytes, fewer at EOF.
func dmReadBody(r *http.Request, length int64) []byte {
	if length <= 0 {
		return nil
	}
	data, _ := io.ReadAll(io.LimitReader(r.Body, length))
	return data
}

// jsonBody decodes the request body like
// `json.loads(rfile.read(length).decode("utf-8")) if length else {}`.
// ok=false is a ValueError/UnicodeDecodeError; an unjudgeable nesting depth
// drops the connection.
func dmJSONBody(r *http.Request, length int64) (body any, ok bool) {
	if length == 0 {
		return pyx.Dict{}, true
	}
	data := dmReadBody(r, length)
	if !dmUTF8Valid(data) {
		return nil, false
	}
	v, parsed, unsure := dmLoads(string(data))
	if unsure {
		dmAbort()
	}
	if !parsed {
		return nil, false
	}
	return v, true
}

// ---- api/v5/toggle -------------------------------------------------------------

func (s *dmServer) postV5Toggle(w http.ResponseWriter, r *http.Request) {
	length, ok := dmContentLength(r)
	if !ok || length < 0 {
		dmAbort()
	}
	if length > 4096 {
		s.jsonResponse(w, r, 413, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "payload too large"}})
		return
	}
	body, ok := dmJSONBody(r, length)
	if !ok {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "invalid json"}})
		return
	}
	if !dmIsObj(body) {
		dmAbort() // body.get on a list/str/number/None
	}
	nameV, _ := dmObjGet(body, "name")
	enabledV, _ := dmObjGet(body, "enabled")
	enabled := dmTruthy(enabledV)
	if !dmTruthy(nameV) {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "invalid feature name"}})
		return
	}
	name, isStr := nameV.(string)
	if !isStr {
		dmAbort() // re.match(pattern, non-str): TypeError
	}
	if !dmMatchDollar(dmFeatureName(), name) {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "invalid feature name"}})
		return
	}
	action := "disable"
	if enabled {
		action = "enable"
	}
	res := s.runChild(nil, 10*time.Second, "v5", action, name, "--json")
	if res.TimedOut || res.StartErr != nil {
		s.jsonResponse(w, r, 500, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "toggle backend unavailable: " + res.errText()}})
		return
	}
	if res.Undecodable {
		dmAbort()
	}
	if res.Code == 0 {
		var feats any = pyx.Dict{}
		if v, parsed, unsure := dmLoads(res.Stdout); unsure {
			dmAbort()
		} else if parsed {
			if !dmIsObj(v) {
				dmAbort() // parsed.get on a non-dict
			}
			if f, present := dmObjGet(v, "v5_features"); present {
				feats = f
			}
		}
		state := "DISABLED"
		if enabled {
			state = "ENABLED"
		}
		s.jsonResponse(w, r, 200, pyx.Dict{{K: "ok", V: true}, {K: "msg", V: state + ": " + name}, {K: "v5_features", V: feats}})
		return
	}
	s.jsonResponse(w, r, 500, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: pyx.StripSpace(res.Stderr)}})
}

// ---- api/skill/*, api/mcp/* ----------------------------------------------------

func (s *dmServer) postManage(w http.ResponseWriter, r *http.Request, clean string) {
	length, ok := dmContentLength(r)
	if !ok || length < 0 {
		dmAbort()
	}
	if length > 4096 {
		s.jsonResponse(w, r, 413, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "payload too large"}})
		return
	}
	body, ok := dmJSONBody(r, length)
	if !ok {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "invalid json"}})
		return
	}
	if !dmIsObj(body) {
		dmAbort()
	}
	nameV, _ := dmObjGet(body, "name")
	if !dmTruthy(nameV) {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "invalid name"}})
		return
	}
	name, isStr := nameV.(string)
	if !isStr {
		dmAbort()
	}
	if !dmMatchDollar(dmManageName(), name) {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "invalid name"}})
		return
	}
	endpoint := clean[len("api/"):]
	res := s.runChild(nil, 15*time.Second, "api-manage", endpoint, name)
	if res.TimedOut || res.StartErr != nil {
		s.jsonResponse(w, r, 500, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "manage backend unavailable: " + res.errText()}})
		return
	}
	if res.Undecodable {
		dmAbort()
	}
	payload, parsed, unsure := dmLoads(res.Stdout)
	if unsure {
		dmAbort()
	}
	if !parsed {
		msg := res.Stderr
		if msg == "" {
			msg = res.Stdout
		}
		if msg == "" {
			msg = "manage failed"
		}
		msg = pyx.StripSpace(msg)
		if rs := []rune(msg); len(rs) > 200 {
			msg = string(rs[:200])
		}
		s.jsonResponse(w, r, 500, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: msg}})
		return
	}
	if !dmIsObj(payload) {
		dmAbort() // payload.get on a non-dict
	}
	okV, _ := dmObjGet(payload, "ok")
	code := 500
	if dmTruthy(okV) {
		code = 200
	}
	s.jsonResponse(w, r, code, payload)
}

// ---- api/regenerate, api/regenerate/status ---------------------------------------

func (s *dmServer) postRegenerate(w http.ResponseWriter, r *http.Request, clean string) {
	invalid := func() {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "Invalid request."}})
	}
	length, ok := dmContentLength(r)
	if !ok || length < 0 || length > 4096 {
		invalid()
		return
	}
	body, ok := dmJSONBody(r, length)
	if !ok || !dmIsObj(body) {
		invalid()
		return
	}
	days, hasDays := dmObjGet(body, "days")
	var daysArg string
	if hasDays && days != nil {
		switch d := days.(type) {
		case string:
			if d != "all" {
				invalid()
				return
			}
			daysArg = "all"
		case json.Number:
			n := d.String()
			if strings.ContainsAny(n, ".eE") {
				invalid()
				return
			}
			v, err := strconv.ParseInt(n, 10, 64)
			if err != nil || v < 1 || v > 365000 {
				invalid()
				return
			}
			daysArg = strconv.FormatInt(v, 10)
		default:
			invalid()
			return
		}
	}

	if strings.HasSuffix(clean, "/status") {
		var result pyx.Dict
		jobID, _ := dmObjGet(body, "job_id")
		s.mu.Lock()
		if s.job != nil {
			if id, isStr := jobID.(string); isStr && id == s.job.id {
				result = s.job.obj()
			}
		}
		s.mu.Unlock()
		if result != nil {
			s.jsonResponse(w, r, 200, result)
		} else {
			s.jsonResponse(w, r, 404, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "Regeneration job not found."}})
		}
		return
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		s.jsonResponse(w, r, 500, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "Could not start the update. Please try again."}})
		return
	}
	jobID := hex.EncodeToString(raw[:])
	s.mu.Lock()
	if s.regenInflight {
		what, since := s.regenWhat, s.regenSince
		s.mu.Unlock()
		s.logRegenBusy(what, since)
		s.jsonResponse(w, r, 409, pyx.Dict{{K: "ok", V: false}, {K: "msg", V: "A regeneration is already running."}})
		return
	}
	s.regenInflight = true
	s.regenSince = s.clock()
	s.regenWhat = "manual regen"
	s.job = &dmJob{id: jobID, state: "running", progress: "Collecting usage data."}
	s.mu.Unlock()
	go s.runRegen(daysArg)
	s.jsonResponse(w, r, 202, pyx.Dict{{K: "ok", V: true}, {K: "job_id", V: jobID}})
}

// runRegen is run_regen(): collect, then dashboard --force [--days N].
func (s *dmServer) runRegen(days string) {
	defer func() {
		s.mu.Lock()
		s.regenInflight, s.regenWhat = false, ""
		s.mu.Unlock()
	}()
	window := "default window"
	if days != "" {
		window = "days=" + days
	}
	fail := func(why string) {
		s.logRegen("MANUAL regen failed: " + why)
		s.mu.Lock()
		s.job.state, s.job.progress = "failed", "Could not update the dashboard. Please try again."
		s.mu.Unlock()
	}
	for _, step := range []string{"collect", "dashboard"} {
		args := []string{"--quiet"}
		timeout := dmRegenStepTimeout
		progress := "Collecting usage data."
		if step == "dashboard" {
			args = append(args, "--force")
			if days != "" {
				args = append(args, "--days", days)
			}
			timeout = dmDashboardTimeout
			if days == "all" {
				timeout = dmDashboardAllTimeout
			}
			progress = "Updating the dashboard."
		}
		s.mu.Lock()
		s.job.progress = progress
		s.regenWhat = "manual regen (" + step + " step, " + window + ")"
		s.mu.Unlock()
		res := s.runChild(dmInteractiveEnv(), timeout, step, args...)
		if res.TimedOut || res.StartErr != nil {
			fail(res.errText())
			return
		}
		if res.Undecodable {
			fail("'utf-8' codec can't decode output")
			return
		}
		if res.Code != 0 {
			out := res.Stderr
			if out == "" {
				out = res.Stdout
			}
			if rs := []rune(out); len(rs) > 300 {
				out = string(rs[:300])
			}
			s.logRegen("MANUAL regen failed at " + step + ": " + out)
			fail("regeneration failed")
			return
		}
	}
	s.mu.Lock()
	s.job.state, s.job.progress = "done", "Dashboard updated."
	s.mu.Unlock()
}

// ---- api/session-turns ------------------------------------------------------------

func (s *dmServer) postSessionTurns(w http.ResponseWriter, r *http.Request) {
	length, ok := dmContentLength(r)
	if !ok {
		dmAbort()
	}
	if length < 0 || length > 65536 {
		s.jsonResponse(w, r, 413, pyx.Dict{{K: "error", V: "Request body too large"}})
		return
	}
	body, ok := dmJSONBody(r, length)
	if !ok {
		body = pyx.Dict{}
	}
	rawPath := ""
	var rawV any
	if dmIsObj(body) {
		rawV, _ = dmObjGet(body, "jsonl_path")
	}
	if !dmTruthy(rawV) {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "error", V: "Missing 'jsonl_path' field"}})
		return
	}
	rp, isStr := rawV.(string)
	if !isStr {
		s.jsonResponse(w, r, 400, pyx.Dict{{K: "error", V: "Missing 'jsonl_path' field"}})
		return
	}
	rawPath = rp
	name := dmNtBasename(rawPath)
	stem := ""
	if strings.HasSuffix(name, ".jsonl") {
		stem = name[:len(name)-len(".jsonl")]
	}
	if !dmMatchDollar(dmSessionStem(), stem) {
		s.jsonResponse(w, r, 403, pyx.Dict{{K: "error", V: "Forbidden: invalid session path"}})
		return
	}
	res := s.runChild(nil, 60*time.Second, "conversation", stem, "--json")
	if res.TimedOut || res.StartErr != nil {
		s.jsonResponse(w, r, 500, pyx.Dict{{K: "error", V: "Failed to load per-turn breakdown"}})
		return
	}
	if res.Undecodable {
		dmAbort()
	}
	if res.Code != 0 {
		s.jsonResponse(w, r, 404, pyx.Dict{{K: "error", V: "Session log not found"}})
		return
	}
	out := res.Stdout
	var turns any
	found := false
	starts := []int{0}
	for i := 0; i < len(out); i++ {
		if out[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	for _, st := range starts {
		if !strings.HasPrefix(out[st:], "[") {
			continue
		}
		v, parsed, unsure := dmLoads(out[st:])
		if unsure {
			dmAbort()
		}
		if parsed {
			turns, found = v, true
			break
		}
	}
	list, isList := turns.([]any)
	if !found || !isList {
		s.jsonResponse(w, r, 500, pyx.Dict{{K: "error", V: "Failed to load per-turn breakdown"}})
		return
	}
	s.jsonResponse(w, r, 200, pyx.Dict{{K: "ok", V: true}, {K: "turns", V: list}})
}
