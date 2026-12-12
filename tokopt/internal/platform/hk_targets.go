package platform

// hk_targets.go: the targets hooks/hooks.json passes to `tokopt hook --root
// <root> <target> [args]`.
//
// A target used to be the path of the upstream Python script the hook
// replaced (hooks/sessionstart_runner.py, ...). hooks.json now names a plain
// verb; the front door turns it into that path, which stays the dispatch key
// of the handlers, their hand-off logs and the settings.json passes that
// recognise our own hook lines. The old path is still accepted as a target, so
// a hook line an older release left in a user's settings.json keeps working
// as it is: nothing there needs rewriting.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// HookTargets maps each hooks.json verb to its dispatch key.
var HookTargets = map[string]string{
	"session-start":      "hooks/sessionstart_runner.py",
	"user-prompt-submit": "hooks/userpromptsubmit_runner.py",
	"post-tool-use":      "hooks/posttooluse_runner.py",
	"stop":               "hooks/stop_runner.py",
	"measure":            "skills/token-optimizer/scripts/measure.py",
	"read-cache":         "skills/token-optimizer/scripts/read_cache.py",
	"refetch-guard":      "skills/token-optimizer/scripts/refetch_guard.py",
	"codemap-hint":       "skills/token-optimizer/scripts/codemap_hint.py",
}

// HookTargetKey is the dispatch key of a target: the script path for a verb,
// anything else unchanged (a legacy path, or a target nothing serves).
func HookTargetKey(target string) string {
	if key, ok := HookTargets[target]; ok {
		return key
	}
	return target
}

// HookDoorTargetRe finds the target of a front-door command line: what follows
// `hook --root <root>` up to a space, a quote, ";" or the end.
var HookDoorTargetRe = pyx.LazyRe(`(\bhook --root (?:"[^"]*"|\S+) +)([A-Za-z0-9_./-]+)([\s"';]|$)`)

// HookCmdLegacy is cmd with a verb target spelled as its script path, so the
// code that recognises our hook lines by those paths reads a current
// hooks.json line and an old settings.json copy alike.
func HookCmdLegacy(cmd string) string {
	if !strings.Contains(cmd, "hook --root ") {
		return cmd
	}
	return HookDoorTargetRe().ReplaceAllStringFunc(cmd, func(m string) string {
		g := HookDoorTargetRe().FindStringSubmatch(m)
		return g[1] + HookTargetKey(g[2]) + g[3]
	})
}

// HookExecLine is the command line an exec-form hook entry spells: "command"
// (a str) and its "args" (a list of strs) joined as a shell line would quote
// them, so `"<root>/tokopt/bin/tokopt.exe" hook --root "<root>" <verb>` reads
// the same whether hooks.json runs it through a shell or directly. ok=false
// for a shell-form entry (no "args") or an odd shape. The line is for the code
// that recognises hook lines; it is never run.
func HookExecLine(h pyx.Dict) (string, bool) {
	av, has := pyx.DictGet(h, "args")
	if !has {
		return "", false
	}
	cmd, ok := pyx.DictGetOr(h, "command", nil).(string)
	args, isList := av.([]any)
	if !ok || !isList {
		return "", false
	}
	var b strings.Builder
	b.WriteString(hookShellWord(cmd))
	for _, a := range args {
		s, ok := a.(string)
		if !ok {
			return "", false
		}
		b.WriteByte(' ')
		b.WriteString(hookShellWord(s))
	}
	return b.String(), true
}

// HookCommand is pyx.DictGetOr(h, "command", def) for the code that recognises
// hook lines: an exec-form entry reads as its HookExecLine.
func HookCommand(h pyx.Dict, def any) any {
	if line, ok := HookExecLine(h); ok {
		return line
	}
	return pyx.DictGetOr(h, "command", def)
}

// hookShellWord is s as one shell word: bare when it holds only characters no
// shell treats specially, else in double quotes.
func hookShellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_./:=+,@%-") == "" {
		return s
	}
	s = strings.ReplaceAll(s, `"`, `\"`)
	if strings.HasSuffix(s, `\`) {
		s += `\`
	}
	return `"` + s + `"`
}

// HookCmdVerb is the inverse of HookCmdLegacy: cmd with a script-path target
// spelled as its verb (the hooks.json line of this release).
func HookCmdVerb(cmd string) string {
	if !strings.Contains(cmd, "hook --root ") {
		return cmd
	}
	return HookDoorTargetRe().ReplaceAllStringFunc(cmd, func(m string) string {
		g := HookDoorTargetRe().FindStringSubmatch(m)
		for verb, key := range HookTargets {
			if key == g[2] {
				return g[1] + verb + g[3]
			}
		}
		return m
	})
}
