"""Check `toidx serve` against the generated Python dashboard daemon (Windows; run by CI).

The daemon is the scheduled task TokenOptimizerDashboard. Its Python form is the script
daemon._generate_daemon_script() writes (dashboard-server.py); its Go form is `toidx serve`
(native/toidx/dm_*.go, contract: native/daemon-spec.md). Both are started on test ports on a
seeded snapshot dir; the Python one runs a stub measure.py that logs every child call. The
same requests go to both and the normalised responses are compared.

toidx runs its own binary for child commands, which a test cannot stub, so a POST that made
the Python daemon start a child is left out (the Go unit tests, dm_serve_test.go, cover those
with a fake child runner). What remains: hosts, origins, tokens, methods, headers, the page,
body and name checks, and the crash-loop breaker.

    python native/tests/hook_equivalence_daemon.py path/to/toidx.exe

Compare only: no golden fixtures (they are frozen once, at the cut-over).

Normalisation:
- headers lower-cased; Date, Server and Connection dropped; Content-Length dropped for an empty
  body; the test port becomes {PORT}; a fresh page's Last-Modified becomes {MTIME}
- an error page (status >= 400, text/html) becomes its code, message and explanation (the
  surrounding markup differs between Python versions) and loses its Content-Length
- a job id in a body becomes {JOB}; a step's {JOB} is the last job id the server handed out
"""
import http.client
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"
MAGIC = "token-optimizer-dashboard-v1"
VERSION = "9.9.9"
TOKEN = "tok-0123456789abcdef"
PAGE = "<html>dash</html>"
STALE_MTIME = 1767323045  # 2026-01-02T03:04:05Z, long before any run: always stale
ORIGIN = "http://localhost:3000"
NO_WINDOW = getattr(subprocess, "CREATE_NO_WINDOW", 0)

STUB = '''import json, os, sys, time
here = os.path.dirname(os.path.abspath(__file__))
key = " ".join(sys.argv[1:])
with open(os.path.join(here, "calls.log"), "ab") as fh:
    fh.write(json.dumps(key).encode("utf-8") + b"\\n")
table = json.load(open(os.path.join(here, "stub-children.json"), encoding="utf-8"))
child = table.get(key)
if child is None:
    sys.stderr.write("unknown child: " + key)
    sys.exit(2)
if child.get("sleep"):
    time.sleep(child["sleep"])
sys.stdout.write(child.get("stdout", ""))
sys.stderr.write(child.get("stderr", ""))
sys.exit(child.get("code", 0))
'''

CHILDREN = {
    "v5 enable alpha --json": {"stdout": "note\n{\"x\": 1}"},
    "v5 disable alpha-2 --json": {"stdout": '{"v5_features": {"alpha-2": {"enabled": false}}, "z": 1}'},
    "v5 enable beta --json": {"stdout": '{"v5_features": {"beta": {"enabled": true}, "n": 1.5}}'},
    "v5 enable boom --json": {"code": 3, "stderr": "  nope \n"},
    "v5 enable listy --json": {"stdout": "[1]"},
    "api-manage skill/archive my-skill": {"stdout": '{"ok": true, "manage": {"skills": {"active": []}}}'},
    "api-manage skill/restore plain": {"stdout": "not json", "stderr": "oops\n"},
    "api-manage mcp/disable srv.one": {"stdout": '{"ok": false, "error": "no such server"}'},
    "api-manage mcp/enable empty": {},
    "collect --quiet": {"sleep": 1.0},
    "dashboard --quiet --force": {},
    "dashboard --quiet --force --days 30": {},
    "dashboard --quiet --force --days all": {},
    "dashboard --quiet": {},
    "conversation abcdef12-3456 --json": {"stdout": "notice line\n[{\"turn\": 1, \"cost\": 0.5, \"name\": \"\u00e9\"}]\n"},
    "conversation badjson1 --json": {"stdout": "[1, 2\n"},
    "conversation notlist1 --json": {"stdout": "{\"a\": 1}"},
    "conversation missing1 --json": {"code": 1},
}


