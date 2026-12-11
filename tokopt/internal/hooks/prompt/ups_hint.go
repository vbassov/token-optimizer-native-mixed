package prompt

// ups_hint.go: SessionStore.record_hint_serve for the continuity hint
// (session_store.py 906, hint_paths.normalize_hint_path,
// session_store_spool.hint_epoch): the files a RECOVERED block named are
// queued as one hint_serves spool event, which a later Read credits.

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/preread"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// upsServe is a planned record_hint_serve.
type upsServe struct {
	sid   string // the sanitized session id (the store's name)
	paths []string
	epoch int64
}

// upsPlanServe is the read-only half of record_hint_serve (nil: nothing to record).
func upsPlanServe(snap, sidSafe string, files []string) *upsServe {
	var paths []string
	for _, p := range files {
		if pyx.StripSpace(p) == "" {
			continue
		}
		paths = append(paths, preread.UpsNormalizeHintPath(p))
	}
	if len(paths) == 0 {
		return nil
	}
	if len(paths) > 25 {
		paths = paths[:25]
	}
	s := store.NewPtStore(snap, sidSafe)
	epoch := int64(0)
	if platform.IsFileFollow(s.DbPath) {
		db, ok := platform.SqlConnectRO(s.DbPath, 25*time.Millisecond)
		if !ok {
			pyx.PtQFail("session store that hint_epoch cannot read")
		}
		row, err := db.QueryRow("SELECT value FROM session_meta WHERE key='reset_epoch'")
		db.Close()
		if err != nil {
			pyx.PtQFail("hint_epoch query failed")
		}
		if row != nil {
			n, ok := platform.SqlColInt(row[0])
			if !ok {
				pyx.PtQFail("reset_epoch that int() refuses")
			}
			epoch = n
		}
	}
	return &upsServe{sid: sidSafe, paths: paths, epoch: epoch}
}

// run queues the hint_serves event.
func (v *upsServe) run(snap string) {
	if v == nil {
		return
	}
	s := store.NewPtStore(snap, v.sid)
	defer s.Close()
	list := make([]any, len(v.paths))
	for i, p := range v.paths {
		list[i] = p
	}
	_ = s.Enqueue(pyx.JsonObj{{K: "kind", V: "hint_serves"}, {K: "paths", V: list}, {K: "timestamp", V: platform.PtNow()}, {K: "reset_epoch", V: v.epoch}})
}
