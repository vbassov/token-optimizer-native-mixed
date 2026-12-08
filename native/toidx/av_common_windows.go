//go:build windows

package main

// av_common_windows.go: the context of the advice commands (quick, coach and
// the routing / coach block writers).

import (
	"fmt"
	"io"
	"os"
	"time"
)

type avCtx struct {
	c  *ssCtx   // paths, environment, buffered output
	db *dbCtx   // the dashboard ports
	sc *mcScEnv // subagent cache and usage recommendations
}

// avRun runs fn with the command context. Output is buffered and written only
// when fn returns; anything a reused port cannot judge hands off with nothing
// printed.
func avRun(args []string, fn func(x *avCtx, rest []string) int) (code int) {
	defer func() {
		switch r := recover().(type) {
		case nil:
		case ptQUnsure, colHandoff: // they recorded their reason
			code = dmExitHandoff
		default:
			code = avNoPort(fmt.Sprint("internal error: ", r))
		}
	}()
	if !ptLocalHost() {
		return avNoPort("a Cowork or remote host")
	}
	root, python, rest := dmCLIFlags(args)
	c, ok := dmCLIContext(root, python)
	if !ok {
		return avNoPort("the plugin folder or data folder was not found")
	}
	e, ok := newColEnvLive(c.now)
	if !ok {
		return avNoPort("the data folder was not found")
	}
	e.Warn = func(s string) { c.Warn(s) }
	e.Out = nil
	d, err := dbNewCtx(time.Now)
	if err != nil {
		return avNoPort(err.Error())
	}
	defer d.close()
	if d.PluginRoot == "" {
		d.PluginRoot = c.plan.root
	}
	d.Warn = func(s string) { c.Warn(s + "\n") }
	ptPluginRoot = d.PluginRoot // the reused ports read prices.json from it
	code = fn(&avCtx{c: c, db: d, sc: &mcScEnv{c: c, e: e, dk: &dkModCtx{e: e, snap: e.SnapDir}}}, rest)
	_, _ = io.WriteString(ptTextStdout(os.Stdout), c.out.String())
	_, _ = io.WriteString(ptTextStdout(os.Stderr), c.err.String())
	return code
}

// components is measure_components().
func (x *avCtx) components() (comps pyObj) {
	if ssStructCatch(func() {
		m := newSSStructM(x.c)
		if m == nil {
			ssStructRaiseNow("Path.cwd() raised")
		}
		comps = m.measure()
	}) {
		ptQFail("measure_components raised")
	}
	return comps
}

// subagentBlock is subagent_cache_block().
func (x *avCtx) subagentBlock() pyObj {
	var st pyObj
	class := func() (class string) {
		defer func() {
			if r := recover(); r != nil {
				exc, is := r.(mcScExc)
				if !is {
					panic(r)
				}
				class = exc.class
			}
		}()
		st = mcScStatus(x.sc, mcScNow(), true)
		return ""
	}()
	if class != "" {
		return pyObj{{"state", "unknown"}, {"set_by", nil}, {"payoff", nil}, {"recommendation", nil},
			{"hint", nil}, {"reason", "status unavailable: " + class}}
	}
	for _, kv := range []pyKV{{"estimate", true}, {"recommendation", nil}, {"hint", nil}} {
		if _, has := pyObjGet(st, kv.k); !has {
			st = append(st, kv)
		}
	}
	return st
}

// recommendations is the "recommend" lines of the usage-recommendations record
// and the item ids the record covers.
func (x *avCtx) recommendations() (lines []string, covered map[string]bool) {
	covered = map[string]bool{}
	items, _ := ptQGet(mcRecsBlock(x.sc), "items", nil).([]any)
	for _, v := range items {
		it, ok := v.(pyObj)
		if !ok {
			ptQFail("usage recommendation item that is not a dict")
		}
		if id, ok := ptQGet(it, "id", nil).(string); ok {
			covered[id] = true
		}
		if s, ok := ptQGet(it, "state", nil).(string); ok && s == "recommend" {
			if line, ok := mcRecsItemLine(it); ok {
				lines = append(lines, line)
			}
		}
	}
	return lines, covered
}

// subagentAdvice is the advice line of an actionable subagent-cache verdict
// ("" when there is none).
func (x *avCtx) subagentAdvice() string {
	rec, _ := ptQGet(x.subagentBlock(), "recommendation", nil).(pyObj)
	if a, _ := ptQGet(rec, "action", nil).(string); a != "enable" && a != "disable" {
		return ""
	}
	line, has := pyObjGet(rec, "line")
	if !has {
		return "" // _scr['line']: KeyError, swallowed
	}
	return ptQStr(line)
}

// avInt is o.get(key, 0) for a value the measurement stores as an int.
func avInt(o pyObj, key string) int64 {
	n, ok := ptQNumOf(ptQGet(o, key, int64(0)))
	if !ok || n.isF {
		ptQFail("measured value that is not an int: " + key)
	}
	return n.i
}
