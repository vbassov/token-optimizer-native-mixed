# `toidx serve`: the dashboard daemon (package D1)

Go port of the generated `dashboard-server.py` (`daemon._generate_daemon_script`).
Code: `native/toidx/dm_*.go`. Not installed yet: the scheduled task still runs
the Python script. Installing and updating the task is package D2.

## Start

```
toidx serve [--snapshot-dir DIR] [--port N] [--dashboard FILE] [--token-path FILE]
            [--host-path FILE] [--thrash-path FILE] [--log-dir DIR]
            [--measure-py FILE] [--marketplace NAME] [--python EXE] [--version V]
```

Defaults are the paths `measure.py` derives from the snapshot dir
(`dashboard.html`, `daemon-token`, `dashboard-host`, `.daemon-thrash`, `logs/`),
port 24842.

**D2 must pass** `--measure-py`, `--marketplace` and `--python` in the task: they
are what the generator baked into the script. Pass `--snapshot-dir` too, so the
task does not depend on the environment.

Start order, as in the script: cap and reopen the logs, thrash/uninstall
tombstone check, bind address (`TOKEN_OPTIMIZER_DASHBOARD_HOST`, then
`TOKEN_OPTIMIZER_HOST`, then the host file, then `127.0.0.1`), bind, serve.
A tombstone, a missing page or a busy port exits 0.

## Contract

| Route | Method | Answer |
|---|---|---|
| `/__to_ping` | GET, HEAD | `token-optimizer-dashboard-v1`, no Host check |
| `/api/health` | GET, HEAD | `{ok, server, version}`, no Host check |
| `/api/token` | GET, HEAD | `{token}`; localhost Host + Origin (network mode: loopback client) |
| `/`, `/token-optimizer`, `/dashboard.html` | GET, HEAD | the page; GET on a page older than 120 s starts one background `dashboard --quiet` |
| `/api/v5/toggle` | POST | child `v5 enable\|disable <name> --json` (10 s) |
| `/api/skill/{archive,restore}`, `/api/mcp/{enable,disable}` | POST | child `api-manage <endpoint> <name>` (15 s) |
| `/api/regenerate` | POST | 202 + job; `collect --quiet` (45 s) then `dashboard --quiet --force [--days N]` (180 s) |
| `/api/regenerate/status` | POST | the job, or 404 |
| `/api/session-turns` | POST | child `conversation <stem> --json` (60 s) |
| any | OPTIONS | CORS preflight |

Every POST passes the Host check (421), the Origin check (403) and the
`X-TO-Token` check (403, one line per path per 30 s in `daemon-regen.log`).
Network mode skips the first two. At most 12 connections at once (then a bare
503); 10 s read timeout; one request per connection.

## Children and the temporary Python fallback

A child runs as `toidx <sub> <args>` when it is registered in
`dmNativeChildren` (`dm_child.go`). A Go command that exits 75 (hand-off,
nothing printed) is re-run through Python. Otherwise the daemon runs
`<python> <measure.py> <child> <args>`, finding `measure.py` like
`_resolve_measure_py()`. `TOKEN_OPTIMIZER_DAEMON_FORCE_PYTHON=1` ignores the
registry (the A/B harness uses it).

**The cut-over (G) removes every row below that still says Python.**

| Child | Today | Owner | To remove the fallback |
|---|---|---|---|
| `collect` | Go, Python on exit 75 | C1 | no hand-off left in `col_*.go` |
| `dashboard` (background and manual) | Python | C2 | register `dashboard`; the background start does **not** retry on exit 75, so it must not hand off there |
| `v5` | Python | D3 | register `v5` |
| `api-manage` | Python | D3 | register `api-manage` |
| `conversation` | Python | **none assigned** (`turns.go` already ports the parsing) | a `toidx conversation <stem> --json` command |

Also temporary: `--measure-py`, `--python`, `--marketplace`,
`resolveMeasurePy`, `dmFindPython`.

## Deliberate differences from Python

- The reason phrase of an error status line is the standard one (`403 Forbidden`,
  not `403 Forbidden: invalid token`). The message is still in the page body.
- HTTP/1.1 with `Connection: close` (Python: HTTP/1.0). `Server` and `Date`
  values differ.
- HEAD on `/__to_ping`, `/api/health` and `/api/token` sends no body (Python does).
- A negative `Content-Length` drops the connection at once (Python waits 10 s).
- Spawn error texts in `msg` are Go's rendering of the Windows error.
- JSON nested more than 200 levels drops the connection.

Python quirks kept on purpose: `$` accepts one trailing newline in names; a body
that is not an object, or a non-string name, drops the connection.

## Found while porting (not changed)

The page polls `GET /api/savings`, which only `dashboard --serve` answers. Both
daemons return 403 and the page keeps the numbers it already rendered.

## Tests

- `go test -run TestDm` (in-process, fake children; includes a check that every
  API path in `assets/dashboard.html` is a route).
- CI: `native/tests/hook_equivalence_daemon.py toidx.exe` starts the Python
  script and `toidx serve` on test ports with a stub `measure.py` and compares
  responses, child calls, log lines and tombstone files. No golden fixtures.

Python mirrored: `skills/token-optimizer/scripts/_measure/daemon.py`
(`_generate_daemon_script`, `_read_plugin_version`).
