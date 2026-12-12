package dashboard

// dm_serve.go: `tokopt serve`, the Go replacement of the scheduled task's
// `pythonw dashboard-server.py` (daemon._generate_daemon_script). Start-up order
// is the script's: cap and reopen the logs, thrash/uninstall tombstone check,
// bind address (env, host file, 127.0.0.1), bind, serve. Every failure that the
// script answers with sys.exit(0) exits 0 here too, so a service manager's
// "restart on unsuccessful exit" never hot-loops.
//
//	tokopt serve [--snapshot-dir DIR] [--port N] [--dashboard FILE] [--token-path FILE]
//	             [--host-path FILE] [--thrash-path FILE] [--log-dir DIR]
//	             [--plugin-root DIR] [--version V]
//
// Every path defaults to the one derived from the snapshot dir.

import (
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

const (
	dmMaxWorkers     = 12
	dmRequestTimeout = 10 * time.Second
	dmThrashLimit    = 3
	dmUninstallMark  = "uninstalled"
)

// RunServe is the `serve` subcommand. It returns only when the server stops.
func RunServe(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	snap := fs.String("snapshot-dir", "", "snapshot dir (default: resolved from the environment)")
	port := fs.Int("port", dmDefaultPort, "port")
	dashboard := fs.String("dashboard", "", "dashboard.html path")
	tokenPath := fs.String("token-path", "", "daemon-token path")
	hostPath := fs.String("host-path", "", "dashboard-host path")
	thrashPath := fs.String("thrash-path", "", ".daemon-thrash path")
	logDir := fs.String("log-dir", "", "log directory")
	pluginRoot := fs.String("plugin-root", "", "plugin root (default: the one this binary is in)")
	version := fs.String("version", "", "version reported by /api/health (default: the plugin.json of --plugin-root)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	quality.DisableParseMemo() // a long-running process: no transcript parse is kept
	cfg, err := dmBuildConfig(*snap, *port, *dashboard, *tokenPath, *hostPath, *thrashPath, *logDir, *pluginRoot, *version)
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
		fmt.Fprintln(os.Stderr, "  Dashboard viewable from LAN. Changes work only on this machine, at localhost.")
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

func dmBuildConfig(snap string, port int, dashboard, tokenPath, hostPath, thrashPath, logDir, pluginRoot, version string) (dmConfig, error) {
	if snap == "" {
		d, ok := platform.SnapshotDir()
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
		Dashboard:  pick(dashboard, "dashboard.html"),
		TokenPath:  pick(tokenPath, "daemon-token"),
		HostPath:   pick(hostPath, "dashboard-host"),
		ThrashPath: pick(thrashPath, ".daemon-thrash"),
		LogDir:     pick(logDir, "logs"),
		Port:       port,
		Version:    version,
	}
	if cfg.Version == "" {
		if pluginRoot == "" {
			pluginRoot = platform.ExFindPluginRoot()
		}
		cfg.Version = dmPluginVersion(pluginRoot)
	}
	return cfg, nil
}

// dmPluginVersion is _read_plugin_version(): <plugin root>/.claude-plugin/
// plugin.json "version", else "0.0.0".
func dmPluginVersion(root string) string {
	if root == "" {
		return "0.0.0"
	}
	data, err := os.ReadFile(filepath.Join(root, ".claude-plugin", "plugin.json"))
	if err != nil || !dmUTF8Valid(data) {
		return "0.0.0"
	}
	v, ok, _ := dmLoads(string(data))
	if !ok {
		return "0.0.0"
	}
	if s, isStr := dmObjVal(v, "version").(string); isStr && pyx.StripSpace(s) != "" {
		return pyx.StripSpace(s)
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
	raw = pyx.StripSpace(raw)
	if raw == "" {
		data, err := os.ReadFile(hostPath)
		switch {
		case err == nil && dmUTF8Valid(data):
			raw = pyx.StripSpace(dmUniversalNewlines(string(data)))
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
			content = pyx.StripSpace(dmUniversalNewlines(string(data)))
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
		txt := pyx.StripSpace(dmUniversalNewlines(string(data)))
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