def step(name, method="GET", path="/", headers=None, body=None, settle=None, host=None, content_length=None, expect=None):
    """expect: the status both servers must answer, for rules that matching each other cannot prove."""
    return dict(name=name, method=method, path=path, headers=dict(headers or {}), body=body,
                settle=settle, host=host, content_length=content_length, expect=expect)


def post(name, path, body, headers=None, **kw):
    h = {"Origin": ORIGIN, "X-TO-Token": TOKEN, "Content-Type": "application/json"}
    for k, v in (headers or {}).items():
        if v is None:
            h.pop(k, None)
        else:
            h[k] = v
    return step(name, "POST", path, h, body, **kw)


def profiles():
    p = []

    def add(name, steps, seed=None, startup=False):
        s = dict(token=TOKEN + "\n", dashboard="stale", host_file=None, thrash=None, env={}, children=CHILDREN)
        s.update(seed or {})
        p.append(dict(name=name, seed=s, steps=steps, startup=startup))

    get = lambda name, path="/", **kw: step(name, "GET", path, **kw)  # noqa: E731
    d = []
    d += [get("ping", "/__to_ping"), get("ping, foreign host", "/__to_ping", host="evil.example"), get("ping with query", "/__to_ping?x=1"),
          get("health", "/api/health"), get("health, localhost origin", "/api/health", headers={"Origin": "http://127.0.0.1:5000"}),
          get("health, lookalike origin", "/api/health", headers={"Origin": "http://127.0.0.1.evil.com"}),
          get("token", "/api/token"), get("token, localhost origin", "/api/token", headers={"Origin": ORIGIN}),
          get("token, foreign origin", "/api/token", headers={"Origin": "http://evil.example"}),
          get("token, foreign host", "/api/token", host="evil.example"),
          get("token, file origin", "/api/token", headers={"Origin": "file://"})]
    d += [step("page, stale: one background refresh", "GET", "/", settle="calls:1"),
          get("page again, throttled", "/"), get("page by name", "/dashboard.html"), get("page, token-optimizer", "/token-optimizer?x=1"),
          step("page, HEAD", "HEAD", "/"),
          get("page, If-Modified-Since current", "/", headers={"If-Modified-Since": "Fri, 02 Jan 2026 03:04:05 GMT"}),
          get("page, If-Modified-Since old", "/", headers={"If-Modified-Since": "Thu, 01 Jan 2026 00:00:00 GMT"}),
          get("page, If-Modified-Since + If-None-Match", "/", headers={"If-Modified-Since": "Fri, 02 Jan 2026 03:04:05 GMT", "If-None-Match": "x"}),
          get("page, garbage If-Modified-Since", "/", headers={"If-Modified-Since": "garbage"}),
          get("page, foreign host", "/", host="evil.example"), get("unknown route", "/nope"), get("api route by GET", "/api/regenerate"),
          get("savings (served by dashboard --serve only)", "/api/savings"),
          step("OPTIONS, localhost origin", "OPTIONS", "/api/regenerate", {"Origin": ORIGIN}),
          step("OPTIONS, foreign origin", "OPTIONS", "/x", {"Origin": "http://evil.example"}),
          step("OPTIONS, no origin", "OPTIONS", "/"), step("PUT", "PUT", "/x"), step("DELETE", "DELETE", "/")]
    d += [post("post, foreign host", "/api/v5/toggle", '{"name":"alpha"}', {}, host="evil.example"),
          post("post, no origin", "/api/v5/toggle", '{"name":"alpha"}', {"Origin": None}),
          post("post, foreign origin", "/api/v5/toggle", '{"name":"alpha"}', {"Origin": "http://evil.example"}),
          post("post, file origin", "/api/v5/toggle", '{"name":"alpha"}', {"Origin": "file://"}),
          post("post, no token", "/api/v5/toggle", '{"name":"alpha"}', {"X-TO-Token": None}),
          post("post, wrong token", "/api/v5/toggle", '{"name":"alpha"}', {"X-TO-Token": "nope"}),
          post("post, unknown route", "/api/unknown", "{}")]
    d += [post("v5, enable (stdout not JSON)", "/api/v5/toggle", '{"name":"alpha","enabled":1}'),
          post("v5, disable (features echoed)", "/api/v5/toggle", '{"name":"alpha-2"}'),
          post("v5, enable (float feature)", "/api/v5/toggle", '{"name":"beta","enabled":true}'),
          post("v5, child fails", "/api/v5/toggle", '{"name":"boom","enabled":true}'),
          post("v5, bad name", "/api/v5/toggle", '{"name":"bad name","enabled":true}'),
          post("v5, empty name", "/api/v5/toggle", '{"name":"","enabled":true}'),
          post("v5, missing name", "/api/v5/toggle", '{"enabled":true}'),
          post("v5, falsy name", "/api/v5/toggle", '{"name":0}'),
          post("v5, 65 chars", "/api/v5/toggle", json.dumps({"name": "a" * 65})),
          post("v5, invalid json", "/api/v5/toggle", "not json"),
          post("v5, payload too large", "/api/v5/toggle", json.dumps({"name": "a" * 5000})),
          post("v5, empty body", "/api/v5/toggle", ""),
          post("v5, array body (dropped)", "/api/v5/toggle", "[1]"),
          post("v5, string name list (dropped)", "/api/v5/toggle", '{"name":["a"]}'),
          post("v5, child prints an array (dropped)", "/api/v5/toggle", '{"name":"listy","enabled":true}')]
    d += [post("manage, skill archive", "/api/skill/archive", '{"name":"my-skill"}'),
          post("manage, mcp disable fails", "/api/mcp/disable", '{"name":"srv.one"}'),
          post("manage, child output not JSON", "/api/skill/restore", '{"name":"plain"}'),
          post("manage, empty output", "/api/mcp/enable", '{"name":"empty"}'),
          post("manage, bad name", "/api/skill/archive", '{"name":"a;b"}'),
          post("manage, empty name", "/api/skill/archive", '{"name":""}'),
          post("manage, invalid json", "/api/skill/archive", "nope")]
    d += [post("turns, ok", "/api/session-turns", json.dumps({"jsonl_path": "C:\\Users\\x\\.claude\\projects\\p\\abcdef12-3456.jsonl"})),
          post("turns, posix path", "/api/session-turns", '{"jsonl_path":"/a/b/abcdef12-3456.jsonl"}'),
          post("turns, bad child JSON", "/api/session-turns", '{"jsonl_path":"badjson1.jsonl"}'),
          post("turns, not a list", "/api/session-turns", '{"jsonl_path":"notlist1.jsonl"}'),
          post("turns, child fails", "/api/session-turns", '{"jsonl_path":"missing1.jsonl"}'),
          post("turns, not a jsonl", "/api/session-turns", '{"jsonl_path":"..\\\\x.txt"}'),
          post("turns, short stem", "/api/session-turns", '{"jsonl_path":"ab.jsonl"}'),
          post("turns, stem starts with dash", "/api/session-turns", '{"jsonl_path":"-abcdef.jsonl"}'),
          post("turns, empty path", "/api/session-turns", '{"jsonl_path":""}'),
          post("turns, number path", "/api/session-turns", '{"jsonl_path":5}'),
          post("turns, no path", "/api/session-turns", "{}"),
          post("turns, invalid json", "/api/session-turns", "nope"),
          post("turns, array body", "/api/session-turns", "[1]"),
          post("turns, payload too large", "/api/session-turns", " " * 65537)]
    d += [post("regenerate, start (days 30)", "/api/regenerate", '{"days":30}'),
          post("regenerate, already running", "/api/regenerate", "{}"),
          post("regenerate, status running", "/api/regenerate/status", '{"job_id":"{JOB}"}', settle="job"),
          post("regenerate, status done", "/api/regenerate/status", '{"job_id":"{JOB}"}'),
          post("regenerate, unknown job", "/api/regenerate/status", '{"job_id":"other"}'),
          post("regenerate, job id not a string", "/api/regenerate/status", '{"job_id":1}'),
          post("regenerate, days all", "/api/regenerate", '{"days":"all"}', settle="job"),
          post("regenerate, no body", "/api/regenerate", "", settle="job")]
    d += [post("regenerate, " + b, "/api/regenerate", b) for b in
          ['{"days":0}', '{"days":365001}', '{"days":true}', '{"days":1.5}', '{"days":"7"}', '{"days":[1]}', "[]", "nope"]]
    d += [post("regenerate, oversized body", "/api/regenerate", " " * 4097)]
    add("default", d)

    # a fresh page is not refreshed; an unknown child fails the manual regeneration
    add("fresh", [get("page, fresh", "/"), step("page, fresh, HEAD", "HEAD", "/"), get("ping", "/__to_ping")],
        dict(dashboard="fresh"))
    add("failing-regen", [post("regenerate, start", "/api/regenerate", "{}", settle="job"),
                          post("regenerate, status failed", "/api/regenerate/status", '{"job_id":"{JOB}"}')],
        dict(children={"collect --quiet": {"code": 1, "stderr": "boom"}}))
    add("no-token", [get("token (empty)", "/api/token"), post("post, no token file", "/api/v5/toggle", '{"name":"alpha"}'),
                     post("post, empty header", "/api/v5/toggle", '{"name":"alpha"}', {"X-TO-Token": ""})],
        dict(token=None))
    add("empty-token", [post("post, empty token file, empty header", "/api/v5/toggle", '{"name":"alpha"}', {"X-TO-Token": ""})],
        dict(token="\n"))
    add("network", [get("page, foreign host", "/", host="lan.example", settle="calls:1"), get("health", "/api/health"),
                    get("token", "/api/token", expect=200),
                    get("token, localhost origin", "/api/token", headers={"Origin": ORIGIN}, expect=200),
                    get("token, foreign host", "/api/token", host="lan.example", expect=403),
                    get("token, foreign origin", "/api/token", headers={"Origin": "http://evil.example"}, expect=403),
                    get("token, opaque origin", "/api/token", headers={"Origin": "null"}, expect=403),
                    get("token, rebound name", "/api/token", host="evil.example", headers={"Origin": "http://evil.example"},
                        expect=403),
                    step("post, foreign host and origin, wrong token", "POST", "/api/regenerate", {"X-TO-Token": "wrong"}, "{}", host="lan.example"),
                    step("post, no origin", "POST", "/api/v5/toggle", {"X-TO-Token": TOKEN}, '{"name":"alpha","enabled":true}'),
                    step("OPTIONS, origin", "OPTIONS", "/", {"Origin": "http://lan.example"}), step("OPTIONS, none", "OPTIONS", "/")],
        dict(env={"TOKEN_OPTIMIZER_DASHBOARD_HOST": "0.0.0.0"}))
    add("host-file-network", [get("health", "/api/health"), step("post, no origin", "POST", "/api/v5/toggle", {"X-TO-Token": TOKEN}, '{"name":"alpha"}')],
        dict(host_file="0.0.0.0\n"))
    add("no-page", [], dict(dashboard="missing"), startup=True)
    add("thrash-uninstalled", [], dict(thrash="uninstalled\n"), startup=True)
    add("thrash-fresh-tombstone", [], dict(thrash=""), startup=True)
    add("thrash-stale-tombstone", [get("ping", "/__to_ping")], dict(thrash="", thrash_age=3600))
    add("thrash-counter", [get("ping", "/__to_ping")], dict(thrash="2\r\n"))
    add("thrash-third-strike", [], dict(dashboard="missing", thrash="2\r\n"), startup=True)
    return p


