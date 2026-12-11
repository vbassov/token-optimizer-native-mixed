package keepwarm

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// AvWhyRemoteHost is the reason every command gives on a cloud or Cowork host
// (platform.PtLocalHost false): AvNoPort(AvWhyRemoteHost), which avExit prints.
const AvWhyRemoteHost = "not supported on a cloud or Cowork host"

// AvNoPort is the exit code of a case this binary does not handle.
func AvNoPort(why string) int {
	pyx.AvWhy = why
	return DmExitHandoff
}
