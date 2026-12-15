package hookmisc

// pc_clear.go: `read_cache.py --clear --quiet` (PreCompact, CwdChanged):
// read_cache.main() reads the hook payload, takes `agent_id or session_id` as
// the session and calls handle_clear(session, quiet=True):
//
//   - the session's SessionStore: DELETE FROM file_reads, reset_epoch + 1, in
//     one transaction (store.clear_file_entries);
//   - the legacy per-session cache <snap>/read-cache/<id>.json, if present;
//   - the decisions log <snap>/read-cache/decisions/<id>.jsonl, if present
//     (_decisions_log_path creates the decisions directory first).
//
// A payload without a session id means session "all" (every session's read
// cache is wiped). An id the store would sanitize into another name goes to
// Python.

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var pcClearSafeID = pyx.LazyRe(`[^a-zA-Z0-9_-]`)

// PcClearJob is a decided clear.
type PcClearJob struct {
	Snap string
	Sid  string
}

func pcClearNativeTo(in map[string]any, _, _ io.Writer) bool {
	j, ok := pcPlanClear(in)
	if !ok {
		return false
	}
	func() {
		defer func() { _ = recover() }() // past the plan nothing can be handed off any more
		j.run()
	}()
	return true
}

// pcSessionOf is str(hook_input.get("agent_id") or hook_input.get("session_id") or "").strip().
func pcSessionOf(in map[string]any) (string, bool) {
	key := "session_id"
	if pyx.PyTruthy(in["agent_id"]) {
		key = "agent_id"
	}
	s, exact := pyx.StrOrEmpty(in, key)
	if !exact {
		return "", false
	}
	return pyx.StripSpace(s), true
}

func pcPlanClear(in map[string]any) (*PcClearJob, bool) {
	sid, ok := pcSessionOf(in)
	if !ok {
		platform.HandOff("session_type")
		return nil, false
	}
	if sid == "" {
		sid = "all"
	}
	if !store.PtSessionIDOK(sid) {
		platform.HandOff("session_id") // SessionStore would sanitize it into another name
		return nil, false
	}
	if !platform.LocalHost() {
		platform.HandOff("not_local")
		return nil, false
	}
	snap, ok := platform.SnapshotDir()
	if !ok {
		platform.HandOff("snap_dir")
		return nil, false
	}
	return &PcClearJob{Snap: snap, Sid: sid}, true
}

// run is handle_clear(sid, quiet=True). A failure stops it where Python's
// exception would.
func (j *PcClearJob) run() {
	cacheDir := filepath.Join(j.Snap, "read-cache")
	if j.Sid == "all" {
		if platform.IsDirFollow(cacheDir) {
			pcClearAll(cacheDir)
			quality.RemoveAllToolNotes(j.Snap)
			store.PtCleanupOldStores(j.Snap, "", time.Now().Add(pcStorePruneBudget))
		}
		return
	}
	if !j.ClearFileReads() {
		return
	}
	safe := pcClearSafeID().ReplaceAllString(j.Sid, "")
	if safe == "" {
		safe = "unknown"
	}
	if err := os.Remove(filepath.Join(cacheDir, safe+".json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	decisions := filepath.Join(cacheDir, "decisions")
	if err := store.MkdirLeafMode(decisions, 0o700); err != nil {
		return
	}
	_ = os.Remove(filepath.Join(decisions, safe+".jsonl"))
	quality.RemoveToolNotes(j.Snap, j.Sid) // the desktop tool notes follow the decisions log
}

// pcStorePruneBudget bounds the session-store prune inside a hook.
const pcStorePruneBudget = 500 * time.Millisecond

// pcClearAll is handle_clear("all"): every legacy cache and decisions log
// (the caller then runs cleanup_old_stores, pt_store_prune_windows.go).
func pcClearAll(cacheDir string) {
	for _, pat := range [][2]string{{cacheDir, ".json"}, {cacheDir, ".tmp"}, {filepath.Join(cacheDir, "decisions"), ".jsonl"}} {
		entries, err := os.ReadDir(pat[0])
		if err != nil {
			continue
		}
		for _, e := range entries {
			if strings.HasSuffix(strings.ToLower(e.Name()), pat[1]) {
				_ = os.Remove(filepath.Join(pat[0], e.Name()))
			}
		}
	}
}

// clearFileReads is SessionStore.clear_file_entries(): false when the store
// refused (busy, unreadable), as Python's uncaught OperationalError.
func (j *PcClearJob) ClearFileReads() bool {
	s := store.NewPtStore(j.Snap, j.Sid)
	defer s.Close()
	db, err := s.Connect()
	if err != nil {
		return false
	}
	if _, err := db.Exec("DELETE FROM file_reads"); err != nil {
		_ = db.Rollback()
		return false
	}
	if _, err := db.Exec("INSERT INTO session_meta (key, value) VALUES ('reset_epoch', '1') " +
		"ON CONFLICT(key) DO UPDATE SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)"); err != nil {
		_ = db.Rollback()
		return false
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		return false
	}
	return true
}
