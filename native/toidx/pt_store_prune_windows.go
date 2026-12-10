//go:build windows

package main

// pt_store_prune_windows.go: session_store.cleanup_old_stores() /
// session_store_guard.prune_old_stores() for Windows. Python prunes nothing
// there (no fcntl, so no way to know a store is not in use); here the store is
// claimed with an exclusive open instead, which fails while any process has the
// database open, and deleted through that same handle.
//
// It deletes user data, so a store is kept whenever a check is not sure:
//   - only <snap>/session-store/<id>.db, <id> in [A-Za-z0-9_-], directly in a
//     real directory (not a link or junction), and not the caller's session;
//   - the entry itself is opened (a link is never followed), with no sharing:
//     open elsewhere means busy, and it is skipped;
//   - a plain, writable, single-link file whose bytes start with the SQLite
//     header (or that is empty), not modified since the cutoff;
//   - no -wal or -journal next to it (uncommitted data, or a connection);
//   - its event queue <id>.spool, when present, is idle since the cutoff and
//     holds no .pending event younger than MAX_RETENTION_HOURS (the next
//     collect may still drain it into this store).
// After the store goes, its -shm and its queue's plain files older than the
// cutoff follow (a file queued since stays, with its folder). Queues left
// without a store follow the same idle rule.

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const (
	ptStoreRetentionDefault = 48  // session_store_guard.DEFAULT_RETENTION_HOURS
	ptStoreRetentionMax     = 720 // MAX_RETENTION_HOURS
	ptStorePruneMaxEntries  = 5000
)

var ptStoreRetentionRe = lazyRe(`^[+-]?[0-9]{1,18}$`)

// ptStoreRetentionHours is session_store_guard.retention_hours():
// TOKEN_OPTIMIZER_CACHE_RETENTION_HOURS clamped to 1..720, 48 when it is not
// a whole number of ASCII digits.
func ptStoreRetentionHours() int64 {
	raw := pyStrip(os.Getenv("TOKEN_OPTIMIZER_CACHE_RETENTION_HOURS"))
	if !ptStoreRetentionRe().MatchString(raw) {
		return ptStoreRetentionDefault
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return ptStoreRetentionDefault
	}
	return max(1, min(ptStoreRetentionMax, n))
}

// ptCleanupOldStores is cleanup_old_stores() on snap's session-store, keeping
// skipSID's store, until stop. It returns the stores deleted.
func ptCleanupOldStores(snap, skipSID string, stop time.Time) int {
	if snap == "" {
		return 0
	}
	now := time.Now()
	cutoff := now.Add(-time.Duration(ptStoreRetentionHours()) * time.Hour)
	return ptPruneOldStores(filepath.Join(snap, "session-store"), skipSID, now, cutoff, stop)
}

// ptPruneOldStores is prune_old_stores(dir, cutoff).
func ptPruneOldStores(dir, skipSID string, now, cutoff, stop time.Time) int {
	if !pgIsRealDir(dir) {
		return 0
	}
	d, err := os.Open(dir)
	if err != nil {
		return 0
	}
	entries, _ := d.ReadDir(ptStorePruneMaxEntries)
	_ = d.Close()
	hard := now.Add(-ptStoreRetentionMax * time.Hour)
	if cutoff.Before(hard) {
		hard = cutoff
	}
	deleted := 0
	for _, e := range entries {
		if !time.Now().Before(stop) {
			return deleted
		}
		stem, ok := strings.CutSuffix(e.Name(), ".db")
		if !ok || stem == skipSID || !ptSessionIDOK(stem) {
			continue
		}
		base := filepath.Join(dir, stem)
		// A first look without opening it: a recent store is never claimed,
		// so a live session's hook never meets the exclusive open.
		if st, err := os.Lstat(base + ".db"); err != nil || !st.Mode().IsRegular() || !st.ModTime().Before(cutoff) {
			continue
		}
		if !ptStoreSideMissing(base+".db-wal") || !ptStoreSideMissing(base+".db-journal") {
			continue
		}
		spool := base + ".spool"
		if !ptSpoolPrunable(spool, cutoff, hard) {
			continue
		}
		if !ptStoreDelete(base+".db", cutoff) {
			continue
		}
		deleted++
		ptStoreRemovePlain(base + ".db-shm")
		ptStoreRemoveSpool(spool, cutoff)
	}
	// Queues left without a store follow the same rule.
	for _, e := range entries {
		if !time.Now().Before(stop) {
			break
		}
		stem, ok := strings.CutSuffix(e.Name(), ".spool")
		if !ok || stem == skipSID || !ptSessionIDOK(stem) {
			continue
		}
		base := filepath.Join(dir, stem)
		if ptStoreSideMissing(base+".db") && ptSpoolPrunable(base+".spool", cutoff, hard) {
			ptStoreRemoveSpool(base+".spool", cutoff)
		}
	}
	return deleted
}

