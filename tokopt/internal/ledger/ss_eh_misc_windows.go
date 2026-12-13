//go:build windows

package ledger

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

func SsMiscAbortNow() { panic(dbcore.SsMiscAbort{}) }

// SsMiscBaseEnv is os.environ of the Python hook process.
func SsMiscBaseEnv(c *settings.SsCtx) []string {
	if len(c.Plan.Env) > 0 {
		return append([]string(nil), c.Plan.Env...)
	}
	return os.Environ()
}

// ssMiscRandHex is os.urandom(n).hex().
func ssMiscRandHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		pyx.Fail("os.urandom")
	}
	return hex.EncodeToString(b)
}

// ssMiscReclaimStale is cache_policy._reclaim_stale_lock_file.
func ssMiscReclaimStale(lock string, stale, now float64) bool {
	seen, ok := ssWinStatKey(lock)
	if !ok {
		return true
	}
	if now-float64(seen.mtime)/1e9 < stale {
		return false
	}
	victim := lock + ".stale-" + ssMiscRandHex(6)
	if err := os.Rename(lock, victim); err != nil {
		return os.IsNotExist(err)
	}
	moved, ok := ssWinStatKey(victim)
	ours := ok && moved == seen // samestat + equal st_mtime_ns
	if !ours {
		_ = os.Link(victim, lock)
	}
	_ = os.Remove(victim)
	return ours
}

// SsMiscLockAcquire is _subagent_cache_scan_acquire_lock / _recs_lock_acquire:
// the owner token, or ok=false when the lock is held or unusable.
func SsMiscLockAcquire(lock string, stale, now float64) (string, bool) {
	token := ssMiscRandHex(16)
	if os.MkdirAll(filepath.Dir(lock), 0o777) != nil {
		return "", false
	}
	for range 2 {
		f, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				if !ssMiscReclaimStale(lock, stale, now) {
					return "", false
				}
				continue
			}
			return "", false
		}
		_, werr := f.WriteString(token)
		_ = f.Close()
		if werr != nil {
			return "", false
		}
		return token, true
	}
	return "", false
}

// ssMiscHeartbeatEvery is how often a running job refreshes its lock's mtime:
// well inside the 300 s after which SessionStart takes the lock as stale.
var ssMiscHeartbeatEvery = 60 * time.Second

// ssMiscHeartbeatMax is how long a job's lock is kept fresh at most. A job
// still running after it is taken for hung: its lock goes stale 300 s later
// and SessionStart starts the job again.
var ssMiscHeartbeatMax = 30 * time.Minute

// SsMiscLockHeartbeat keeps the lock fresh while the job that holds token
// runs: every ssMiscHeartbeatEvery its mtime is set to now, as long as it
// still holds token, for at most ssMiscHeartbeatMax. A job slowed down (it
// runs at below-normal priority) is then not taken for a dead one and started
// a second time; a job that died or hung stops refreshing, and its lock goes
// stale as before. The returned stop ends the refreshes and returns once none
// runs any more, so a release after it is never followed by a refresh.
func SsMiscLockHeartbeat(lock, token string) (stop func()) {
	if token == "" {
		return func() {}
	}
	done, exited := make(chan struct{}), make(chan struct{})
	var once sync.Once
	go func() {
		defer close(exited)
		t := time.NewTicker(ssMiscHeartbeatEvery)
		defer t.Stop()
		limit := time.NewTimer(ssMiscHeartbeatMax)
		defer limit.Stop()
		for {
			select {
			case <-done:
				return
			case <-limit.C:
				return // hung: let the lock go stale
			case <-t.C:
				data, err := os.ReadFile(lock)
				if err != nil || pyx.StripSpace(strings.ReplaceAll(string(data), "\r\n", "\n")) != token {
					return // released or taken over: not ours to refresh
				}
				now := time.Now()
				_ = os.Chtimes(lock, now, now)
			}
		}
	}()
	return func() {
		once.Do(func() { close(done) })
		<-exited
	}
}

// SsMiscLockRelease deletes the lock only while it still holds token. A
// non-ASCII lock file raises UnicodeDecodeError out of the helper.
func SsMiscLockRelease(lock, token string) {
	if token == "" {
		return
	}
	data, err := os.ReadFile(lock)
	if err != nil {
		return
	}
	if !pyx.ASCII(string(data)) {
		SsMiscAbortNow()
	}
	if pyx.StripSpace(strings.ReplaceAll(string(data), "\r\n", "\n")) == token {
		_ = os.Remove(lock)
	}
}
