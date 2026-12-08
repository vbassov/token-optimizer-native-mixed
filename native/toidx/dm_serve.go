package main

// dm_serve.go: `toidx serve`, the Go replacement of the scheduled task's
// `pythonw dashboard-server.py` (daemon._generate_daemon_script). Start-up order
// is the script's: cap and reopen the logs, thrash/uninstall tombstone check,
// bind address (env, host file, 127.0.0.1), bind, serve. Every failure that the
// script answers with sys.exit(0) exits 0 here too, so a service manager's
// "restart on unsuccessful exit" never hot-loops.
//
//	toidx serve [--snapshot-dir DIR] [--port N] [--dashboard FILE] [--token-path FILE]
//	            [--host-path FILE] [--thrash-path FILE] [--log-dir DIR]
//	            [--measure-py FILE] [--marketplace NAME] [--python EXE] [--version V]
//
// Every path defaults to the one measure.py derives from the snapshot dir.

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	dmMaxWorkers     = 12
	dmRequestTimeout = 10 * time.Second
	dmThrashLimit    = 3
	dmUninstallMark  = "uninstalled"
)

// runServe is the `serve` subcommand. It returns only when the server stops.
func runServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	snap := fs.String("snapshot-dir", "", "snapshot dir (default: resolved like measure.py)")
	port := fs.Int("port", dmDefaultPort, "port")
	dashboard := fs.String("dashboard", "", "dashboard.html path")
	tokenPath := fs.String("token-path", "", "daemon-token path")
	hostPath := fs.String("host-path", "", "dashboard-host path")
	thrashPath := fs.String("thrash-path", "", ".daemon-thrash path")
	logDir := fs.String("log-dir", "", "log directory")
	measurePy := fs.String("measure-py", "", "measure.py the daemon was generated against (fallback children)")
	marketplace := fs.String("marketplace", "", "marketplace identity of the generating install")
	python := fs.String("python", "", "interpreter for the temporary Python fallback children")
	version := fs.String("version", "", "version reported by /api/health (default: plugin.json beside measure.py)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := dmBuildConfig(*snap, *port, *dashboard, *tokenPath, *hostPath, *thrashPath, *logDir, *measurePy, *marketplace, *python, *version)
	if err != nil {
		fmt.Fprintln(os.Stderr, "[Token Optimizer] serve:", err)
		return 2
	}
	dmCapLog(filepath.Join(cfg.LogDir, "stdout.log"), dmLogCapBytes)
	dmCapLog(filepath.Join(cfg.LogDir, "stderr.log"), dmLogCapBytes)
	dmRedirectStdio(cfg.LogDir)

	if !dmThrashCheck(cfg, time.Now) {
		return 0 // exit 0: the service manager stops respawning
	}
	host := dmResolveHost(cfg.HostPath)
	cfg.NetworkMode = host == "0.0.0.0"
	if cfg.NetworkMode {
		fmt.Fprintf(os.Stderr, "[Token Optimizer] Network mode: binding %s:%d\n", host, cfg.Port)
		fmt.Fprintln(os.Stderr, "  Dashboard and toggle API accessible from LAN. Token auth required for mutations.")
	}
	if host == "::1" {
		return 0 // the script binds AF_INET: "::1" fails and the script exits 0
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(host, fmt.Sprint(cfg.Port)))
	if err != nil {
		return 0 // port in use (or our old instance still dying): exit 0, KeepAlive backs off
	}
	srv := newDmServer(cfg)
	if err := dmServe(ln, srv); err != nil {
		return 0
	}
	return 0
}

