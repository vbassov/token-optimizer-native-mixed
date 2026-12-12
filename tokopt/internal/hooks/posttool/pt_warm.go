package posttool

// pt_warm.go: compile the regexp sets a PostToolUse plan is going to need in
// parallel. Every set is behind its own sync.Once and is independent of the
// others (a set that uses another calls that set's Once), so the plan's own
// calls simply wait for the set they need and get exactly what a sequential
// compile would have produced.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

func ptWarmRegexps(in map[string]any) {
	tool, _ := in["tool_name"].(string)
	var sets []func()
	add := func(fs ...func()) { sets = append(sets, fs...) }
	redaction := func() { _, _ = redact.EngineGet() }
	switch {
	case strings.Contains(tool, "Bash"):
		add(redaction, func() { ptThrashRegex() }, func() { ptExitRegex() }, func() { IntelRegex() })
		resp, _ := in["tool_response"].(map[string]any)
		if out, _ := resp["stdout"].(string); len(out) >= 100 {
			add(func() { ptGateRegex() }, func() { ptRewriteRegex() }, func() { ptErrGateRegex() }, func() { VisRegex() },
				func() { ptCoreRegex() }, func() { ptGitRegex() }, func() { EmitGateRegex() }, func() { ptRunnerRegex() },
				func() { ptSearchRegex() }, func() { ptFindRegex() }, func() { ptMiscRegex() }, func() { ptBuildRegex() },
				func() { ptExtraRegex() })
		}
	case tool == "Grep" || tool == "Glob":
		add(redaction, func() { IntelRegex() }, func() { VisRegex() }, func() { EmitGateRegex() }, func() { ptBuiltinRegex() })
	}
	for _, f := range sets {
		// A panic off the main goroutine would end the process with exit code
		// 2, which hooks.json's exec form passes to Claude Code unmasked. The
		// set's sync.Once counts as done; the plan's own call then fails on
		// the main goroutine, whose recover keeps the hook at exit 0.
		go func() {
			defer func() { _ = recover() }()
			f()
		}()
	}
}
