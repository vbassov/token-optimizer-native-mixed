package collect

// col_main.go: `tokopt collect [--days N] [--quiet|-q] [--rebuild] [--hook] [--user]`.
//
// Exit codes: 0 = done natively (what Python prints is on stdout, unless
// --quiet); 75 = hand-off, nothing was printed and the caller runs
// `measure.py collect` with the same arguments (every native write is
// idempotent, see col_api.go). Hand-off reasons are appended to
// <cache>/collect-handoffs-<date>.log.

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const colExitHandoff = 75

// colHookPath is quality_archive._running_under_hook for the collect command.
func colHookPath(args []string, e *store.ColEnv) bool {
	has := func(flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}
	if has("--hook") {
		return true
	}
	if v, ok := e.LookupEnv("TOKEN_OPTIMIZER_HOOK"); ok {
		switch strings.ToLower(pyx.StripSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		}
	}
	if has("--user") {
		return false
	}
	return !stdinIsTerminal()
}

// colDrainMode is sessions._collect_drain_mode.
func colDrainMode(args []string, e *store.ColEnv) string {
	if v, ok := e.LookupEnv("TOKEN_OPTIMIZER_UPGRADE_DRAIN"); ok && pyx.StripSpace(v) == "1" {
		return "full"
	}
	if colHookPath(args, e) {
		return ""
	}
	return "inline"
}

func colLogHandoff(e *store.ColEnv, msg string) {
	dir := e.CacheRoot
	if dir == "" {
		return
	}
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	f, err := os.OpenFile(filepath.Join(dir, "collect-handoffs-"+time.Now().Format("2006-01-02")+".log"),
		os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	f.WriteString(time.Now().Format("15:04:05") + " " + msg + "\n")
}

// RunCollect is the entry of `tokopt collect`.
func RunCollect(args []string) int {
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		return colExitHandoff
	}
	for i, a := range args {
		switch a {
		case "--days":
			if i+1 < len(args) {
				if n, err := strconv.Atoi(args[i+1]); err == nil {
					e.Days = n
				}
			}
		case "--quiet", "-q":
			e.Quiet = true
		case "--rebuild":
			e.Rebuild = true
		case "--worker":
			e.Worker = true
		}
	}
	e.Drain = colDrainMode(args, e)
	quality.ColTSCatchUp = true // a large transcript is counted whole, not up to one timed index pass
	if p := os.Getenv("TOKEN_OPTIMIZER_COLLECT_CPUPROFILE"); p != "" {
		if f, err := os.Create(p); err == nil && pprof.StartCPUProfile(f) == nil {
			defer func() { pprof.StopCPUProfile(); f.Close() }()
		}
	}
	// _dispatch_collect arms a 20 s deadline only on the hook path without --rebuild.
	if e.Drain == "" && !e.Rebuild && !e.Worker {
		dl := time.AfterFunc(20*time.Second, func() { os.Exit(0) })
		defer dl.Stop()
	}
	// A hand-off prints nothing (Python runs the command and prints it all), so
	// the output is held until the collect is done.
	var out bytes.Buffer
	e.Out = &out
	if colDispatchCollect(e, func(m string) { colLogHandoff(e, m) }) {
		os.Stdout.Write(out.Bytes())
		return 0
	}
	return colExitHandoff
}