# ---- environment ---------------------------------------------------------------------

def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def seed_work(work, seed):
    """Write the snapshot dir and the stub measure.py tree; return the paths."""
    snap = work / "snap"
    snap.mkdir(parents=True)
    scripts = work / "cache" / "mkt" / "token-optimizer" / "1.0.0" / "skills" / "token-optimizer" / "scripts"
    scripts.mkdir(parents=True)
    measure = scripts / "measure.py"
    measure.write_text(STUB, encoding="utf-8")
    (scripts / "stub-children.json").write_text(json.dumps(seed["children"]), encoding="utf-8")
    if seed["token"] is not None:
        (snap / "daemon-token").write_bytes(seed["token"].encode("utf-8"))
    page = snap / "dashboard.html"
    if seed["dashboard"] != "missing":
        page.write_text(PAGE, encoding="utf-8")
        t = time.time() if seed["dashboard"] == "fresh" else STALE_MTIME
        os.utime(page, (t, t))
    if seed["host_file"] is not None:
        (snap / "dashboard-host").write_bytes(seed["host_file"].encode("utf-8"))
    if seed["thrash"] is not None:
        th = snap / ".daemon-thrash"
        th.write_bytes(seed["thrash"].encode("utf-8"))
        if seed.get("thrash_age"):
            t = time.time() - seed["thrash_age"]
            os.utime(th, (t, t))
    return snap, measure, scripts


