package hookmisc

// pc_run.go: the compaction hooks of hooks/hooks.json in Go. One dispatcher
// (RunCompact, registered in report.NativeHookFor) answers four commands, each a
// separate hook process:
//
//	PreCompact   measure.py dynamic-compact-instructions --quiet   (pc_dynamic.go)
//	PreCompact   measure.py compact-capture --trigger auto --quiet (pc_capture.go)
//	StopFailure  measure.py compact-capture --trigger stop-failure --quiet
//	PreCompact   read_cache.py --clear --quiet                     (pc_clear.go)
//	CwdChanged   read_cache.py --clear --quiet
//	PostCompact  measure.py quality-cache --force --quiet          (pc_post.go)
//
// Same two phases as the other native hooks: the plan reads the payload, the
// environment and the files and decides whether it can answer; it writes
// nothing. Only then does the run phase write and print. Whatever the plan is
// not certain of is skipped, and the reason ("<command>:<why>") is appended to
// compact-handoffs-<day>.log next to the other hand-off logs.

import (
	"io"
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// pcNativeLabel is what TOKOPT_HOOK_TRACE records for an answer given natively.
const pcNativeLabel = "compact-native"

const (
	pcMeasureRel   = "skills/token-optimizer/scripts/measure.py"
	pcReadCacheRel = "skills/token-optimizer/scripts/read_cache.py"

	PcMeasureStdinCap = 65536     // measure._read_stdin_hook_input's default
	pcWideStdinCap    = 1_000_000 // hook_io / quality-cache: read(1_000_000)
)

// pcKindOf names the command: "capture" (PreCompact), "failure" (StopFailure),
// "dynamic", "post", "clear" or "" for anything this file does not answer.
func pcKindOf(scriptRel string, args []string) string {
	switch scriptRel {
	case pcMeasureRel:
		switch {
		case len(args) == 4 && args[0] == "compact-capture" && args[1] == "--trigger" &&
			(args[2] == "auto" || args[2] == "stop-failure") && args[3] == "--quiet":
			if args[2] == "stop-failure" {
				return "failure"
			}
			return "capture"
		case len(args) == 2 && args[0] == "dynamic-compact-instructions" && args[1] == "--quiet":
			return "dynamic"
		case len(args) == 3 && args[0] == "quality-cache" && args[1] == "--force" && args[2] == "--quiet":
			return "post"
		}
	case pcReadCacheRel:
		if len(args) == 2 && args[0] == "--clear" && args[1] == "--quiet" {
			return "clear"
		}
	}
	return ""
}

func PcEligible(scriptRel string, args []string) bool { return pcKindOf(scriptRel, args) != "" }

// pcKindOfArgs is pcKindOf for a caller that already passed PcEligible (the
// script is told apart by its first argument).
func pcKindOfArgs(args []string) string {
	if len(args) > 0 && args[0] == "--clear" {
		return pcKindOf(pcReadCacheRel, args)
	}
	return pcKindOf(pcMeasureRel, args)
}

func pcStdinCap(kind string) int {
	if kind == "capture" || kind == "failure" || kind == "dynamic" {
		return PcMeasureStdinCap
	}
	return pcWideStdinCap
}

// RunCompact is the hook for the commands above.
func RunCompact(plan settings.HookPlan, args []string) int {
	now := time.Now()
	kind := pcKindOfArgs(args)
	if kind == "" {
		return codemap.RgSkip("compact", "unknown_args", now)
	}
	in := platform.RgNativeStdin(pcStdinCap(kind))
	if in == nil {
		return codemap.RgSkip("compact", kind+":no_stdin", now)
	}
	platform.PtWhy = ""
	if !in.Eof {
		return codemap.RgSkip("compact", kind+":stdin", now)
	}
	if pcNativeTo(kind, in.Buf, now, platform.PtTextStdout(os.Stdout), os.Stderr) {
		platform.HookTrace(pcNativeLabel)
		return 0
	}
	return codemap.RgSkip("compact", kind+":"+platform.PtHandOffReason("plan"), now)
}

// pcNativeTo answers one payload (true) or skips it (false, nothing written).
func pcNativeTo(kind string, data []byte, now time.Time, stdout, stderr io.Writer) bool {
	in, ok := platform.PtParsePayload(data)
	if !ok {
		platform.PtHandOff("payload")
		return false
	}
	return platform.RgSafe(func() bool {
		done, err := platform.SkipValue(func() bool { return pcNativeKind(kind, in, now, stdout, stderr) })
		if err != nil {
			platform.PtHandOff(kind + "_" + quality.PtQWhyCode(platform.SkipWhy(err)))
			return false
		}
		return done
	})
}

func pcNativeKind(kind string, in map[string]any, now time.Time, stdout, stderr io.Writer) bool {
	switch kind {
	case "clear":
		return pcClearNativeTo(in, stdout, stderr)
	case "post":
		return checkpoint.PcPostNativeTo(in, now, stdout, stderr)
	case "dynamic":
		return checkpoint.PcDynamicNativeTo(in, now, stdout, stderr)
	case "capture":
		return checkpoint.PcCaptureNativeTo(in, "auto", now, stderr)
	case "failure":
		return checkpoint.PcCaptureNativeTo(in, "stop-failure", now, stderr)
	}
	platform.PtHandOff("unknown_kind")
	return false
}
