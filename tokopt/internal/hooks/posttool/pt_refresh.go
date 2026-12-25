package posttool

// pt_refresh.go: read_cache.handle_invalidate's refresh path, for an edited
// file the session has a read-cache row for: the row is rewritten with the
// file's new size and mtime (and, in delta mode, its redacted content goes to
// cached_content) under the reset-epoch guard.

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const MaxContentCacheBytes = 50 * 1024

// DeltaEligible is delta_diff.is_delta_eligible.
func DeltaEligible(p string) bool {
	name := strings.ToLower(filepath.Base(p))
	switch name {
	case "makefile", "dockerfile", "gemfile", "rakefile", "procfile", "jenkinsfile", ".gitignore", ".dockerignore":
		return true
	}
	if strings.HasPrefix(name, ".env") {
		return false
	}
	ext := ""
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		ext = name[i:]
	}
	switch ext {
	case ".py", ".js", ".ts", ".jsx", ".tsx", ".rb", ".rs", ".go", ".java", ".kt", ".swift", ".c", ".cpp", ".h", ".hpp",
		".cs", ".php", ".sh", ".bash", ".zsh", ".fish", ".yaml", ".yml", ".toml", ".json", ".xml", ".html", ".css",
		".scss", ".less", ".sql", ".md", ".txt", ".cfg", ".ini", ".vue", ".svelte", ".astro", ".ex", ".exs", ".erl", ".hs",
		".lua", ".r", ".jl", ".dart", ".scala", ".clj", ".tf", ".hcl", ".dockerfile", ".makefile":
		return true
	}
	return false
}

