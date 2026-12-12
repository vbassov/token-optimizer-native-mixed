package platform

// pt_lease.go: hook_runtime.LeaseLock (exclusive-create lease files with a
// hard-link publish, reclaim of expired or released leases, release by
// flipping "released":0 to 1 in place), as archive_result uses it: no
// deadline, lease 10 s, reclaim grace 0.25 s. On a filesystem without hard
// links the lease file is created directly and removed on release; an expired
// one is reclaimed by moving it aside and checking it there (removeDirectIf).
// A lease made by NewPtLeaseOS takes the OS lock (pt_oslock_windows.go) on
// <lease>.lock before the lease file, which it keeps only for 6.0.x binaries.

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	mrand "math/rand/v2"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type Lease struct {
	Path           string
	AcquireTimeout float64
	cohortThrottle bool
	// reclaimReleased: a lease another process released is taken over before its
	// reuse window ends (LeaseLock(reclaim_released=True), the PostCompact refresh).
	ReclaimReleased bool
	Nonce           string
	Owner           string
	Acquired        bool
	written         []byte // the metadata tryCreate wrote to owner (nobody else writes it)
	direct          bool   // the lease file itself was created (no hard links on its filesystem)
	// deadline is the runner's HookDeadline.remaining when the caller passes
	// deadline=current_deadline() (the quality lease): expires_wall is then
	// time.time() + remaining() and acquire waits at most remaining().
	Deadline func() float64
	// osLock (NewPtLeaseOS): the lease only guards a critical section. acquire
	// takes the OS lock on path+".lock" first, then the lease file as before;
	// release frees them in reverse order.
	osLock bool
	Held   *ptOSLock
}

// NewPtLeaseOS is NewPtLease behind an OS lock: <path>.lock is taken first,
// within the same wait, and the lease file after it. A holder that is paused
// past expires_wall keeps the OS lock, so nobody reclaims its lease while it
// still writes (a plain lease is reclaimed on the wall clock alone). Every
// lease that guards a write is made here; NewPtLease is left for a lease that
// is already behind another OS lock. For a critical section only (no reuse
// window) the lease file half is kept only so 6.0.x binaries, which know
// nothing else, still exclude and are excluded (legacy lease: drop after
// 6.1); a cohort-throttled lease (reuse window) keeps it for the throttle.
func NewPtLeaseOS(path string, acquireTimeout float64, cohortThrottle bool) *Lease {
	l := NewPtLease(path, acquireTimeout, cohortThrottle)
	l.osLock = true
	return l
}

// LeaseDeadline is current_deadline(): the runner deadline while it has
// time left, else None (nil).
func LeaseDeadline(remaining func() float64) func() float64 {
	if remaining == nil || remaining() <= 0 {
		return nil
	}
	return remaining
}

func TokenHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func NewPtLease(path string, acquireTimeout float64, cohortThrottle bool) *Lease {
	nonce := TokenHex(16)
	return &Lease{Path: path, AcquireTimeout: acquireTimeout, cohortThrottle: cohortThrottle, Nonce: nonce,
		Owner: filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".candidate-"+nonce)}
}

func (l *Lease) metadata() []byte {
	now := Now()
	expires := now + 10.0
	if l.Deadline != nil {
		expires = Now() + l.Deadline()
	}
	reuse := now
	if l.AcquireTimeout > 0 && l.cohortThrottle {
		reuse = expires
	}
	// json.dumps(..., separators=(",", ":"), sort_keys=True)
	return []byte(`{"created_wall":` + pyx.FloatStr(now) + `,"expires_wall":` + pyx.FloatStr(expires) +
		`,"nonce":"` + l.Nonce + `","pid":` + pyx.Itoa(os.Getpid()) + `,"released":0,"reuse_wall":` + pyx.FloatStr(reuse) + `}`)
}

// tryCreate: 1 created, 0 exists, -1 storage error (True / False / None).
func (l *Lease) TryCreate() int {
	f, err := os.OpenFile(l.Owner, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return 0
		}
		return -1
	}
	published := false
	defer func() {
		if !published {
			_ = os.Remove(l.Owner)
		}
	}()
	meta := l.metadata()
	if _, err := f.Write(meta); err != nil {
		f.Close()
		return -1
	}
	if !l.osLockHeld() {
		_ = f.Sync()
	}
	if err := f.Close(); err != nil {
		return -1
	}
	if err := ptLeaseLink(l.Owner, l.Path); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return 0
		}
		if !ptNoHardLink(err) {
			return -1
		}
		// exFAT, some network and WSL mounts have no hard links. Without this
		// the lease failed there forever, silently (#377).
		if r := l.createDirect(meta); r != 1 {
			return r
		}
		l.direct = true
		l.Acquired = true
		l.written = meta
		return 1 // the candidate file is removed: only the lease itself was published
	}
	published = true
	l.Acquired = true
	l.written = meta
	return 1
}

