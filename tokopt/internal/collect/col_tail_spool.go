package collect

// col_tail_spool.go (P5b): session_store_spool.drain_collect(SNAPSHOT_DIR)
// (session_store_spool.py:209-261, with drain 95-206 under a shared absolute
// deadline), run by _dispatch_collect before collect_sessions. It reuses
// pt_store.go's SessionStore port (schema, receipts, per-kind apply, sweep).

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func init() {
	colStepSpoolDrain = func(e *store.ColEnv) { colSpoolDrain(e.SnapDir) }
}

const colSpoolSIDChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"

// colSpoolDrain is drain_collect(snapshot_dir, seconds=0.5, max_sessions=8).
func colSpoolDrain(snapDir string) {
	root := filepath.Join(snapDir, "session-store")
	deadline := time.Now().Add(500 * time.Millisecond)
	d, err := os.Open(root)
	if err != nil {
		return // OSError: pass
	}
	entries, err := d.ReadDir(-1) // directory order, as os.scandir
	d.Close()
	if err != nil && len(entries) == 0 {
		return
	}
	count := 0
	for _, entry := range entries {
		if count >= 8 || !time.Now().Before(deadline) {
			break
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".spool") || !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		sid := name[:len(name)-6]
		if sid == "" || strings.Trim(sid, colSpoolSIDChars) != "" {
			continue
		}
		dirPath := filepath.Join(root, name)
		sd, err := os.Open(dirPath)
		if err != nil {
			return // the inner scandir's OSError ends drain_collect
		}
		items, rerr := sd.ReadDir(-1)
		sd.Close()
		if rerr != nil && len(items) == 0 {
			return
		}
		found := false
		for _, item := range items {
			if !time.Now().Before(deadline) {
				break
			}
			if strings.HasSuffix(item.Name(), ".pending") {
				found = true
				break
			}
			colSpoolCleanupInterrupted(dirPath, item)
		}
		if !found {
			continue
		}
		store := store.NewPtStore(snapDir, sid)
		if db, err := store.Connect(); err == nil {
			_ = checkpoint.ColSpoolDrainStore(store, db, deadline) // (OSError, sqlite3.Error): pass
		}
		store.Close()
		count++
	}
}

// colSpoolCleanupInterrupted is _cleanup_interrupted(entry).
func colSpoolCleanupInterrupted(dir string, entry os.DirEntry) {
	parts := strings.Split(entry.Name(), ".")
	if len(parts) != 3 || parts[2] != "writing" || len(parts[0]) != 32 ||
		strings.Trim(parts[0], "0123456789abcdef") != "" || parts[1] == "" {
		return
	}
	for _, r := range parts[1] {
		if r < '0' || r > '9' {
			if unicode.IsNumber(r) {
				store.ColFail("spool_writing_unicode_pid") // str.isdigit() true, int() may raise
			}
			return
		}
	}
	if !entry.Type().IsRegular() {
		return
	}
	info, err := entry.Info()
	if err != nil {
		return
	}
	if keepwarm.ColStatMtime(info) >= platform.PtNow()-86400 {
		return
	}
	pid, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return // beyond int64: OpenProcess cannot name it, owner_is_gone -> False
	}
	if checkpoint.PrrOwnerIsGone(pid) {
		_ = os.Remove(filepath.Join(dir, entry.Name()))
	}
}
