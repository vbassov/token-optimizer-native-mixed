package checkpoint

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// Budget is _runner_budget(default, hint): the fair share (seconds) of the
// shared deadline for the subcommand starting now. hint < 0 is None.
func Budget(c *settings.SsCtx, def float64, hint int) float64 {
	if hint >= 0 {
		c.Pending = hint
	}
	c.Pending = max(0, c.Pending-1)
	if c.Dl == nil {
		return def
	}
	remaining := c.Dl.Remaining()
	if remaining <= 0 {
		return 0
	}
	fair := remaining / float64(max(1, c.Pending+1))
	return min(def, max(0.1, fair))
}

// Source is hook_input.get("source"): present reports the key's presence.
func Source(c *settings.SsCtx) (v any, present bool) {
	v, present = c.In["source"]
	return
}

// strLower is str(x or "").strip().lower() for the payload values the port can
// read exactly: absent / null / "" / a string. Anything else is refused.
func SsSourceWord(v any) string {
	switch s := v.(type) {
	case nil:
		return ""
	case string:
		if s == "" {
			return ""
		}
		s = pyx.StripSpace(s)
		if !pyx.PtASCII(s) {
			pyx.PtQFail("non-ASCII source")
		}
		return strings.ToLower(s)
	}
	pyx.PtQFail("source of an unusual type")
	return ""
}

// IsCompactStart is _is_compact_start.
func IsCompactStart(c *settings.SsCtx) bool {
	if v, has := c.In["is_compact"]; has && pyx.PyTruthy(v) {
		return true
	}
	v, _ := Source(c)
	return SsSourceWord(v) == "compact"
}

var SsStepCompactRestore settings.SsStep // compact_restore(is_compact=True)

var SsStepClearCompacted settings.SsStep // _clear_resume_dedup_markers + read_cache.handle_clear_compacted

var SsStepNewSession settings.SsStep // marker + compact_restore(new_session_only=True)

// MarkRan is measure._mark_ran_this_session(tag, sid): refresh the marker
// WITHOUT checking it. sid is the payload's value (any type); the port
// reproduces the string / absent cases.
func MarkRan(c *settings.SsCtx, tag string, sid any) {
	var s string
	switch v := sid.(type) {
	case nil:
		return
	case string:
		s = v
	default:
		pyx.PtQFail("session_id of an unusual type")
	}
	p, ok := quality.OnceMarker(c.Env, tag, s)
	if !ok {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o777) != nil {
		return
	}
	_ = os.WriteFile(p, []byte(`{"ts": `+pyx.Itoa64(time.Now().UnixMilli())+`}`), 0o666)
}
