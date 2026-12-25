package posttool

// pt_invalidate.go: read_cache.handle_invalidate for an edit to a file this
// session has no read-cache row and no first-read marker for (the common
// case): the edit fingerprint goes through the spool and nothing else is
// written. A first-read marker is resolved here when its outcome is exactly
// reproducible (pt_invalidate_marker.go). A file with a row whose refresh is
// not planned, a marker this port cannot judge, a missing file or a path it
// cannot resolve exactly goes to Python.

import (
	"os"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type ptInvalidateJob struct {
	sid      string
	filePath string
	refresh  *ptRefreshJob // nil: no row expected and no refresh plan
	markers  []ptMarkerJob // first-read markers this edit resolves, in Python's order
}

// ptInvalidatePlan: job=nil with ok=true means the handler returns at once.
func ptInvalidatePlan(in map[string]any, snap string) (*ptInvalidateJob, bool) {
	if len(in) == 0 {
		return nil, true
	}
	tool, _ := in["tool_name"].(string)
	switch tool {
	case "Edit", "Write", "MultiEdit", "NotebookEdit":
	default:
		return nil, true
	}
	tiV, present := in["tool_input"]
	if !present {
		return nil, true // {}.get("file_path", "") -> ""
	}
	ti, ok := tiV.(map[string]any)
	if !ok {
		return nil, false // AttributeError: the handler fails with a traceback
	}
	rawV := ti["file_path"]
	if !pyx.PyTruthy(rawV) {
		return nil, true
	}
	raw, ok := rawV.(string)
	if !ok {
		return nil, false
	}
	filePath, ok := platform.ResolveExisting(raw)
	if !ok {
		filePath, ok = PrrResolveMissing(raw) // the file is gone again: resolve() still names it
	}
	if !ok {
		platform.HandOff("edit_path")
		return nil, false
	}
	sid := "unknown"
	for _, k := range []string{"agent_id", "session_id"} {
		if v := in[k]; pyx.PyTruthy(v) {
			s, ok := v.(string)
			if !ok {
				return nil, false
			}
			sid = s
			break
		}
	}
	if !store.PtSessionIDOK(sid) {
		return nil, false
	}
	red, ok := redact.Credentials(filePath, false)
	if !ok {
		return nil, false
	}
	// The read-only look: a first-read marker goes to Python; a row means the
	// refresh path, whose uncertain parts are checked now.
	job := &ptInvalidateJob{sid: sid, filePath: filePath}
	dbPath := store.NewPtStore(snap, sid).DbPath
	if db, exists := platform.SQLConnectRO(dbPath, 50*time.Millisecond); exists {
		defer db.Close()
		row, err := db.QueryRow("SELECT 1 FROM file_reads WHERE file_path = ?", filePath)
		if err != nil {
			return nil, false
		}
		if row != nil {
			rj, ok := RefreshPlan(filePath)
			if !ok {
				platform.HandOff("edit_refresh")
				return nil, false
			}
			rj.tool, rj.input = tool, ti
			rj.id, _ = in["tool_use_id"].(string)
			job.refresh = rj
		}
		// A first-read marker is resolved natively (pt_invalidate_marker.go) when
		// its Python outcome is exactly reproducible, else the edit goes to Python.
		language := func() (string, bool) { return StructureLanguage(filePath) }
		for _, mk := range ptMarkerKinds {
			key := mk.kind + ":" + red
			row, err := db.QueryRow("SELECT value FROM session_meta WHERE key = ?", key)
			if err != nil {
				return nil, false
			}
			if row == nil {
				continue
			}
			out, ok := ptPlanMarker(row[0], language)
			if !ok || (out.action == ptMarkerResolve && !quality.PtCompressionLogSure()) {
				platform.HandOff("edit_first_read_marker")
				return nil, false
			}
			if out.action != ptMarkerNothing {
				if _, ok := redact.Credentials(sid, false); !ok {
					platform.HandOff("edit_first_read_marker")
					return nil, false
				}
				job.markers = append(job.markers, ptMarkerJob{key: key, tier: mk.tier, detail: mk.detail})
			}
		}
	} else if platform.IsFileFollow(dbPath) {
		return nil, false
	}
	return job, true
}

// ptPurgeFileRows drops a file's file_reads and cached_content rows (the
// SessionStore purge of invalidate and refresh) in one transaction: one commit
// instead of two, and never one row without the other. A failing DELETE is
// ignored as before; the other still runs.
func ptPurgeFileRows(db *platform.SQLDB, filePath string) {
	_, _ = db.Exec("DELETE FROM file_reads WHERE file_path = ?", filePath)
	_, _ = db.Exec("DELETE FROM cached_content WHERE file_path = ?", filePath)
	_ = db.Commit()
}

func (j *ptInvalidateJob) run(r *quality.PtRun) {
	if j == nil {
		return
	}
	s := store.NewPtStore(r.Snap, j.sid)
	defer s.Close()
	// snapshot_reset_epoch: get_reset_epoch() or "unavailable" (nil).
	var epoch *int64
	if v, present, err := s.GetMeta("reset_epoch"); err == nil {
		var n int64
		if present && v != nil {
			if x, ok := platform.SQLColInt(v); ok {
				n = x
			}
		}
		epoch = &n
	}
	_ = s.Enqueue(pyx.Dict{{K: "kind", V: "file_edit"}, {K: "fingerprint", V: analytics.PtSHA256Hex(j.filePath)}})
	// _resolve_first_read_shadow_on_edit: two redactions of the path, then the
	// shadow and the active marker (pt_invalidate_marker.go).
	r.RedactStatus()
	db, err := s.Connect()
	if err != nil {
		return
	}
	j.resolveMarkers(r, s, db)
	purge := func() { ptPurgeFileRows(db, j.filePath) }
	row, err := db.QueryRowMap("SELECT * FROM file_reads WHERE file_path = ?", j.filePath)
	if err != nil {
		purge()
		return
	}
	if _, err := os.Stat(j.filePath); err != nil {
		purge() // the file vanished: Python purges both rows
		return
	}
	if row == nil {
		return // never read before: the first read will cache it
	}
	if j.refresh == nil {
		return // not planned (see ptInvalidatePlan): left as it was
	}
	j.refresh.run(s, db, j.filePath, row, epoch)
}
