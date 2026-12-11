package advice

// av_handoff.go: what every `measure.py` command shares about exit 75 (the
// line that says why) and the global --context-size flag of cli.main.

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// AvExit ends a command. Exit 75 comes with one line on stderr; the caller
// still decides what to do with the code.
func AvExit(command string, code int) {
	if code == keepwarm.DmExitHandoff && command != "hook" {
		why := pyx.AvWhy
		if why == "" {
			why = "input or state this version does not support"
		}
		_, _ = fmt.Fprintf(os.Stderr, "tokopt %s: cannot handle this (%s)\n", command, strings.ReplaceAll(why, "\n", " "))
	}
	transcript.CloseComputeCache()
	os.Exit(code)
}

// AvGlobalArgs takes --context-size N out of argv, wherever it stands, as
// cli.main does for every measure.py command. The other scripts keep theirs.
func AvGlobalArgs(argv []string) []string {
	out := argv[:1:1]
	var size int64
	for i := 1; i < len(argv); i++ {
		if argv[i] != "--context-size" || i+1 >= len(argv) {
			out = append(out, argv[i])
			continue
		}
		i++
		v, valid, sure := pyx.IntStr(argv[i])
		switch {
		case !sure:
			pyx.AvWhy = "a --context-size value int() may read differently"
			AvExit("--context-size", keepwarm.DmExitHandoff)
		case !valid:
			_, _ = io.WriteString(checkpoint.PtTextStdout(os.Stdout), "[Error] Invalid --context-size value: "+argv[i]+"\n")
			os.Exit(1)
		}
		size = v
	}
	if len(out) > 1 {
		switch out[1] {
		case "hook", "codemap", "pull-checkpoint", "fleet", "source-digest":
			return argv
		}
	}
	quality.AvCLIContextSize = size
	return out
}
