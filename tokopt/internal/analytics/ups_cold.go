package analytics

import (
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var UpsSessionIDRe = pyx.LazyRe(`^[A-Za-z0-9_-]+$`)

// UpsPyOr is `a or b or c`: the first truthy value, else the last.
func UpsPyOr(vals ...any) any {
	var last any
	for _, v := range vals {
		last = v
		if pyx.PyTruthy(v) {
			return v
		}
	}
	return last
}

// PtColdMarkersLease is cold_guard._marker_lock(directory): the lock around
// the cold-guard markers' prune, publish and resolve. Every user takes over a
// released lease (reclaim_released), so its reuse window never holds anyone
// back: a critical section only. The OS lock .markers.lease.lock comes first,
// the lease file stays for 6.0.x binaries (legacy lease: drop after 6.1).
func PtColdMarkersLease(dir string) *platform.PtLease {
	lease := platform.NewPtLeaseOS(filepath.Join(dir, ".markers.lease"), 0.025, true)
	lease.ReclaimReleased = true
	return lease
}