def clean_env(seed):
    env = {k: v for k, v in os.environ.items() if not k.startswith("TOKEN_OPTIMIZER_")}
    env.update(seed["env"])
    return env


_MEASURE = []


def measure_module():
    """measure.py imported once, against a throwaway snapshot dir and config dir."""
    if not _MEASURE:
        scratch = tempfile.mkdtemp(prefix="to-daemon-import-")
        saved = {k: os.environ.get(k) for k in ("TOKEN_OPTIMIZER_SNAPSHOT_DIR", "CLAUDE_CONFIG_DIR")}
        os.environ["TOKEN_OPTIMIZER_SNAPSHOT_DIR"] = str(Path(scratch) / "snap")
        os.environ["CLAUDE_CONFIG_DIR"] = str(Path(scratch) / "claude")
        sys.path.insert(0, str(SCRIPTS))
        try:
            import measure as m  # noqa: PLC0415
            _MEASURE.append(m)
        finally:
            sys.path.remove(str(SCRIPTS))
            for k, v in saved.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v
    return _MEASURE[0]


def python_script(snap, measure, port):
    """The generated daemon script, pointed at this profile's snapshot dir, port and stub."""
    m = measure_module()
    m.DASHBOARD_PATH = snap / "dashboard.html"
    m.DAEMON_TOKEN_PATH = snap / "daemon-token"
    m.DAEMON_HOST_PATH = snap / "dashboard-host"
    m.DAEMON_THRASH_BREADCRUMB = snap / ".daemon-thrash"
    m.DAEMON_LOG_DIR = snap / "logs"
    m.DAEMON_PORT = port
    m.TOKEN_OPTIMIZER_VERSION = VERSION
    text = m._generate_daemon_script()
    # a function replacement: re would unescape the backslashes of a Windows path in a string one
    text, n = re.subn(r"(?m)^MEASURE_PY_FALLBACK = .*$", lambda _: "MEASURE_PY_FALLBACK = %r" % str(measure), text)
    assert n == 1, "MEASURE_PY_FALLBACK line not found"
    text, n = re.subn(r"(?m)^MEASURE_PY_MARKETPLACE = .*$", "MEASURE_PY_MARKETPLACE = 'mkt'", text)
    assert n == 1, "MEASURE_PY_MARKETPLACE line not found"
    return text


