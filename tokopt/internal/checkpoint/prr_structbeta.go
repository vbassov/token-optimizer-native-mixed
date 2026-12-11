package checkpoint

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

type PrrStructBeta struct {
	E   *platform.Env
	Ev  *quality.PtQPlannedEvent
	Cmd any // command_pattern after redaction
}
