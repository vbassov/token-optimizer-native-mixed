package checkpoint

// col_tail_spool.go (P5b): session_store_spool.drain_collect(SNAPSHOT_DIR)
// (session_store_spool.py:209-261, with drain 95-206 under a shared absolute
// deadline), run by _dispatch_collect before collect_sessions. It reuses
// pt_store.go's SessionStore port (schema, receipts, per-kind apply, sweep).

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// ptStoreReadDrainBudget is session_store_spool.READ_DRAIN_SECONDS.
const ptStoreReadDrainBudget = 200 * time.Millisecond

// drainForRead publishes this session's queued .pending events before a
// capture reads the store (session_store_spool.drain_for_read), so the last
// decisions and intel events are in what it reads. It is bounded by budget so
// the hook keeps its time, and stops when a pass makes no progress (an event
// that cannot be applied stays queued); whatever is left stays on disk for the
// next drain. Errors are swallowed: the capture reads what is there.
func drainForRead(s *store.PtStore, db *platform.SqlDB, budget time.Duration) {
	dir := filepath.Join(s.StoreDir, s.Sid+".spool")
	left := ptSpoolPending(dir)
	if left == 0 {
		return
	}
	deadline := time.Now().Add(budget)
	for {
		if ColSpoolDrainStore(s, db, deadline) != nil {
			return
		}
		now := ptSpoolPending(dir)
		if now == 0 || now >= left || !time.Now().Before(deadline) {
			return
		}
		left = now
	}
}

// ptSpoolPending counts the .pending events in a spool folder (0 when it
// cannot be read).
func ptSpoolPending(dir string) int {
	d, err := os.Open(dir)
	if err != nil {
		return 0
	}
	defer d.Close()
	names, _ := d.Readdirnames(-1)
	n := 0
	for _, name := range names {
		if strings.HasSuffix(name, ".pending") {
			n++
		}
	}
	return n
}

// ColSpoolDrainStore is drain(store, conn, deadline=deadline): pt_store's
// drain with the caller's absolute deadline instead of now+0.1 s.
func ColSpoolDrainStore(s *store.PtStore, db *platform.SqlDB, deadline time.Time) error {
	if db.InTransaction() {
		return nil
	}
	dir := filepath.Join(s.StoreDir, s.Sid+".spool")
	if !platform.IsDirFollow(dir) {
		return nil
	}
	var paths []string
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	entries, rerr := d.ReadDir(-1)
	d.Close()
	if rerr != nil && len(entries) == 0 {
		return rerr
	}
	for _, en := range entries {
		if len(paths) >= 64 || (len(paths) > 0 && !time.Now().Before(deadline)) {
			break
		}
		if strings.HasSuffix(en.Name(), ".pending") && en.Type().IsRegular() {
			paths = append(paths, filepath.Join(dir, en.Name()))
		}
	}
	if len(paths) == 0 {
		return s.SweepReceipts(db, dir, nil)
	}
	if _, err := db.Exec("CREATE TABLE IF NOT EXISTS spool_receipts (id TEXT PRIMARY KEY)"); err == nil {
		err = db.Commit()
		if err != nil {
			_ = db.Rollback()
			if platform.IsOperational(err) && platform.IsLockedOrBusy(err) {
				return nil
			}
			return err
		}
	} else {
		_ = db.Rollback()
		if platform.IsOperational(err) && platform.IsLockedOrBusy(err) {
			return nil
		}
		return err
	}
	var unlinked []string
	var outErr error
	for idx, path := range paths {
		if idx > 0 && !time.Now().Before(deadline) {
			break
		}
		id, err := s.ApplyEvent(db, path)
		if err == nil {
			if id != "" {
				unlinked = append(unlinked, id)
			}
			continue
		}
		if platform.IsOperational(err) {
			_ = db.Rollback()
			if !platform.IsLockedOrBusy(err) {
				outErr = err
			}
			break
		}
		if errors.Is(err, store.ErrPyTypeValue) || store.IsOSError(err) {
			_ = db.Rollback()
			continue
		}
		outErr = err
		break
	}
	if db.InTransaction() {
		_ = db.Rollback()
	}
	if serr := s.SweepReceipts(db, dir, unlinked); outErr == nil {
		outErr = serr
	}
	return outErr
}
