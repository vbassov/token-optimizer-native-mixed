//go:build windows

package cmdmisc

// av_common_windows.go: the context of the advice commands (quick, coach and
// the routing / coach block writers).

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// AvRun runs fn with the command context. Output is buffered and written only
// when fn returns; anything a reused port cannot judge hands off with nothing
// printed.
func AvRun(args []string, fn func(x *analytics.AvCtx, rest []string) int) (code int) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case pyx.PtQUnsure, store.ColHandoff: // they recorded their reason
			code = keepwarm.DmExitHandoff
		default:
			code = keepwarm.AvNoPort(fmt.Sprint("internal error: ", r))
		}
	}()
	if !platform.PtLocalHost() {
		return keepwarm.AvNoPort(keepwarm.AvWhyRemoteHost)
	}
	root, rest := keepwarm.DmCLIFlags(args)
	c, ok := keepwarm.DmCLIContext(root)
	if !ok {
		return keepwarm.AvNoPort("the plugin folder or data folder was not found")
	}
	e, ok := keepwarm.NewColEnvLive(c.Now)
	if !ok {
		return keepwarm.AvNoPort("the data folder was not found")
	}
	e.Warn = func(s string) { c.Warn(s) }
	e.Out = nil
	d, err := dbcore.DbNewCtx(time.Now)
	if err != nil {
		return keepwarm.AvNoPort(err.Error())
	}
	defer d.Close()
	if d.PluginRoot == "" {
		d.PluginRoot = c.Plan.Root
	}
	d.Warn = func(s string) { c.Warn(s + "\n") }
	platform.PtPluginRoot = d.PluginRoot // the reused ports read prices.json from it
	code = fn(&analytics.AvCtx{C: c, Db: d, Sc: &keepwarm.McScEnv{C: c, E: e, Dk: &keepwarm.DkModCtx{E: e, Snap: e.SnapDir}}}, rest)
	_, _ = io.WriteString(platform.PtTextStdout(os.Stdout), c.Out.String())
	_, _ = io.WriteString(platform.PtTextStdout(os.Stderr), c.Err.String())
	return code
}

// SubagentBlock is subagent_cache_block().
func SubagentBlock(x *analytics.AvCtx) pyx.JsonObj {
	st, err := ledger.McScStatus(x.Sc, ledger.McScNow(), true)
	if err != nil {
		return pyx.JsonObj{{K: "state", V: "unknown"}, {K: "set_by", V: nil}, {K: "payoff", V: nil}, {K: "recommendation", V: nil},
			{K: "hint", V: nil}, {K: "reason", V: "status unavailable: " + err.Error()}}
	}
	for _, kv := range []pyx.JsonKV{{K: "estimate", V: true}, {K: "recommendation", V: nil}, {K: "hint", V: nil}} {
		if _, has := pyx.JsonObjGet(st, kv.K); !has {
			st = append(st, kv)
		}
	}
	return st
}

// AvInt is o.get(key, 0) for a value the measurement stores as an int.
func AvInt(o pyx.JsonObj, key string) int64 {
	n, ok := pyx.PtQNumOf(pyx.PtQGet(o, key, int64(0)))
	if !ok || n.IsF {
		pyx.PtQFail("measured value that is not an int: " + key)
	}
	return n.I
}
