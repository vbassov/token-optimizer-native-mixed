package keepwarm

import (
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// NewColEnvLive is the environment of this process (a local Claude host).
func NewColEnvLive(now time.Time) (*store.ColEnv, bool) {
	q, ok := quality.PtQualityEnvLive(now)
	if !ok {
		return nil, false
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		return nil, false
	}
	home, ok := platform.UserHome()
	if !ok {
		return nil, false
	}
	e := &store.ColEnv{
		Env:        q,
		Home:       home,
		SnapDir:    snap,
		TrendsPath: filepath.Join(snap, "trends.db"),
		Days:       90,
		Out:        os.Stdout,
		Warn:       func(s string) { os.Stderr.WriteString(s) },
		T0:         time.Now(),
	}
	e.CacheRoot = store.ColCacheRoot(e)
	return e, true
}
