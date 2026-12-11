//go:build windows

package ledger

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
)

// McFail ends an mcRun command with "[Token Optimizer] error: why" on stderr
// and exit 1, nothing on stdout.
func McFail(why string) { panic(keepwarm.McBroken{Why: why}) }