def start_server(kind, toidx, work, seed, port):
    snap, measure, _ = seed_work(work, seed)
    env = clean_env(seed)
    if kind == "python":
        script = work / "dashboard-server.py"
        script.write_text(python_script(snap, measure, port), encoding="utf-8")
        argv = [sys.executable, str(script)]
    else:
        # The page refresh starts a real `dashboard` child: give it a home of its own.
        env.update(USERPROFILE=str(work / "home"), HOME=str(work / "home"))
        env.pop("CLAUDE_CONFIG_DIR", None)
        argv = [str(toidx), "serve", "--snapshot-dir", str(snap), "--port", str(port), "--version", VERSION]
    proc = subprocess.Popen(argv, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                            creationflags=NO_WINDOW)
    return proc, snap


def wait_ready(proc, port, timeout=20.0):
    """'up' when the ping answers, 'exited' when the process ended first, 'timeout'."""
    end = time.time() + timeout
    while time.time() < end:
        if proc.poll() is not None:
            return "exited"
        try:
            c = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            c.request("GET", "/__to_ping")
            if c.getresponse().status == 200:
                return "up"
        except OSError:
            pass
        time.sleep(0.1)
    return "timeout"


def stop(proc):
    if proc.poll() is None:
        proc.kill()
    try:
        proc.wait(timeout=10)
    except subprocess.TimeoutExpired:
        pass


# ---- requests and normalisation ---------------------------------------------------------

