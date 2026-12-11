//go:build windows

package settings

import (
	"strings"
)

// McHint is _hint(text): the command line spelled for this install.
func McHint(c *SsCtx, s string) string {
	return strings.ReplaceAll(s, "python3 measure.py", PtShellPath(RpBinPath(c.Plan.Root)))
}
