//go:build windows

package main

// av_common_windows.go: the context of the advice commands (quick, coach and
// the routing / coach block writers).

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type avCtx struct {
	c  *settings.SsCtx   // paths, environment, buffered output
	db *dbcore.DbCtx     // the dashboard ports
	sc *keepwarm.McScEnv // subagent cache and usage recommendations
}

// avRun runs fn with the command context. Output is buffered and written only
// when fn returns; anything a reused port cannot judge hands off with nothing
// printed.
func avRun(args []string, fn func(x *avCtx, rest []string) int) (code int) {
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
	code = fn(&avCtx{c: c, db: d, sc: &keepwarm.McScEnv{C: c, E: e, Dk: &keepwarm.DkModCtx{E: e, Snap: e.SnapDir}}}, rest)
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), c.Out.String())
	_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stderr), c.Err.String())
	return code
}

// components is measure_components().
func (x *avCtx) components() (comps pyx.JsonObj) {
	if settings.SsStructCatch(func() {
		m := settings.NewSSStructM(x.c)
		if m == nil {
			settings.SsStructRaiseNow("Path.cwd() raised")
		}
		comps = m.Measure()
	}) {
		pyx.PtQFail("measure_components raised")
	}
	return comps
}

// subagentBlock is subagent_cache_block().
func subagentBlock(x *avCtx) pyx.JsonObj {
	st, err := ledger.McScStatus(x.sc, ledger.McScNow(), true)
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

// recommendations is the "recommend" lines of the usage-recommendations record
// and the item ids the record covers.
func recommendations(x *avCtx) (lines []string, covered map[string]bool) {
	covered = map[string]bool{}
	items, _ := pyx.PtQGet(ledger.McRecsBlock(x.sc), "items", nil).([]any)
	for _, v := range items {
		it, ok := v.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("usage recommendation item that is not a dict")
		}
		if id, ok := pyx.PtQGet(it, "id", nil).(string); ok {
			covered[id] = true
		}
		if s, ok := pyx.PtQGet(it, "state", nil).(string); ok && s == "recommend" {
			line, ok, err := ledger.McRecsItemLine(it)
			if err != nil {
				pyx.PtQFail("usage recommendation item that does not word")
			}
			if ok {
				lines = append(lines, line)
			}
		}
	}
	return lines, covered
}

// subagentAdvice is the advice line of an actionable subagent-cache verdict
// ("" when there is none).
func subagentAdvice(x *avCtx) string {
	rec, _ := pyx.PtQGet(subagentBlock(x), "recommendation", nil).(pyx.JsonObj)
	if a, _ := pyx.PtQGet(rec, "action", nil).(string); a != "enable" && a != "disable" {
		return ""
	}
	line, has := pyx.JsonObjGet(rec, "line")
	if !has {
		return "" // _scr['line']: KeyError, swallowed
	}
	return pyx.PtQStr(line)
}

// avInt is o.get(key, 0) for a value the measurement stores as an int.
func avInt(o pyx.JsonObj, key string) int64 {
	n, ok := pyx.PtQNumOf(pyx.PtQGet(o, key, int64(0)))
	if !ok || n.IsF {
		pyx.PtQFail("measured value that is not an int: " + key)
	}
	return n.I
}
