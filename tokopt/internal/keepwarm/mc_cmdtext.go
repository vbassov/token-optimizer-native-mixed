package keepwarm

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
)

// McCmdText is a literal command line that a message names. While measure.py
// ships, the text stays Python's; once it is gone the tokopt binary takes its
// place. settings.McHint covers the lines Python itself resolves.
func McCmdText(root, s string) string {
	if !dbcore.RpScriptGone(root, "measure.py") {
		return s
	}
	bin := settings.PtShellPath(settings.RpBinPath(root))
	// At one position the first pattern that matches wins: longest first.
	return strings.NewReplacer("python3 $MEASURE_PY", bin, "python3 measure.py", bin, "measure.py", bin,
		"python3 fleet.py", bin+" fleet", "fleet.py", bin+" fleet",
		"pull_checkpoint.py", bin+" pull-checkpoint").Replace(s)
}
