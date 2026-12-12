package keepwarm

// col_ctx.go (P2): the `tokopt compute` context built natively, in place of
// native_compute._write_ctx (native_compute.py:111-193): rate cards per model
// string (col_ctx_price.go), the installed skills sessions._resolve_installed_skill
// reads (the skills half of audit.measure_components, audit.py:762-860, with
// runtime._skill_scan_dirs / _project_claude_dir, runtime.py:766-806), and the
// UTC-offset table of native_compute._tz_table built from Go's time.Local
// (Windows: GetTimeZoneInformation, the current rule for every year, as the
// C runtime's localtime does), or from the C runtime's own reading of TZ when
// that is set (platform.ColTZWall, mt_crttz_windows.go).
//
// One context per process (collect is one process): cards are added for the
// model strings transcript.ComputeSession asks for, and transcript.ComputeCtx.prepare re-run.

import (
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// colCtxState is the process's context and what it was built from.
//
// Several goroutines compute transcripts at once (the prefetch of
// ledger.ColPrefetch), so the state is shared under mu: a context handed out
// is never changed again; adding cards makes a new one (WithModels).
type colCtxState struct {
	e      *store.ColEnv
	key    colCtxKey
	Tier   string
	mu     sync.Mutex
	ctx    *transcript.ComputeCtx
	cards  prices.ColPrices // PRICING_TIERS, loaded on the first card
	loaded bool
}

// colCtxKey is what the context is built from: the environment (lookup,
// claude dir, cwd, clock) every input reads. Copies of a ColEnv share it, so
// they share the context and the cards it has learned; keying on the ColEnv
// pointer rebuilt it for each copy and sent sessions back for need_models runs.
type colCtxKey struct {
	env            *platform.Env
	claudeDir, cwd string
	now            time.Time
}

func colCtxKeyOf(e *store.ColEnv) colCtxKey {
	if e.Env == nil {
		return colCtxKey{}
	}
	return colCtxKey{e.Env, e.ClaudeDir, e.Cwd, e.Now}
}

var (
	colCtxMu  sync.Mutex
	colCtxCur *colCtxState
)

func (s *colCtxState) Prices() prices.ColPrices {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pricesLocked()
}

func (s *colCtxState) pricesLocked() prices.ColPrices {
	if !s.loaded {
		s.cards = prices.ColLoadPrices(s.e)
		s.loaded = true
	}
	return s.cards
}

// ColCtxFor is the context state of e (built on first use).
func ColCtxFor(e *store.ColEnv) *colCtxState {
	colCtxMu.Lock()
	defer colCtxMu.Unlock()
	key := colCtxKeyOf(e)
	if colCtxCur != nil && (colCtxCur.e == e || (key.env != nil && colCtxCur.key == key)) {
		return colCtxCur
	}
	wall := platform.ColTZWall(e.LookupEnv("TZ")) // a TZ the C runtime reads itself
	s := &colCtxState{e: e, key: key, Tier: quality.PricingTier(e.Env)}
	ctx := &transcript.ComputeCtx{V: 1, Models: map[string]*transcript.PriceCard{}}
	ctx.Skills.OK, ctx.Skills.Names, ctx.Skills.NameToDir = quality.ColScanSkills(e)
	ctx.TZ, ctx.TZMax = colTZTable(wall, e.Now)
	ctx.Prepare()
	s.ctx = ctx
	colCtxCur = s
	return s
}

// ColBuildComputeCtx is the context for e with cards for models (added to
// the cards it already has).
func ColBuildComputeCtx(e *store.ColEnv, models []string) *transcript.ComputeCtx {
	s := ColCtxFor(e)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ctx = s.ctx.WithModels(models, func(m string) *transcript.PriceCard { return s.pricesLocked().Card(m, s.Tier) })
	return s.ctx
}

// ---- time zone ------------------------------------------------------------------

// colTZTable is native_compute._tz_table() at now: [first second, UTC offset]
// from 2015-01-01 UTC, stepping one day and bisecting each change. wall is
// platform.ColTZWall's local time for a TZ the C runtime reads itself; nil is Go's
// time.Local (TZ unset or empty: the Windows zone the C runtime asks for).
func colTZTable(wall func(int64) int64, now time.Time) ([][2]int64, int64) {
	offset := func(t int64) int64 {
		if wall != nil {
			return wall(t) - t
		}
		_, o := time.Unix(t, 0).In(time.Local).Zone()
		return int64(o)
	}
	start := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	end := (ColFloorDiv(now.Unix(), 86400) + 401) * 86400
	t, cur := start, offset(start)
	table := [][2]int64{{start, cur}}
	for t < end {
		nxt := t + 86400
		if o := offset(nxt); o != cur {
			lo, hi := t, nxt
			for hi-lo > 1 {
				mid := ColFloorDiv(lo+hi, 2)
				if offset(mid) == cur {
					lo = mid
				} else {
					hi = mid
				}
			}
			table = append(table, [2]int64{hi, o})
			cur = o
		}
		t = nxt
	}
	return table, end
}

func ColFloorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// ---- installed skills -------------------------------------------------------------
