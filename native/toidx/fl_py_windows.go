//go:build windows

package main

// fl_py_windows.go: the steps that run in Python
// (skills/token-optimizer/scripts/flush_worker_steps.py). Steps the port
// cannot judge wait in c.pending and run, in order, before the next native
// step; the collect, the dashboard and the post-flush extension run at once.
//
// The child gets the worker's environment (plus the no-respawn marker), its
// interpreter (pythonw.exe), stdin/stderr on NUL and `--end` = the wall-clock
// end of the worker's budget, so its HookDeadline fires when the worker's
// would have. It reports one "[toidx-flush-step] STEP OUTCOME" line per step
// on stdout; a step with no line (the child died) counts as an error, which
// the worker swallows like Python does.

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const flStepTag = "[toidx-flush-step] "

// flTail keeps the last part of a child's stdout (an extension may print).
type flTail struct{ b []byte }

func (w *flTail) Write(p []byte) (int, error) {
	w.b = append(w.b, p...)
	if len(w.b) > 1<<17 {
		w.b = append(w.b[:0:0], w.b[len(w.b)-1<<16:]...)
	}
	return len(p), nil
}

// queue defers a Python step until the next native step or the end.
func (c *flCtx) queue(step string) {
	flLog("python step " + step)
	c.pending = append(c.pending, step)
}

// flush runs the pending Python steps; true when one hit the time budget.
func (c *flCtx) flush() bool {
	if len(c.pending) == 0 {
		return false
	}
	steps := c.pending
	c.pending = nil
	res := c.py(steps, true)
	for _, s := range steps {
		if res[s] == "timeout" {
			return true
		}
	}
	return false
}

// py runs flush_worker_steps.py STEPS and returns each step's outcome
// (callers flush the pending steps first). budget: pass --end (the steps run
// inside the budget). optsEnv: [extra options before the steps], [KEY, VALUE
// pairs added to the environment].
func (c *flCtx) py(steps []string, budget bool, optsEnv ...[]string) map[string]string {
	var opts, extraEnv []string
	if len(optsEnv) > 0 {
		opts = optsEnv[0]
	}
	if len(optsEnv) > 1 {
		extraEnv = optsEnv[1]
	}
	if c.python == "" {
		// No interpreter: every step is an error, which the worker swallows.
		flLog("python steps " + strings.Join(steps, ",") + ": no interpreter, skipped")
		res := map[string]string{}
		for _, s := range steps {
			res[s] = "error"
		}
		return res
	}
	argv := []string{c.python, c.script}
	if budget && !c.end.IsZero() {
		argv = append(argv, "--end", strconv.FormatFloat(float64(c.end.UnixNano())/1e9, 'f', 6, 64))
	}
	argv = append(argv, opts...)
	argv = append(argv, steps...)
	argv = append(argv, "--")
	argv = append(argv, c.args...)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = flChildEnv(extraEnv...)
	out := &flTail{}
	cmd.Stdout = out
	cmd.WaitDelay = time.Second // a grandchild that inherited stdout must not hold the worker
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: ptQCreateNoWindow}
	if err := cmd.Run(); err != nil && len(out.b) == 0 {
		flLog("python steps " + strings.Join(steps, ",") + ": " + err.Error())
	}
	if budget {
		c.checkBudget()
	}
	res := map[string]string{}
	for _, line := range strings.Split(string(out.b), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, flStepTag) {
			continue
		}
		f := strings.Fields(line[len(flStepTag):])
		if len(f) == 2 {
			res[f[0]] = f[1]
		}
	}
	for _, s := range steps {
		if _, ok := res[s]; !ok {
			res[s] = "error"
		}
	}
	return res
}

// pyNow runs one step at once, after the pending ones; true on a timeout.
func (c *flCtx) pyNow(step string, opts []string, extraEnv []string) (outcome string, timedOut bool) {
	if c.flush() {
		return "timeout", true
	}
	flLog("python step " + step)
	res := c.py([]string{step}, true, opts, extraEnv)
	return res[step], res[step] == "timeout"
}

// checkBudget: a child that ran into the end of the budget was ended by its
// own HookDeadline; this process ends the same moment (its own timer may be
// a few milliseconds behind). Nothing more of the flush runs, as in Python.
func (c *flCtx) checkBudget() {
	if !c.end.IsZero() && !time.Now().Before(c.end.Add(-50*time.Millisecond)) {
		os.Exit(0)
	}
}
