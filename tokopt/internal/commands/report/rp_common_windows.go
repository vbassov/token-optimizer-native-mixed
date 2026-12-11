//go:build windows

package report

// rp_common_windows.go: what the report commands share (measure.py report,
// snapshot, compare, savings, trends, compression-stats, cache-report,
// session-cost, keepwarm-report / -quota-value / -forecast / -backfill /
// -arm; dispatch in _measure/cli.py main()).
//
// Every command buffers its stdout and stderr and writes them only when it
// finishes: a pyx.PtQFail (or any other panic) before that is exit 75 with nothing
// printed. A command that writes a file does it last, after its text is built.

import (
	"io"
	"os"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const rpHandoff = 75

// rpCur is the output of the running command (the reused units' warnings
// go into it, so they are dropped with the rest on a hand-off).
var rpCur = &rpOut{}

// rpOut collects what print() and print(..., file=sys.stderr) would write.
type rpOut struct{ out, err strings.Builder }

// P is print(s).
func (o *rpOut) P(s string) { o.out.WriteString(s + "\n") }

// E is print(s, file=sys.stderr).
func (o *rpOut) E(s string) { o.err.WriteString(s + "\n") }

// rpRun runs a report command: fn returns the exit code. A panic inside it
// hands off with nothing printed; otherwise the buffered text is written.
func rpRun(fn func(o *rpOut) int) int {
	o := &rpOut{}
	rpCur = o
	code, ok := rpTry(func() int { return fn(o) })
	if !ok {
		return rpHandoff
	}
	if o.err.Len() > 0 {
		_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), o.err.String())
	}
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), o.out.String())
	return code
}

func rpTry(fn func() int) (code int, ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	return fn(), true
}

// rpGlobalArgs is the global --context-size N filter of cli.main. A value that
// int() rejects prints the error and exits 1 (exit >= 0). The value itself is
// kept by advice.AvGlobalArgs, which main runs first.
func rpGlobalArgs(args []string) (filtered []string, exit int) {
	for i := 0; i < len(args); {
		if args[i] == "--context-size" && i+1 < len(args) {
			if _, ok := cmdmisc.ExPyInt(args[i+1]); !ok {
				_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), "[Error] Invalid --context-size value: "+args[i+1]+"\n")
				return nil, 1
			}
			i += 2
			continue
		}
		filtered = append(filtered, args[i])
		i++
	}
	return filtered, -1
}

// rpMain is the common start of a report command: the global flags, the
// plugin root (prices, measure.py path for hints) and the panic guard.
func rpMain(args []string, fn func(o *rpOut, args []string) int) (code int) {
	defer func() {
		if r := recover(); r != nil {
			code = rpHandoff
		}
	}()
	args, exit := rpGlobalArgs(args)
	if exit >= 0 {
		return exit
	}
	return rpRun(func(o *rpOut) int { return fn(o, args) })
}

// rpQEnv is the quality environment of this process (nil on a remote host).
func rpQEnv() *platform.Env {
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		pyx.PtQFail("remote host or unresolvable claude dir")
	}
	return e
}

// rpDbCtx is the dashboard context the reused units read (paths, clock, trends.db).
func rpDbCtx() *dbcore.DbCtx {
	c, err := dbcore.DbNewCtx(time.Now)
	if err != nil {
		pyx.PtQFail(err.Error())
	}
	if c.PluginRoot == "" {
		c.PluginRoot = platform.PtPluginRoot
	}
	if c.PluginRoot == "" {
		pyx.PtQFail("plugin root unknown")
	}
	platform.PtPluginRoot = c.PluginRoot
	o := rpCur
	c.Warn = func(s string) { o.E(s) }
	return c
}

// rpSSCtx is the SessionStart context the reused measurement code reads.
func rpSSCtx() *settings.SsCtx {
	e := rpQEnv()
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		pyx.PtQFail("snapshot dir")
	}
	if platform.PtPluginRoot == "" {
		pyx.PtQFail("plugin root unknown") // _is_plugin_installed resolves measure.__file__
	}
	return &settings.SsCtx{In: map[string]any{}, Now: time.Now(), Plan: settings.HookPlan{Root: platform.PtPluginRoot},
		Home: e.ClaudeDir, Snap: snap, Env: e}
}

// rpForwardSS hands what the reused code wrote to its stdout / stderr on.
func rpForwardSS(o *rpOut, sc *settings.SsCtx) {
	if sc.Out.Len() > 0 {
		pyx.PtQFail("measurement printed to stdout")
	}
	o.err.WriteString(sc.Err.String())
	sc.Err.Reset()
}
