package main

// dm_testenv_test.go: the shared fixture of the daemon server tests: a seeded
// snapshot dir, a fake child runner (no Python, no real process) and an
// in-process server on an ephemeral port.

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type dmFakeChild struct {
	Code   int     `json:"code"`
	Stdout string  `json:"stdout"`
	Stderr string  `json:"stderr"`
	Sleep  float64 `json:"sleep"`
}

// dmFakeExec answers children from a table keyed by the arguments after
// measure.py (for example "v5 enable alpha --json") and records every call.
type dmFakeExec struct {
	mu    sync.Mutex
	calls []string
	table map[string]dmFakeChild
	envs  []bool // INTERACTIVE set, per call
}

func (f *dmFakeExec) lookup(argv []string, env []string) dmFakeChild {
	key := strings.Join(argv[2:], " ")
	interactive := false
	for _, e := range env {
		if e == "TOKEN_OPTIMIZER_INTERACTIVE=1" {
			interactive = true
		}
	}
	f.mu.Lock()
	f.calls = append(f.calls, key)
	f.envs = append(f.envs, interactive)
	c, ok := f.table[key]
	f.mu.Unlock()
	if !ok {
		return dmFakeChild{Code: 2, Stderr: "unknown child: " + key}
	}
	return c
}

func (f *dmFakeExec) Run(argv, env []string, timeout time.Duration) dmExecResult {
	c := f.lookup(argv, env)
	if c.Sleep > 0 {
		time.Sleep(time.Duration(c.Sleep * float64(time.Second)))
	}
	return dmExecResult{Code: c.Code, Stdout: c.Stdout, Stderr: c.Stderr, argv: argv}
}

func (f *dmFakeExec) Start(argv, env []string, errf *os.File) (func(time.Duration) bool, error) {
	c := f.lookup(argv, env)
	done := make(chan struct{})
	go func() {
		time.Sleep(time.Duration(c.Sleep * float64(time.Second)))
		close(done)
	}()
	return func(d time.Duration) bool {
		select {
		case <-done:
			return true
		case <-time.After(d):
			return false
		}
	}, nil
}

func (f *dmFakeExec) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type dmEnv struct {
	t     *testing.T
	root  string
	snap  string
	cfg   dmConfig
	srv   *dmServer
	fake  *dmFakeExec
	ts    *httptest.Server
	token string
}

type dmResp struct {
	Status int
	Header http.Header
	Body   string
	Closed bool // "Connection: close" (the client strips the header)
}

// newDmEnv seeds <tmp>/snap (token, a stale dashboard.html) and a fake plugin
// tree for measure.py, and starts the server. mod may change the config first.
func newDmEnv(t *testing.T, mod func(*dmConfig)) *dmEnv {
	t.Helper()
	root := t.TempDir()
	snap := filepath.Join(root, "snap")
	if err := os.MkdirAll(snap, 0o777); err != nil {
		t.Fatal(err)
	}
	measure := filepath.Join(root, "cache", "mkt", "token-optimizer", "1.0.0", "skills", "token-optimizer", "scripts", "measure.py")
	if err := os.MkdirAll(filepath.Dir(measure), 0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(measure, []byte("# stub\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	cfg := dmConfig{
		Dashboard:       filepath.Join(snap, "dashboard.html"),
		TokenPath:       filepath.Join(snap, "daemon-token"),
		HostPath:        filepath.Join(snap, "dashboard-host"),
		ThrashPath:      filepath.Join(snap, ".daemon-thrash"),
		LogDir:          filepath.Join(snap, "logs"),
		Port:            24842,
		Version:         "9.9.9",
		MeasureFallback: measure,
		Marketplace:     "mkt",
		Python:          "PY",
	}
	if mod != nil {
		mod(&cfg)
	}
	e := &dmEnv{t: t, root: root, snap: snap, cfg: cfg, token: "tok-0123456789abcdef"}
	e.writeFile(cfg.TokenPath, e.token+"\n")
	e.writeDashboard("<html>dash</html>", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	e.fake = &dmFakeExec{table: map[string]dmFakeChild{}}
	e.srv = newDmServer(cfg)
	e.srv.exec = e.fake
	e.srv.native = nil // Python-fallback argv: the fake keys on the args after measure.py
	e.ts = httptest.NewServer(e.srv)
	t.Cleanup(e.ts.Close)
	t.Cleanup(e.waitIdle) // background jobs finish before the temp dir goes away
	return e
}

func (e *dmEnv) writeFile(path, content string) {
	e.t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
		e.t.Fatal(err)
	}
}

func (e *dmEnv) writeDashboard(content string, mtime time.Time) {
	e.t.Helper()
	e.writeFile(e.cfg.Dashboard, content)
	if err := os.Chtimes(e.cfg.Dashboard, mtime, mtime); err != nil {
		e.t.Fatal(err)
	}
}

func (e *dmEnv) child(key string, c dmFakeChild) { e.fake.table[key] = c }

// do sends one request; hdr overrides or (with an empty value) removes a header.
// Host is taken from hdr["Host"] when present.
func (e *dmEnv) do(method, path string, hdr map[string]string, body string) dmResp {
	e.t.Helper()
	req, err := http.NewRequest(method, e.ts.URL+path, strings.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	for k, v := range hdr {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return dmResp{Status: resp.StatusCode, Header: resp.Header, Body: string(data), Closed: resp.Close}
}

// post is an authenticated POST from a localhost page.
func (e *dmEnv) post(path, body string, hdr map[string]string) dmResp {
	h := map[string]string{"Origin": "http://localhost:24842", "X-TO-Token": e.token, "Content-Type": "application/json"}
	for k, v := range hdr {
		h[k] = v
	}
	return e.do("POST", path, h, body)
}

// tryPost is post() reporting only whether a response arrived (a dropped
// connection is an error).
func (e *dmEnv) tryPost(path, body string) error {
	req, err := http.NewRequest("POST", e.ts.URL+path, strings.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Origin", "http://localhost:24842")
	req.Header.Set("X-TO-Token", e.token)
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// waitCalls waits until n child calls were recorded.
func (e *dmEnv) waitCalls(n int) []string {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c := e.fake.callList(); len(c) >= n {
			return c
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatalf("timed out waiting for %d child calls, got %v", n, e.fake.callList())
	return nil
}

func (e *dmEnv) waitIdle() {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		e.srv.mu.Lock()
		busy := e.srv.regenInflight
		e.srv.mu.Unlock()
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.t.Fatal("regen guard never cleared")
}
