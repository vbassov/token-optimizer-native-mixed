package main

// hook_cache.go: a stat-keyed cache of the sourceDigest a release copy is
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
	"sort"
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
	dir, ok := hookStateDir()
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

// hookCacheSave writes the cache back when an entry changed (best effort).
func hookCacheSave() {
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
	tmp, err := os.CreateTemp(filepath.Dir(p), ".hash-cache-*.tmp")
	if err != nil {
		return
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr != nil || cerr != nil || os.Chmod(tmp.Name(), 0o600) != nil || os.Rename(tmp.Name(), p) != nil {
		_ = os.Remove(tmp.Name())
	}
}

func hookCacheable(st os.FileInfo) bool {
	return time.Since(st.ModTime()) > 2*time.Second
}

// cachedSourceDigest is sourceDigest(dir) through the cache: the fingerprint
// is every hashed file's name, size and modification time.
func cachedSourceDigest(dir string) (string, bool) {
	names, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return "", false
	}
	for i, n := range names {
		names[i] = filepath.Base(n)
	}
	names = append(names, "go.mod", "go.sum")
	sort.Strings(names)
	h := sha256.New()
	cacheable := true
	for _, n := range names {
		st, err := os.Stat(filepath.Join(dir, n))
		if err != nil {
			return sourceDigest(dir)
		}
		cacheable = cacheable && hookCacheable(st)
		h.Write([]byte(n + "\x00" + strconv.FormatInt(st.Size(), 10) + "\x00" + strconv.FormatInt(st.ModTime().UnixNano(), 10) + "\x00"))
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
	d, ok := sourceDigest(dir)
	if ok && cacheable {
		hookCacheMu.Lock()
		c.Digests[key] = hookCachedDigest{Fingerprint: fp, Digest: d}
		hookCacheDirty = true
		hookCacheMu.Unlock()
	}
	return d, ok
}