def send(port, st, job):
    """One request on a fresh connection -> raw response dict, or {"dropped": True}."""
    body = st["body"]
    if body is not None:
        body = body.replace("{JOB}", job or "")
    data = body.encode("utf-8") if body else b""
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=20)
    try:
        conn.putrequest(st["method"], st["path"], skip_host=True, skip_accept_encoding=True)
        conn.putheader("Host", st["host"] or "127.0.0.1:%d" % port)
        for k, v in st["headers"].items():
            conn.putheader(k, v)
        if st["method"] == "POST" or data:
            conn.putheader("Content-Length", str(st["content_length"] if st["content_length"] is not None else len(data)))
        conn.endheaders(data if data else None)
        r = conn.getresponse()
        raw = r.read()
        headers = {}
        for k, v in r.getheaders():
            k = k.lower()
            headers[k] = v if k not in headers else headers[k] + ", " + v
        return dict(status=r.status, headers=headers, body=raw.decode("utf-8", "replace"))
    except (http.client.HTTPException, ConnectionError, socket.timeout):
        return dict(dropped=True)
    except OSError:
        return dict(dropped=True)
    finally:
        conn.close()


ERR_MSG = re.compile(r"<p>Message: (.*)\.</p>")
ERR_CODE = re.compile(r"<p>Error code: (\d+)</p>")
ERR_EXPLAIN = re.compile(r"<p>Error code explanation: \d+ - (.*)\.</p>")
JOB_RE = re.compile(r'"job_id": "[0-9a-f]{32}"')


def normalise(raw, port, fresh):
    if raw.get("dropped"):
        return {"dropped": True}
    ctype = raw["headers"].get("content-type", "")
    body = raw["body"]
    out = dict(status=raw["status"])
    headers = {}
    for k, v in raw["headers"].items():
        if k in ("date", "server", "connection"):
            continue
        if k == "content-length" and (not body or raw["status"] == 304):
            continue
        v = v.replace(":%d" % port, ":{PORT}")
        if k == "last-modified" and fresh:
            v = "{MTIME}"
        headers[k] = v
    out["headers"] = dict(sorted(headers.items()))
    if raw["status"] >= 400 and ctype.startswith("text/html"):
        m, c, e = ERR_MSG.search(body), ERR_CODE.search(body), ERR_EXPLAIN.search(body)
        out["error_page"] = dict(code=int(c.group(1)) if c else None, message=m.group(1) if m else None,
                                 explain=e.group(1) if e else None)
        out["body"] = ""
        out["headers"].pop("content-length", None)  # it measures that markup
    else:
        out["body"] = JOB_RE.sub('"job_id": "{JOB}"', body.replace(":%d" % port, ":{PORT}"))
    return out


def read_calls(scripts):
    log = scripts / "calls.log"
    if not log.exists():
        return []
    return [json.loads(line) for line in log.read_text(encoding="utf-8").splitlines() if line.strip()]


def settle_step(st, port, scripts, job):
    how = st["settle"]
    if not how:
        return
    if how.startswith("calls:"):
        want = int(how.split(":")[1])
        end = time.time() + 15
        while time.time() < end and len(read_calls(scripts)) < want:
            time.sleep(0.05)
    elif how == "job":
        end = time.time() + 30
        while time.time() < end:
            probe = step("probe", "POST", "/api/regenerate/status", {"Origin": ORIGIN, "X-TO-Token": TOKEN},
                         json.dumps({"job_id": job or ""}))
            r = send(port, probe, job)
            if not r.get("dropped") and r["status"] == 200:
                state = json.loads(r["body"]).get("state")
                if state in ("done", "failed"):
                    break
            time.sleep(0.1)
    time.sleep(0.4)  # the in-flight guard is cleared just after the job state flips


def regen_log(snap):
    p = snap / "daemon-regen.log"
    if not p.exists():
        return []
    lines = p.read_bytes().decode("utf-8", "replace").splitlines()
    return [re.sub(r"^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d ", "", ln) for ln in lines if ln.strip()]


