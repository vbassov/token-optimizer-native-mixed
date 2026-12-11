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