// ptNoHardLink: os.Link failed because the filesystem has no hard links
// (_NO_HARD_LINK_ERRNOS: EPERM, ENOTSUP, EOPNOTSUPP, ENOSYS, EINVAL). On
// Windows CreateHardLinkW answers ERROR_INVALID_FUNCTION (1),
// ERROR_NOT_SUPPORTED (50), ERROR_INVALID_PARAMETER (87) or
// ERROR_CALL_NOT_IMPLEMENTED (120) there; Python maps those to EINVAL.
// ERROR_ACCESS_DENIED (EACCES) is not one of them.
func ptNoHardLink(err error) bool {
	if errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	var en syscall.Errno
	if !errors.As(err, &en) {
		return false
	}
	return en == 1 || en == 50 || en == 87 || en == 120
}

// createDirect is LeaseLock._create_direct: an exclusive create of the lease
// itself. A reader that meets the file half-written treats it as malformed and
// leaves it alone for a grace. 1 created, 0 exists, -1 storage error.
func (l *Lease) createDirect(meta []byte) int {
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return 0
		}
		return -1
	}
	n, werr := f.Write(meta)
	_ = f.Close() // Python checks only the write
	if werr != nil || n != len(meta) {
		_ = os.Remove(l.Path)
		return -1
	}
	return 1
}

// releaseDirect is LeaseLock._release_direct: without hard links nobody can
// reclaim a released marker, so the name is freed. The lease is removed only
// while it still holds this holder's nonce: it is moved aside and checked
// again there, so a successor that took the name in between is never deleted.
// A read that fails is retried once (on Windows an antivirus scan can hold a
// just-written file for a moment); still unreadable, the lease stays and
// expires.
func (l *Lease) releaseDirect() {
	defer func() {
		l.Acquired = false
		l.direct = false
	}()
	ours := func(name string) bool {
		raw, err := ptReadLeaseFile(name)
		if err != nil {
			return false
		}
		owner := ptParseLeaseOwner(raw)
		return owner != nil && owner.Nonce == l.Nonce
	}
	if ours(l.Path) {
		l.removeDirectIf(ours)
	}
}

// ptLeaseLink is os.Link; tests replace it to stand for a filesystem without
// hard links.
var ptLeaseLink = os.Link

// ptReadLeaseFile reads a lease file, retrying a sharing violation and then
// any other failure once: a missing file is not retried.
func ptReadLeaseFile(name string) ([]byte, error) {
	var raw []byte
	read := func() error {
		var err error
		raw, err = os.ReadFile(name)
		return err
	}
	err := ptRetrySharing(read)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		time.Sleep(5 * time.Millisecond)
		err = ptRetrySharing(read)
	}
	return raw, err
}

// staleName is a unique name beside the lease that only its maker uses.
func (l *Lease) staleName() string {
	return filepath.Join(filepath.Dir(l.Path), "."+filepath.Base(l.Path)+".stale-"+TokenHex(8))
}

// removeDirectIf is the conditional delete of a lease without hard links: the
// lease is renamed to a unique stale name (only one remover can win that), and
// the file there is deleted only when validate accepts it. Otherwise a
// successor took the name between the caller's judgment and the rename: its
// file is put back only while the name is still free (an exclusive create of
// the same bytes, never over a newer lease) and the lease counts as held. A
// moved file that cannot be read or put back is left under its stale name,
// never deleted.
func (l *Lease) removeDirectIf(validate func(name string) bool) bool {
	victim := l.staleName()
	if err := ptRetrySharing(func() error { return os.Rename(l.Path, victim) }); err != nil {
		return false
	}
	if validate(victim) {
		_ = ptRetrySharing(func() error { return os.Remove(victim) })
		return true
	}
	raw, err := ptReadLeaseFile(victim)
	if err != nil {
		return false
	}
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false // the name is taken again: the moved file stays aside
	}
	n, werr := f.Write(raw)
	cerr := f.Close()
	if werr != nil || cerr != nil || n != len(raw) {
		// a partial copy would read as malformed: drop it, keep the original aside
		_ = ptRetrySharing(func() error { return os.Remove(l.Path) })
		return false
	}
	_ = ptRetrySharing(func() error { return os.Remove(victim) })
	return false
}

type ptLeaseOwner struct {
	Nonce                   string
	Pid                     any
	Released                bool
	Created, Expires, Reuse float64
}

func ptFloatOf(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f := pyx.FloatOf(x)
		return f, !math.IsNaN(f)
	case string:
		return 0, false // float("...") of a str: not followed
	}
	return 0, false
}

