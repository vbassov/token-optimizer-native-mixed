package settings

import (
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// SsQRedactOnce: the first redaction of the process writes the redaction
// status file (credential_patterns._custom_state), once per run.
func SsQRedactOnce(e *platform.Env) {
	if e.RedactStatus != nil {
		return
	}
	var once sync.Once
	e.RedactStatus = func() { once.Do(func() { redact.WriteRedactStatus(time.Now()) }) }
}
