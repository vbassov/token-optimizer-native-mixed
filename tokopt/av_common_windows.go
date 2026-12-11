//go:build windows

package main

// av_common_windows.go: the context of the advice commands (quick, coach and
// the routing / coach block writers).

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type avCtx struct {
	c  *ssCtx        // paths, environment, buffered output
	db *dbcore.DbCtx // the dashboard ports
	sc *mcScEnv      // subagent cache and usage recommendations
}

// avRun runs fn with the command context. Output is buffered and written only
// when fn returns; anything a reused port cannot judge hands off with nothing
// printed.
func avRun(args []string, fn func(x *avCtx, rest []string) int) (code int) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case pyx.PtQUnsure, store.ColHandoff: // they recorded their reason
			code = dmExitHandoff
		default:
			code = avNoPort(fmt.Sprint("internal error: ", r))
		}
	}()
	if !platform.PtLocalHost() {
		return avNoPort(avWhyRemoteHost)
	}
	root, rest := dmCLIFlags(args)
	c, ok := dmCLIContext(root)
	if !ok {
		return avNoPort("the plugin folder or data folder was not found")
	}
	e, ok := newColEnvLive(c.now)
	if !ok {
		return avNoPort("the data folder was not found")
	}
	e.Warn = func(s string) { c.Warn(s) }
	e.Out = nil
	d, err := dbcore.DbNewCtx(time.Now)
	if err != nil {
		return avNoPort(err.Error())
	}
	defer d.Close()
	if d.PluginRoot == "" {
		d.PluginRoot = c.plan.root
	}
	d.Warn = func(s string) { c.Warn(s + "\n") }
	platform.PtPluginRoot = d.PluginRoot // the reused ports read prices.json from it
	code = fn(&avCtx{c: c, db: d, sc: &mcScEnv{c: c, e: e, dk: &dkModCtx{e: e, snap: e.SnapDir}}}, rest)
	_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
	_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
	return code
}

// components is measure_components().
func (x *avCtx) components() (comps pyx.JsonObj) {
	if ssStructCatch(func() {
		m := newSSStructM(x.c)
		if m == nil {
			ssStructRaiseNow("Path.cwd() raised")
		}
		comps = m.measure()
	}) {
		pyx.PtQFail("measure_components raised")
	}
	return comps
}

// subagentBlock is subagent_cache_block().
func subagentBlock(x *avCtx) pyx.JsonObj {
	st, err := mcScStatus(x.sc, mcScNow(), true)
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
	items, _ := pyx.PtQGet(mcRecsBlock(x.sc), "items", nil).([]any)
	for _, v := range items {
		it, ok := v.(pyx.JsonObj)
		if !ok {
			pyx.PtQFail("usage recommendation item that is not a dict")
		}
		if id, ok := pyx.PtQGet(it, "id", nil).(string); ok {
			covered[id] = true
		}
		if s, ok := pyx.PtQGet(it, "state", nil).(string); ok && s == "recommend" {
			line, ok, err := mcRecsItemLine(it)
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