func dmBuildConfig(snap string, port int, dashboard, tokenPath, hostPath, thrashPath, logDir, measurePy, marketplace, python, version string) (dmConfig, error) {
	if snap == "" {
		d, ok := ptSnapshotDir()
		if !ok && (dashboard == "" || tokenPath == "" || hostPath == "" || thrashPath == "" || logDir == "") {
			return dmConfig{}, fmt.Errorf("cannot resolve the snapshot dir; pass --snapshot-dir")
		}
		snap = d
	}
	pick := func(v, name string) string {
		if v != "" {
			return v
		}
		return filepath.Join(snap, name)
	}
	cfg := dmConfig{
		Dashboard:       pick(dashboard, "dashboard.html"),
		TokenPath:       pick(tokenPath, "daemon-token"),
		HostPath:        pick(hostPath, "dashboard-host"),
		ThrashPath:      pick(thrashPath, ".daemon-thrash"),
		LogDir:          pick(logDir, "logs"),
		Port:            port,
		MeasureFallback: measurePy,
		Marketplace:     marketplace,
		Python:          python,
		Version:         version,
	}
	if cfg.MeasureFallback == "" {
		cfg.MeasureFallback = dmDefaultMeasurePy()
	}
	if cfg.Python == "" {
		cfg.Python = dmFindPython()
	}
	if cfg.Version == "" {
		cfg.Version = dmPluginVersion(cfg.MeasureFallback)
	}
	return cfg, nil
}

// dmDefaultMeasurePy is where measure.py lives when the task did not say:
// TOKEN_OPTIMIZER_MEASURE_PY, CLAUDE_PLUGIN_ROOT, then beside this binary
// (<plugin>/native/bin/toidx.exe).
func dmDefaultMeasurePy() string {
	rel := filepath.Join("skills", "token-optimizer", "scripts", "measure.py")
	if v := os.Getenv("TOKEN_OPTIMIZER_MEASURE_PY"); v != "" {
		return v
	}
	if v := os.Getenv("CLAUDE_PLUGIN_ROOT"); v != "" {
		return filepath.Join(v, rel)
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for i := 0; i < 3; i++ {
			// Once measure.py is gone its place still names the plugin root
			// and version (dmPluginVersion), while the scripts dir remains.
			if cand := filepath.Join(dir, rel); dmIsFile(cand) || rpGone(cand) && dmIsDir(filepath.Dir(cand)) {
				return cand
			}
			dir = filepath.Dir(dir)
		}
	}
	return rel
}

// dmPluginVersion is _read_plugin_version(): <plugin root>/.claude-plugin/
// plugin.json "version" for the shipped layout, else "0.0.0".
func dmPluginVersion(measurePy string) string {
	abs, err := filepath.Abs(measurePy)
	if err != nil {
		return "0.0.0"
	}
	parts := strings.Split(abs, string(os.PathSeparator))
	n := len(parts)
	if n < 5 || parts[n-1] != "measure.py" || parts[n-2] != "scripts" || parts[n-3] != "token-optimizer" || parts[n-4] != "skills" {
		return "0.0.0"
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(abs))))
	data, err := os.ReadFile(filepath.Join(root, ".claude-plugin", "plugin.json"))
	if err != nil || !dmUTF8Valid(data) {
		return "0.0.0"
	}
	v, ok, _ := dmLoads(string(data))
	if !ok {
		return "0.0.0"
	}
	if s, isStr := dmObjVal(v, "version").(string); isStr && pyStrip(s) != "" {
		return pyStrip(s)
	}
	return "0.0.0"
}

func dmObjVal(v any, key string) any {
	x, _ := dmObjGet(v, key)
	return x
}

// dmResolveHost: TOKEN_OPTIMIZER_DASHBOARD_HOST, else TOKEN_OPTIMIZER_HOST,
// else the persisted host file, else 127.0.0.1; an unknown value is 127.0.0.1.
func dmResolveHost(hostPath string) string {
	raw, ok := os.LookupEnv("TOKEN_OPTIMIZER_DASHBOARD_HOST")
	if !ok {
		raw = os.Getenv("TOKEN_OPTIMIZER_HOST")
	}
	raw = pyStrip(raw)
	if raw == "" {
		data, err := os.ReadFile(hostPath)
		switch {
		case err == nil && dmUTF8Valid(data):
			raw = pyStrip(dmUniversalNewlines(string(data)))
		case err != nil && !os.IsNotExist(err):
			fmt.Fprintf(os.Stderr, "[Token Optimizer] Warning: could not read dashboard host file %s: %v\n", hostPath, err)
		}
	}
	switch raw {
	case "127.0.0.1", "::1", "localhost", "0.0.0.0":
		return raw
	}
	return "127.0.0.1"
}

