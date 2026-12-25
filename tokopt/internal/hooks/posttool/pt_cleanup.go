package posttool

// pt_cleanup.go: archive_result.cleanup_old_archives (the retention pass
// _cleanup_archives_if_due runs at most once per interval): expired and
// inactive session archives removed, the current and active sessions only
// pruned, and the aggregate file / byte caps enforced oldest first.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// SnapshotCandidates is plugin_env.snapshot_dir_candidates().
func SnapshotCandidates() ([]string, bool) {
	if ov := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		p, ok := platform.PathOverride(ov)
		return []string{p}, ok
	}
	active, ok := platform.PluginDataDir()
	if !ok {
		return nil, false
	}
	home, ok := platform.ClaudeHome()
	if !ok {
		return nil, false
	}
	var out []string
	if active != "" {
		out = append(out, filepath.Join(active, "data"))
	}
	base := filepath.Join(home, "plugins", "data")
	if platform.IsDirFollow(base) {
		matches, err := filepath.Glob(filepath.Join(base, "token-optimizer-*"))
		if err != nil {
			return nil, false
		}
		sort.Slice(matches, func(i, j int) bool { return filepath.Base(matches[i]) < filepath.Base(matches[j]) })
		for _, m := range matches {
			if !platform.IsSafeSubdir(m, base) {
				continue
			}
			if active != "" && platform.SamePath(platform.ResolveLoose(m), platform.ResolveLoose(active)) {
				continue
			}
			out = append(out, filepath.Join(m, "data"))
		}
	}
	if len(out) == 0 {
		out = append(out, filepath.Join(home, "_backups", "token-optimizer"))
	}
	return out, true
}

// ArchiveSessionLease is the per-session lock of tool-archive/<sid>, kept in
// <root>/.locks (root is the tool-archive dir). It only guards writes and
// removals of the session's archive: the OS lock <sid>.lease.lock comes
// first, the lease file stays for 6.0.x binaries (legacy lease: drop after 6.1).
func ArchiveSessionLease(root, sid string, acquireTimeout float64, cohortThrottle bool) *platform.Lease {
	return platform.NewPtLeaseOS(filepath.Join(root, ".locks", sid+".lease"), acquireTimeout, cohortThrottle)
}

func ptSweepLockCandidates(root string, now float64) {
	locks := filepath.Join(root, ".locks")
	entries, err := settings.PtReadDirUnsorted(locks)
	if err != nil {
		return
	}
	for _, e := range entries {
		var cutoff float64
		switch {
		case strings.Contains(e.Name(), ".lease.candidate-"):
			cutoff = now - 10.25
		case strings.Contains(e.Name(), ".lease.reclaim-"):
			cutoff = now - 300.0
		default:
			continue
		}
		p := filepath.Join(locks, e.Name())
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		if float64(st.ModTime().UnixNano())/1e9 < cutoff {
			_ = os.Remove(p)
		}
	}
}

func SessionActive(dir string, now float64) bool {
	grace := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_ACTIVE_GRACE_SECONDS", 86_400)
	marker := filepath.Join(dir, ".active")
	st, err := os.Lstat(marker)
	if err != nil {
		return false // is_symlink()/is_file() False on a missing marker
	}
	if st.Mode()&os.ModeSymlink != 0 || !st.Mode().IsRegular() {
		return false
	}
	return now-float64(st.ModTime().UnixNano())/1e9 <= float64(grace)
}

// ptTreeUsage is _archive_tree_usage.
func ptTreeUsage(dir string) (int64, int64) {
	var files, total int64
	var walk func(d string)
	walk = func(d string) {
		entries, err := settings.PtReadDirUnsorted(d)
		if err != nil {
			return
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			st, err := os.Lstat(p)
			if err != nil {
				continue
			}
			if st.IsDir() {
				walk(p)
				continue
			}
			if st.Mode().IsRegular() {
				files++
				total += st.Size()
			}
		}
	}
	walk(dir)
	return files, total
}

type ptEntry struct {
	mtime float64
	path  string
	size  int64
}