// TextRead is open(p, encoding="utf-8", errors="replace").read() with
// universal newlines; ok=false when the file cannot be read.
func TextRead(p string) (string, os.FileInfo, bool) {
	f, err := os.Open(p)
	if err != nil {
		return "", nil, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", nil, false
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(f); err != nil {
		return "", nil, false
	}
	s := pyx.CmDecodeUTF8Replace(buf.Bytes())
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n"), st, true
}

// ptRefreshJob is the refresh of one existing file_reads row.
type ptRefreshJob struct {
	delta bool
	tool  string         // the edit, to tell it from what a formatter did after it
	input map[string]any // its tool_input
	id    string         // its tool_use_id: a rewind that drops the edit drops this baseline
}

// RefreshPlan: the parts of the refresh that must be certain up front.
func RefreshPlan(filePath string) (*ptRefreshJob, bool) {
	delta, ok := codemap.PtV5Flag("v5_delta_mode", "TOKEN_OPTIMIZER_READ_CACHE_DELTA", true)
	if !ok {
		return nil, false
	}
	if delta && DeltaEligible(filePath) {
		fc, _, ok := TextRead(filePath)
		if !ok {
			if _, err := os.Stat(filePath); err == nil {
				return nil, false
			}
			return &ptRefreshJob{delta: delta}, true // gone: run() drops the row
		}
		if len(fc) <= MaxContentCacheBytes {
			if _, ok := redact.Credentials(fc, false); !ok {
				return nil, false
			}
		}
	}
	return &ptRefreshJob{delta: delta}, true
}

// run is the refresh after get_file_entry returned a row; epoch is what
// snapshot_reset_epoch returned (nil = "unavailable").
func (j *ptRefreshJob) run(s *store.PtStore, db *platform.SQLDB, filePath string, row map[string]any, epoch *int64) {
	purge := func() { ptPurgeFileRows(db, filePath) }
	st, err := os.Stat(filePath)
	if err != nil {
		purge()
		return
	}
	contentHash := row["content_hash"]
	var newFC, newHash string
	haveNew := false
	replType := ""
	if j.delta {
		cached, err := db.QueryRow("SELECT content FROM cached_content WHERE file_path = ?", filePath)
		if err != nil {
			purge()
			return
		}
		if cached != nil {
			if DeltaEligible(filePath) {
				fc, fst, ok := TextRead(filePath)
				if !ok {
					if _, err := os.Stat(filePath); err != nil {
						purge()
						return
					}
				} else {
					st = fst
					// The new content stays a baseline only when the model knows all of
					// it: it held the old one and its edit accounts for every change.
					before, _ := cached[0].(string)
					known := (seenWhole(row["ranges_seen"]) || row["last_replacement_type"] == any(ReplEditRefresh)) &&
						len(fc) <= MaxContentCacheBytes && editExplains(j.tool, j.input, before, fc)
					if known {
						if safe, ok := redact.Credentials(fc, false); ok {
							newFC, newHash, haveNew = safe, analytics.PtSHA256Hex(safe), true
						}
					}
					if !haveNew {
						contentHash = nil
						_, _ = db.Exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
						_ = db.Commit()
					}
				}
			} else {
				contentHash = nil
				_, _ = db.Exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
				_ = db.Commit()
			}
		}
	}
	lastID := row["last_tool_use_id"]
	if j.id != "" {
		lastID = j.id
	}
	now := platform.Now()
	if haveNew {
		contentHash = newHash
		if !s.OverSizeCap() {
			if _, err := db.Exec(`INSERT INTO cached_content (file_path, content, content_hash, cached_at)
               VALUES (?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 content=excluded.content,
                 content_hash=excluded.content_hash,
                 cached_at=excluded.cached_at
            `, filePath, newFC, newHash, platform.Now()); err != nil {
				purge()
				return
			}
			if err := db.Commit(); err != nil {
				purge()
				return
			}
		}
		verify, err := db.QueryRow("SELECT content_hash FROM cached_content WHERE file_path = ?", filePath)
		if err != nil {
			purge()
			return
		}
		if verify == nil || verify[0] != any(newHash) {
			contentHash = nil
			_, _ = db.Exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
			_ = db.Commit()
		} else {
			replType = ReplEditRefresh
		}
	}
	readCount, ok := platform.SQLColInt(row["read_count"])
	if !ok {
		purge()
		return
	}
	// upsert_file_entry(..., expected_reset_epoch=epoch)
	if err := db.Begin("BEGIN IMMEDIATE"); err != nil {
		_ = db.Rollback()
		purge()
		return
	}
	cur, err := db.QueryRow("SELECT value FROM session_meta WHERE key = 'reset_epoch'")
	if err != nil {
		_ = db.Rollback()
		purge()
		return
	}
	var current int64
	if cur != nil && cur[0] != nil {
		n, ok := platform.SQLColInt(cur[0])
		if !ok {
			_ = db.Rollback()
			return
		}
		current = n
	}
	if epoch == nil || current != *epoch {
		_ = db.Rollback()
		return
	}
	if _, err := db.Exec(`INSERT INTO file_reads
               (file_path, mtime_ns, size_bytes, ranges_seen, tokens_est,
                read_count, content_hash, last_access,
                last_replacement_fingerprint, last_replacement_type,
                repeat_replacement_count, last_structure_reason,
                last_structure_confidence, last_tool_use_id, delta_debit_tokens)
               VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
               ON CONFLICT(file_path) DO UPDATE SET
                 mtime_ns=excluded.mtime_ns,
                 size_bytes=excluded.size_bytes,
                 ranges_seen=excluded.ranges_seen,
                 tokens_est=excluded.tokens_est,
                 read_count=excluded.read_count,
                 content_hash=excluded.content_hash,
                 last_access=excluded.last_access,
                 last_replacement_fingerprint=excluded.last_replacement_fingerprint,
                 last_replacement_type=excluded.last_replacement_type,
                 repeat_replacement_count=excluded.repeat_replacement_count,
                 last_structure_reason=excluded.last_structure_reason,
                 last_structure_confidence=excluded.last_structure_confidence,
                 last_tool_use_id=excluded.last_tool_use_id,
                 delta_debit_tokens=excluded.delta_debit_tokens
            `, filePath, st.ModTime().UnixNano(), st.Size(), "[]", codemap.PtTokensFromBytes(st.Size()), readCount,
		contentHash, now, "", replType, int64(0), "", 0.0, lastID, int64(0)); err != nil {
		_ = db.Rollback()
		purge()
		return
	}
	if err := db.Commit(); err != nil {
		_ = db.Rollback()
		purge()
	}
}