// dmThrashCheck is _thrash_check_and_update: true to serve, false to exit 0.
func dmThrashCheck(cfg dmConfig, now func() time.Time) bool {
	tp := cfg.ThrashPath
	if _, err := os.Stat(tp); err == nil {
		content := ""
		if data, err := os.ReadFile(tp); err == nil {
			content = pyStrip(dmUniversalNewlines(string(data)))
		}
		if content == dmUninstallMark {
			return false // a real uninstall: stay dead, never mint a token
		}
		if content == "" {
			// the 3-strikes tombstone: self-heal only when stale
			age := 0.0
			if st, err := os.Stat(tp); err == nil {
				age = now().Sub(st.ModTime()).Seconds()
			}
			if age < 60 {
				return false
			}
			_ = os.Remove(tp)
		}
	}
	if _, err := os.Stat(cfg.Dashboard); err == nil {
		if _, err := os.Stat(tp); err == nil {
			_ = os.Remove(tp)
		}
		return true
	}
	count := int64(0)
	if data, err := os.ReadFile(tp); err == nil {
		txt := pyStrip(dmUniversalNewlines(string(data)))
		if txt == "" {
			txt = "0"
		}
		if v, ok := dmPyInt(txt); ok {
			count = v
		}
	}
	count++
	if os.MkdirAll(filepath.Dir(tp), 0o777) == nil {
		_ = os.WriteFile(tp, []byte(fmt.Sprint(count)+"\r\n"), 0o666)
	}
	if count >= dmThrashLimit {
		_ = os.WriteFile(tp, nil, 0o666) // tombstone: future respawns exit at once
	}
	return false
}

// dmRedirectStdio sends stdout/stderr to <log dir>/stdout.log / stderr.log when
// the process has no usable std handle (the GUI-subsystem binary the scheduled
// task starts), like the script reopens them when sys.stdout is None.
func dmRedirectStdio(logDir string) {
	open := func(name string) *os.File {
		if os.MkdirAll(logDir, 0o777) != nil {
			return nil
		}
		f, err := os.OpenFile(filepath.Join(logDir, name), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o666)
		if err != nil {
			return nil
		}
		return f
	}
	if _, err := os.Stdout.Stat(); err != nil {
		if f := open("stdout.log"); f != nil {
			os.Stdout = f
		}
	}
	if _, err := os.Stderr.Stat(); err != nil {
		if f := open("stderr.log"); f != nil {
			os.Stderr = f
		}
	}
}

// ---- listener with the worker cap ------------------------------------------------

// dmWorkerListener is _DaemonServer.process_request: at most dmMaxWorkers
// connections are handled at once; the accept loop never blocks, and an extra
// connection gets a bare 503 and is closed.
type dmWorkerListener struct {
	net.Listener
	sem chan struct{}
}

type dmWorkerConn struct {
	net.Conn
	once sync.Once
	sem  chan struct{}
}

func (c *dmWorkerConn) Close() error {
	c.once.Do(func() { <-c.sem })
	return c.Conn.Close()
}

const dmBusyResponse = "HTTP/1.1 503 Service Unavailable\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"

func (l *dmWorkerListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		select {
		case l.sem <- struct{}{}:
			return &dmWorkerConn{Conn: c, sem: l.sem}, nil
		default:
			_ = c.SetWriteDeadline(time.Now().Add(time.Second))
			_, _ = io.WriteString(c, dmBusyResponse)
			_ = c.Close()
		}
	}
}

// dmServe serves srv on ln until the listener fails.
func dmServe(ln net.Listener, srv *dmServer) error {
	hs := &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: dmRequestTimeout,
		ReadTimeout:       dmRequestTimeout,
		MaxHeaderBytes:    1 << 16,
	}
	hs.SetKeepAlivesEnabled(false) // HTTP/1.0 behaviour: one request per connection
	return hs.Serve(&dmWorkerListener{Listener: ln, sem: make(chan struct{}, dmMaxWorkers)})
}