// ptPruneEntries is _prune_session_entries.
func ptPruneEntries(dir string, cutoff *float64, filesNeeded, bytesNeeded int64) {
	all, err := settings.PtReadDirUnsorted(dir)
	if err != nil {
		return
	}
	var entries []ptEntry
	for _, e := range all {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue // Path.glob("*.json"), hidden names included
		}
		p := filepath.Join(dir, e.Name())
		st, err := os.Lstat(p)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		entries = append(entries, ptEntry{float64(st.ModTime().UnixNano()) / 1e9, p, st.Size()})
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].mtime < entries[j].mtime })
	var removedFiles, removedBytes int64
	removedAny := false
	for _, e := range entries {
		expired := cutoff != nil && e.mtime < *cutoff
		needed := removedFiles < max(0, filesNeeded) || removedBytes < max(0, bytesNeeded)
		if !expired && !needed {
			continue
		}
		if os.Remove(e.path) == nil {
			removedFiles++
			removedBytes += e.size
			removedAny = true
		}
	}
	if !removedAny {
		return
	}
	manifest := filepath.Join(dir, "manifest.jsonl")
	st, err := os.Lstat(manifest)
	if err != nil || !st.Mode().IsRegular() {
		return
	}
	retained := map[string]bool{}
	if left, err := settings.PtReadDirUnsorted(dir); err == nil {
		for _, e := range left {
			if strings.HasSuffix(e.Name(), ".json") {
				retained[strings.TrimSuffix(e.Name(), ".json")] = true
			}
		}
	}
	raw, err := os.ReadFile(manifest)
	if err != nil {
		return
	}
	var lines []string
	for _, line := range pyx.SplitLines(strings.ReplaceAll(string(raw), "\r\n", "\n")) {
		var rec map[string]any
		if json.Unmarshal([]byte(line), &rec) != nil || rec == nil {
			continue
		}
		if id, ok := rec["tool_use_id"].(string); ok && retained[id] {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		_ = os.Remove(manifest)
		return
	}
	nl := TextNewline()
	_ = platform.WriteStringAtomic(manifest, strings.Join(lines, nl)+nl, 0o600)
}

type ptSessionUsage struct {
	mtime        float64
	root, dir    string
	files, bytes int64
	protected    bool
}

// ArchiveRetentionHours is how long an archived result is kept by default: a
// pointer in a conversation resumed days later still works. The file and byte
// caps below bound what a week can add up to.
const ArchiveRetentionHours = 7 * 24