// readOwner is _read_owner (nil = unparseable or invalid).
func (l *Lease) ReadOwner() *ptLeaseOwner {
	raw, err := os.ReadFile(l.Path)
	if err != nil {
		return nil
	}
	return ptParseLeaseOwner(raw)
}

// ptParseLeaseOwner is the parse and checks of _read_owner (nil = invalid).
func ptParseLeaseOwner(raw []byte) *ptLeaseOwner {
	m, ok := ParsePayload(raw)
	if !ok || len(raw) == 0 {
		return nil
	}
	nonce, ok := m["nonce"].(string)
	if !ok || nonce == "" {
		return nil
	}
	created, ok1 := ptFloatOf(m["created_wall"])
	expires, ok2 := ptFloatOf(m["expires_wall"])
	if !ok1 || !ok2 {
		return nil
	}
	reuse := created
	if rv, present := m["reuse_wall"]; present {
		r, ok := ptFloatOf(rv)
		if !ok {
			return nil
		}
		reuse = r
	}
	released := false
	switch rv := m["released"].(type) {
	case nil:
		if _, present := m["released"]; present {
			return nil
		}
	case bool:
		released = rv
	case json.Number:
		switch string(rv) {
		case "0", "0.0":
		case "1", "1.0":
			released = true
		default:
			return nil
		}
	default:
		return nil
	}
	if created <= 0 || expires < created || reuse < created || reuse > expires {
		return nil
	}
	return &ptLeaseOwner{Nonce: nonce, Pid: m["pid"], Released: released, Created: created, Expires: expires, Reuse: reuse}
}

// reclaimPath is _reclaim_path. Without hard links (where a direct lease
// lives) the claim link cannot be made; the lease is then removed only through
// removeDirectIf, which checks the moved file with validate.
func (l *Lease) ReclaimPath(generation string, validate func(claim string) bool) bool {
	return l.reclaimPathOr(generation, validate, validate)
}

// reclaimPathOr is reclaimPath with its own check for a lease without hard
// links (validateDirect reads the file moved aside).
func (l *Lease) reclaimPathOr(generation string, validate, validateDirect func(name string) bool) bool {
	sum := sha256.Sum256([]byte(generation))
	claim := filepath.Join(filepath.Dir(l.Path), "."+filepath.Base(l.Path)+".reclaim-"+hex.EncodeToString(sum[:])[:32])
	if err := ptLeaseLink(l.Path, claim); err != nil {
		if ptNoHardLink(err) {
			return l.removeDirectIf(validateDirect)
		}
		return false
	}
	defer ptRetrySharing(func() error { return os.Remove(claim) })
	cur, err1 := os.Stat(l.Path)
	claimed, err2 := os.Stat(claim)
	if err1 != nil || err2 != nil || !os.SameFile(cur, claimed) || !validate(claim) {
		return false
	}
	victim := filepath.Join(filepath.Dir(l.Path), "."+filepath.Base(l.Path)+".stale-"+TokenHex(8))
	if err := ptRetrySharing(func() error { return os.Rename(l.Path, victim) }); err != nil {
		return false
	}
	ours := false
	if vs, err := os.Stat(victim); err == nil {
		ours = os.SameFile(vs, claimed)
	}
	if !ours {
		_ = ptRetrySharing(func() error { return ptLeaseLink(victim, l.Path) })
	}
	_ = ptRetrySharing(func() error { return os.Remove(victim) })
	return ours
}

// ptRetrySharing is _retry_sharing_violation (PermissionError retried 50x 5 ms).
// Python's PermissionError on Windows includes ERROR_SHARING_VIOLATION (32)
// and ERROR_LOCK_VIOLATION (33), which Go does not count as fs.ErrPermission.
func ptRetrySharing(op func() error) error {
	var err error
	for i := 0; i < 50; i++ {
		err = op()
		if err == nil || !ptPermissionError(err) {
			return err
		}
		time.Sleep(5 * time.Millisecond)
	}
	return err
}

func ptPermissionError(err error) bool {
	if errors.Is(err, fs.ErrPermission) {
		return true
	}
	var en syscall.Errno
	return errors.As(err, &en) && (en == 32 || en == 33)
}

