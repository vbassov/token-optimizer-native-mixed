package platform

// hook_cache.go: a stat-keyed cache of the SourceDigest a release copy is
// matched against on every hook call. An entry is used only when every hashed
// file's name, size and modification time match what was hashed; anything else
// recomputes. Files modified in the last two seconds are never cached (a
// same-size rewrite within one mtime tick would look unchanged). The cache
// lives with the hand-off logs and is trusted only under the privateFile
// check.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

type hookHashCache struct {
	Digests map[string]hookCachedDigest `json:"digests"`
}

type hookCachedDigest struct {
	Fingerprint string `json:"fingerprint"`
	Digest      string `json:"digest"`
}

var (
	hookCacheMu    sync.Mutex
	hookCacheData  *hookHashCache
	hookCacheDirty bool
)

func hookCachePath() (string, bool) {
	dir, ok := HookStateDir()
	if !ok {
		return "", false
	}
	return filepath.Join(dir, "hash-cache-v1.json"), true
}

// hookCacheLoad returns the cache (empty when absent, unreadable or not private).
func hookCacheLoad() *hookHashCache {
	if hookCacheData != nil {
		return hookCacheData
	}
	c := &hookHashCache{Digests: map[string]hookCachedDigest{}}
	hookCacheData = c
	p, ok := hookCachePath()
	if !ok {
		return c
	}
	st, err := os.Lstat(p)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 1<<20 || !privateFile(p, st) {
		return c
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return c
	}
	var loaded hookHashCache
	if json.Unmarshal(data, &loaded) == nil && loaded.Digests != nil {
		c.Digests = loaded.Digests
	}
	return c
}

// HookCacheSave writes the cache back when an entry changed (best effort).
func HookCacheSave() {
	hookCacheMu.Lock()
	defer hookCacheMu.Unlock()
	if !hookCacheDirty || hookCacheData == nil {
		return
	}
	hookCacheDirty = false
	p, ok := hookCachePath()
	if !ok {
		return
	}
	data, err := json.Marshal(hookCacheData)
	if err != nil || os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	_ = WriteFileAtomic(p, data, 0o600)
}

func hookCacheable(st os.FileInfo) bool {
	return time.Since(st.ModTime()) > 2*time.Second
}

// hookListingTrusted is how old a file's listed modification time must be
// for CachedSourceDigest to take its size and time from the directory listing.
// NTFS refreshes a directory entry's copy of them lazily (when a writing handle
// closes; for a hard link's other names, when opened through them), so a file
// still being written can list stale values. Files written in the last ten
// minutes are the ones that may still be in flux (an install, extract or
// checkout writing the tree, a writer that reopens a file, an antivirus-slowed
// copy): they are os.Stat'ed, which reads the file's own record. Older ones
// are the ~780 untouched files of a settled tree, whose os.Stat cost ~40 ms per
// hook; the extra cost lands only in the ten minutes after files change. A
// time in the future (clock skew) counts as recent. Not covered: a file
// untouched for longer, open for writing right now, lists its old values
// until the handle closes (measured); the fingerprint then changes and the
// digest is recomputed, so that staleness ends with the write.
const hookListingTrusted = 10 * time.Minute

// CachedSourceDigest is SourceDigest(dir) through the cache: the fingerprint
// is every hashed file's name, size and modification time. The walk's
// DirEntry.Info supplies them (it lists regular files only, so this is what
// os.Stat would say once the listing is current); go.mod and go.sum, added
// outside the walk, and files listed as modified in the last
// hookListingTrusted are os.Stat'ed. For an unchanged file both give the same
// values, so the fingerprint bytes do not depend on which one was used.
func CachedSourceDigest(dir string) (string, bool) {
	inputs, ok := sourceDigestWalk(dir, true)
	if !ok {
		return "", false
	}
	h := sha256.New()
	cacheable := true
	buf := make([]byte, 0, 128)
	now := time.Now()
	for _, in := range inputs {
		st := in.info
		if st == nil || now.Sub(st.ModTime()) < hookListingTrusted {
			var err error
			if st, err = os.Stat(filepath.Join(dir, filepath.FromSlash(in.rel))); err != nil {
				return SourceDigest(dir)
			}
		}
		cacheable = cacheable && hookCacheable(st)
		buf = append(buf[:0], in.rel...)
		buf = append(buf, 0)
		buf = strconv.AppendInt(buf, st.Size(), 10)
		buf = append(buf, 0)
		buf = strconv.AppendInt(buf, st.ModTime().UnixNano(), 10)
		buf = append(buf, 0)
		h.Write(buf)
	}
	fp := hex.EncodeToString(h.Sum(nil))
	key, _ := filepath.Abs(dir)
	hookCacheMu.Lock()
	c := hookCacheLoad()
	e, hit := c.Digests[key]
	hookCacheMu.Unlock()
	if hit && e.Fingerprint == fp {
		return e.Digest, true
	}
	d, ok := SourceDigest(dir)
	if ok && cacheable {
		hookCacheMu.Lock()
		c.Digests[key] = hookCachedDigest{Fingerprint: fp, Digest: d}
		hookCacheDirty = true
		hookCacheMu.Unlock()
	}
	return d, ok
}