// ptStoreSideMissing: path certainly does not exist (an error other than
// "not found" counts as present).
func ptStoreSideMissing(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// ptSpoolPrunable is _spool_prunable(spool, cutoff, hard_cutoff): a store keeps
// its queue's destination while that queue may still drain. Anything that is
// not a real directory holds no queue (and is never touched); anything
// unreadable keeps the store.
func ptSpoolPrunable(spool string, cutoff, hard time.Time) bool {
	st, err := os.Lstat(spool)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	if !pgIsRealDir(spool) {
		return true
	}
	if !st.ModTime().Before(cutoff) {
		return false
	}
	d, err := os.Open(spool)
	if err != nil {
		return false
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".pending") {
			continue
		}
		info, err := os.Lstat(filepath.Join(spool, e.Name()))
		if err != nil || !info.ModTime().Before(hard) {
			return false
		}
	}
	return true
}

// ptStoreDelete claims path with an exclusive open of the entry itself and
// deletes it through that handle when every check passes.
func ptStoreDelete(path string, cutoff time.Time) bool {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	// No sharing: fails while any process has the database open.
	h, err := windows.CreateFile(name, windows.DELETE|windows.GENERIC_READ, 0, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return false
	}
	f := os.NewFile(uintptr(h), path)
	defer f.Close()
	var fi windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &fi) != nil {
		return false
	}
	if fi.FileAttributes&(windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_REPARSE_POINT|
		windows.FILE_ATTRIBUTE_READONLY) != 0 || fi.NumberOfLinks != 1 {
		return false
	}
	if !time.Unix(0, fi.LastWriteTime.Nanoseconds()).Before(cutoff) {
		return false
	}
	if size := int64(fi.FileSizeHigh)<<32 | int64(fi.FileSizeLow); size > 0 {
		head := make([]byte, 16)
		if n, _ := f.ReadAt(head, 0); n != len(head) || !bytes.Equal(head, []byte("SQLite format 3\x00")) {
			return false
		}
	}
	// Checked again while the claim holds: nothing can open the store now.
	base := strings.TrimSuffix(path, ".db")
	if !ptStoreSideMissing(base+".db-wal") || !ptStoreSideMissing(base+".db-journal") {
		return false
	}
	del := byte(1) // FILE_DISPOSITION_INFO{DeleteFile: TRUE}: gone when the handle closes
	return windows.SetFileInformationByHandle(h, windows.FileDispositionInfo, &del, 1) == nil
}

// ptStoreRemovePlain deletes path when it is a plain file (a link or a
// directory stays). A file in use stays too: Windows refuses the delete.
func ptStoreRemovePlain(path string) {
	if st, err := os.Lstat(path); err == nil && st.Mode().IsRegular() {
		_ = os.Remove(path)
	}
}

// ptStoreRemoveSpool is _remove_spool(spool): the queue's plain files last
// modified before cutoff, then the folder when it is empty. A file younger
// than cutoff (an event a resumed session queued after ptSpoolPrunable looked,
// or one still being written) stays, and so does the folder holding it. A
// link or junction is never entered.
func ptStoreRemoveSpool(spool string, cutoff time.Time) {
	if !pgIsRealDir(spool) {
		return
	}
	d, err := os.Open(spool)
	if err != nil {
		return
	}
	entries, _ := d.ReadDir(-1)
	_ = d.Close()
	for _, e := range entries {
		p := filepath.Join(spool, e.Name())
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() && st.ModTime().Before(cutoff) {
			_ = os.Remove(p)
		}
	}
	_ = os.Remove(spool) // fails, and keeps it, while anything is left
}