func (l *Lease) reclaimIfExpired() bool {
	owner := l.ReadOwner()
	if owner == nil {
		before, err := os.Lstat(l.Path)
		if err != nil {
			return false
		}
		if Now() <= float64(before.ModTime().UnixNano())/1e9+0.25 {
			return false
		}
		raw, err := os.ReadFile(l.Path)
		if err != nil {
			return false
		}
		after, err := os.Lstat(l.Path)
		if err != nil || !os.SameFile(before, after) || int64(len(raw)) != before.Size() || !after.ModTime().Equal(before.ModTime()) {
			return false
		}
		gen := "malformed:" + StatGeneration(l.Path, before)
		return l.ReclaimPath(gen, func(claim string) bool {
			st, err := os.Lstat(claim)
			if err != nil || st.Size() != before.Size() || !st.ModTime().Equal(before.ModTime()) {
				return false
			}
			b, err := os.ReadFile(claim)
			return err == nil && bytes.Equal(b, raw)
		})
	}
	now := Now()
	if owner.Created > now+0.25 {
		return false
	}
	if owner.Released {
		samePid := false
		if n, ok := owner.Pid.(json.Number); ok && string(n) == pyx.Itoa(os.Getpid()) {
			samePid = true
		}
		if !samePid && now <= owner.Reuse && !l.ReclaimReleased {
			return false
		}
	} else if now <= owner.Expires+0.25 {
		return false
	}
	return l.reclaimPathOr("owner:"+owner.Nonce, func(claim string) bool {
		raw, err := os.ReadFile(claim)
		if err != nil {
			return false
		}
		m, ok := ParsePayload(raw)
		if !ok {
			return false
		}
		n, _ := m["nonce"].(string)
		return n == owner.Nonce
	}, func(moved string) bool {
		// A direct lease moved aside: still the one judged (same nonce, times
		// and released state), else it is a successor's and must not go.
		raw, err := ptReadLeaseFile(moved)
		if err != nil {
			return false
		}
		got := ptParseLeaseOwner(raw)
		return got != nil && got.Nonce == owner.Nonce && got.Created == owner.Created &&
			got.Expires == owner.Expires && got.Reuse == owner.Reuse && got.Released == owner.Released
	})
}

// acquire is LeaseLock.acquire.
func (l *Lease) Acquire() bool {
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o777); err != nil {
		return false
	}
	wait := l.AcquireTimeout
	if l.Deadline != nil {
		wait = min(wait, l.Deadline())
	}
	stop := time.Now().Add(time.Duration(wait * float64(time.Second)))
	if l.osLock {
		// OS lock first, then the lease: every new holder takes them in this
		// order. Busy past the wait: given up before the lease file is touched.
		// An unusable lock file (nil, not busy) leaves the lease alone in
		// charge, which still excludes every holder as it did in 6.0.
		lk, busy := OSLockTake(l.Path+".lock", time.Until(stop))
		if busy {
			return false
		}
		l.Held = lk
	}
	// legacy lease: drop after 6.1 (for an osLock lease; for the others the
	// lease file is the whole lock).
	if l.acquireLease(stop) {
		return true
	}
	l.Held.Release()
	l.Held = nil
	return false
}

// acquireLease is the lease-file half of acquire, waiting until stop.
func (l *Lease) acquireLease(stop time.Time) bool {
	for {
		switch l.TryCreate() {
		case 1:
			return true
		case -1:
			return false
		}
		if l.reclaimIfExpired() {
			// Retry once even with a zero timeout; lost again: keep waiting.
			if r := l.TryCreate(); r != 0 {
				return r == 1
			}
		}
		if !time.Now().Before(stop) {
			return false
		}
		remaining := time.Until(stop)
		time.Sleep(min(remaining, time.Duration((0.004+mrand.Float64()*0.008)*float64(time.Second))))
	}
}

// release is LeaseLock.release; an osLock lease frees its OS lock after the
// lease file.
func (l *Lease) Release() {
	defer func() {
		l.Held.Release()
		l.Held = nil
	}()
	if !l.Acquired {
		return
	}
	if l.direct {
		l.releaseDirect()
		return
	}
	defer func() {
		_ = os.Remove(l.Owner)
		l.Acquired = false
	}()
	// Python re-reads the owner file it wrote; its bytes are the metadata
	// tryCreate kept (only this process writes the candidate file), so the
	// nonce matches and the offset is found without a read (on Windows a
	// read of a just-written file waits for the antivirus rescan).
	marker := []byte(`"released":0`)
	off := bytes.Index(l.written, marker)
	if off < 0 {
		return
	}
	f, err := os.OpenFile(l.Owner, os.O_WRONLY, 0)
	if err != nil {
		return
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("1"), int64(off+len(marker)-1)); err == nil && !l.osLockHeld() {
		_ = f.Sync()
	}
}

// osLockHeld: this lease holds its OS lock, which is what excludes 6.1+
// holders; the lease file then needs no FlushFileBuffers. Sync only matters
// after a power cut or OS crash (other processes read the same cache), and
// then a lease whose bytes never reached the disk reads as malformed (empty
// or zeros) and is reclaimed by reclaimIfExpired once its mtime is 0.25 s old,
// and a lost "released" flip leaves a lease that expired long before the
// machine came back. A lease without the OS lock (NewPtLease, or an unusable
// lock file) keeps the Sync: there the lease file is the whole lock.
func (l *Lease) osLockHeld() bool { return l.osLock && l.Held != nil }