// CleanupOldArchives is cleanup_old_archives(skip_session_id=sid).
func CleanupOldArchives(roots []string, skipSID string) {
	maxAge := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS", ArchiveRetentionHours)
	maxFiles := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_FILES", 1000)
	maxBytes := ptIntEnv("TOKEN_OPTIMIZER_ARCHIVE_RETENTION_MAX_BYTES", 104_857_600)
	now := platform.Now()
	cutoff := now - float64(maxAge)*3600 // float first: the product can pass int64
	var sessions []ptSessionUsage
	for _, root := range roots {
		st, err := os.Lstat(root)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		ptSweepLockCandidates(root, now)
		cands, err := settings.PtReadDirUnsorted(root)
		if err != nil {
			continue
		}
		for _, e := range cands {
			name := e.Name()
			if strings.HasPrefix(name, ".") {
				continue
			}
			dir := filepath.Join(root, name)
			dst, err := os.Lstat(dir)
			if err != nil || dst.Mode()&os.ModeSymlink != 0 || !dst.IsDir() {
				continue
			}
			protected := name == skipSID || SessionActive(dir, now)
			mtime := float64(dst.ModTime().UnixNano()) / 1e9
			if protected {
				l := ArchiveSessionLease(root, name, 0, true)
				if l.Acquire() {
					ptPruneEntries(dir, &cutoff, 0, 0)
					l.Release()
				}
			} else if mtime < cutoff {
				l := ArchiveSessionLease(root, name, 0, true)
				if l.Acquire() {
					gone := false
					if !SessionActive(dir, platform.Now()) {
						_ = os.RemoveAll(dir)
						_, err := os.Lstat(dir)
						gone = err != nil
					}
					l.Release()
					if gone {
						ptRemoveSessionLockFile(root, name)
						continue
					}
				}
			}
			files, bytes := ptTreeUsage(dir)
			sessions = append(sessions, ptSessionUsage{mtime, root, dir, files, bytes, protected})
		}
	}
	var totalFiles, totalBytes int64
	for _, s := range sessions {
		totalFiles += s.files
		totalBytes += s.bytes
	}
	sort.SliceStable(sessions, func(i, j int) bool { return sessions[i].mtime < sessions[j].mtime })
	for _, s := range sessions {
		overFiles := maxFiles > 0 && totalFiles > maxFiles
		overBytes := maxBytes > 0 && totalBytes > maxBytes
		if !overFiles && !overBytes {
			break
		}
		l := ArchiveSessionLease(s.root, filepath.Base(s.dir), 0, true)
		if !l.Acquire() {
			continue
		}
		if s.protected {
			bf, bb := ptTreeUsage(s.dir)
			var fn, bn int64
			if maxFiles > 0 {
				fn = max(0, totalFiles-maxFiles)
			}
			if maxBytes > 0 {
				bn = max(0, totalBytes-maxBytes)
			}
			ptPruneEntries(s.dir, nil, fn, bn)
			af, ab := ptTreeUsage(s.dir)
			totalFiles -= max(0, bf-af)
			totalBytes -= max(0, bb-ab)
			l.Release()
			continue
		}
		gone := false
		if !SessionActive(s.dir, platform.Now()) {
			_ = os.RemoveAll(s.dir)
			if _, err := os.Lstat(s.dir); err != nil {
				totalFiles -= s.files
				totalBytes -= s.bytes
				gone = true
			}
		}
		l.Release()
		if gone {
			ptRemoveSessionLockFile(s.root, filepath.Base(s.dir))
		}
	}
}

// ptRemoveSessionLockFile deletes the OS lock file of a removed session's
// archive. Windows refuses while any process has it open (the lock file is
// opened without delete sharing), so a holder or waiter keeps it.
func ptRemoveSessionLockFile(root, sid string) {
	_ = os.Remove(filepath.Join(root, ".locks", sid+".lease.lock"))
}

// archiveRootsOK reports whether ArchiveRoots would succeed, without the
// walk of every plugin data folder (a stat at most): the archive plan refuses
// where ArchiveRoots fails, but only the retention pass, once a minute, needs
// the roots themselves. It follows SnapshotCandidates' failures one by one.
func archiveRootsOK() bool {
	if ov := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR")); ov != "" {
		_, ok := platform.PathOverride(ov)
		return ok
	}
	if _, ok := platform.PluginDataDir(); !ok {
		return false
	}
	home, ok := platform.ClaudeHome()
	if !ok {
		return false
	}
	base := filepath.Join(home, "plugins", "data")
	if !platform.IsDirFollow(base) {
		return true
	}
	return ptGlobPatternErr(filepath.Join(base, "token-optimizer-*")) == nil
}

// ptGlobPatternErr is the error filepath.Glob gives for pattern, without
// reading a directory where it can: Glob checks the whole pattern with Match
// first and reads directories only after it; it can fail later only when the
// directory part itself has meta characters (on Windows "*?[": "\" is a
// separator), and then Glob is run.
func ptGlobPatternErr(pattern string) error {
	if dir, _ := filepath.Split(pattern); strings.ContainsAny(dir, "*?[") {
		_, err := filepath.Glob(pattern)
		return err
	}
	_, err := filepath.Match(pattern, "")
	return err
}

// ArchiveRoots is _archive_roots().
func ArchiveRoots() ([]string, bool) {
	cands, ok := SnapshotCandidates()
	if !ok {
		return nil, false
	}
	seen := map[string]bool{}
	var roots []string
	for _, c := range cands {
		root := filepath.Join(c, "tool-archive")
		k := platform.Normcase(platform.ResolveLoose(root))
		if !seen[k] {
			seen[k] = true
			roots = append(roots, root)
		}
	}
	return roots, true
}