def run_profile(kind, toidx, prof, base):
    """Run one profile against one server kind; returns the recording."""
    work = Path(tempfile.mkdtemp(prefix="to-daemon-", dir=base))
    port = free_port()
    seed = prof["seed"]
    proc, snap = start_server(kind, toidx, work, seed, port)
    scripts = work / "cache" / "mkt" / "token-optimizer" / "1.0.0" / "skills" / "token-optimizer" / "scripts"
    rec = dict(version=1, profile=prof["name"], seed=seed, startup=prof["startup"], steps=[])
    try:
        state = wait_ready(proc, port, 8.0 if prof["startup"] else 25.0)
        if prof["startup"]:
            time.sleep(0.5)
            rec["serving"] = state == "up"
            rec["exit_code"] = proc.poll()
        else:
            if state != "up":
                raise SystemExit("%s server for %s: %s" % (kind, prof["name"], state))
            fresh = seed["dashboard"] == "fresh"
            job = None
            for st in prof["steps"]:
                raw = send(port, st, job)
                norm = normalise(raw, port, fresh)
                m = re.search(r'"job_id": "([0-9a-f]{32})"', raw.get("body", ""))
                if m:
                    job = m.group(1)
                settle_step(st, port, scripts, job)
                entry = dict(name=st["name"], request={k: st[k] for k in ("method", "path", "headers", "body", "host", "content_length")},
                             settle=st["settle"], expect=st["expect"], response=norm, calls=read_calls(scripts))
                rec["steps"].append(entry)
        rec["thrash_after"] = (snap / ".daemon-thrash").read_bytes().decode("utf-8") if (snap / ".daemon-thrash").exists() else None
        rec["regen_log"] = regen_log(snap)
    finally:
        stop(proc)
        shutil.rmtree(work, ignore_errors=True)
    return rec


def diff_records(a, b):
    out = []
    for key in ("serving", "exit_code", "thrash_after", "regen_log"):
        if a.get(key) != b.get(key):
            out.append("%s: %r vs %r" % (key, a.get(key), b.get(key)))
    for sa, sb in zip(a["steps"], b["steps"]):
        got = (sa["response"].get("status"), sb["response"].get("status"))
        if sa["expect"] is not None and got != (sa["expect"], sa["expect"]):
            out.append("step %r: expected status %d, python/go answered %r" % (sa["name"], sa["expect"], got))
        if sa["response"] != sb["response"]:
            out.append("step %r\n    python: %s\n    go:     %s" % (sa["name"], json.dumps(sa["response"], sort_keys=True), json.dumps(sb["response"], sort_keys=True)))
    return out


# ---- entry points -----------------------------------------------------------------------

def without_children(prof, toidx, base):
    """prof without the POSTs that start a child (and those that need such a job's id).
    A regeneration job starts its child after the reply, so it is known by its status (202,
    or 409 while one runs) instead of the call log. It also shares its in-flight flag with
    the page refresh, whose child is a real, slow `dashboard` run on the Go side only.
    Repeated until stable."""
    steps = prof["steps"]
    while steps:
        record = run_profile("python", toidx, dict(prof, steps=steps), base)
        kept, seen = [], 0
        for st, entry in zip(steps, record["steps"]):
            spawned, seen = len(entry["calls"]) > seen, len(entry["calls"])
            spawned = spawned or entry["response"].get("status") in (202, 409)
            if not (spawned and st["method"] == "POST") and "{JOB}" not in (st["body"] or ""):
                kept.append(st)
        if len(kept) == len(steps):
            break
        steps = kept
    return dict(prof, steps=[dict(st, settle=None) for st in steps])  # no call log to wait for


def compare(toidx, base):
    failures = 0
    for full in profiles():
        prof = without_children(full, toidx, base)
        py = run_profile("python", toidx, prof, base)
        go = run_profile("go", toidx, prof, base)
        problems = diff_records(py, go)
        print(("FAIL " if problems else "ok   ") + prof["name"], "(%d steps)" % len(py["steps"]))
        for line in problems:
            print("  ", line)
        failures += len(problems)
    print("OK" if not failures else "FAILED (%d)" % failures)
    return 1 if failures else 0


def main(argv):
    base = tempfile.mkdtemp(prefix="to-daemon-run-")
    try:
        if len(argv) == 1 and not argv[0].startswith("--"):
            return compare(Path(argv[0]).resolve(), base)
        print(__doc__)
        return 2
    finally:
        shutil.rmtree(base, ignore_errors=True)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
