//go:build windows

package ledger

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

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
		pyx.PtQFail("os.urandom")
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
	if !pyx.PtASCII(string(data)) {
		SsMiscAbortNow()
	}
	if pyx.StripSpace(strings.ReplaceAll(string(data), "\r\n", "\n")) == token {
		_ = os.Remove(lock)
	}
}
