package dbcore

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// db_guard.go: the one deferred guard of the dashboard units. A unit's entry
// point defers DbGuard(spec): a hand-off of the reused collect / compute code
// (store.ColFail, store.ColDBFail, fallback) or an emulated Python exception the unit lets
// escape becomes pyx.PtQFail(spec.prefix + reason); every other panic goes on.

// guardKind is a panic payload that a unit's guard translates besides the
// three hand-offs every guard translates (store.ColHandoff, pyx.FallbackErr, store.ColDBError).
type guardKind uint

const (
	gkSvCore  guardKind = 1 << iota // DbSvCoreRaise: "uncaught_<what>"
	gkCache                         // DbCacheRaise: "uncaught_<why>"
	gkSvRoute                       // DbSvRouteRaise: "uncaught_<kind>"
	gkEffect                        // DbEffectRaise: "uncaught_<class>"
	gkRunway                        // DbRunwayExc: "uncaught_<what>"
	gkSvStory                       // DbSvStoryExc: "uncaught_<what>"
	gkDkMod                         // DkModExc: "uncaught_<class>"
	gkCounted                       // ColCtdAbort: "uncaught_counted"
	gkTrends                        // DbTrendsRaise
	gkStruct                        // SsStructRaise
	gkMisc                          // SsMiscAbort
	gkPlan                          // DbPlanRaise
	gkDBError                       // store.ColDBError: "db_error" (every guard translates it)
)

// guardSpec is what one unit's guard translates.
type guardSpec struct {
	prefix string    // the reason prefix, e.g. "db_coach_"
	kinds  guardKind // payloads translated besides the hand-offs
	plain  guardKind // payloads worded "uncaught_exception" instead of their own reason
}

// The units' guards.
var (
	DbCacheGuard   = guardSpec{prefix: "db_cache_"}
	DbDetectGuard  = guardSpec{prefix: "db_detect_"}
	DbEffectGuard  = guardSpec{prefix: "db_effect_"}
	dbPricingGuard = guardSpec{prefix: "db_pricing_"}
	DbCoachGuard   = guardSpec{prefix: "db_coach_", kinds: gkMisc | gkPlan | gkStruct, plain: gkMisc | gkPlan | gkStruct}
	DbTrendsGuard  = guardSpec{prefix: "db_trends_", kinds: gkTrends | gkStruct, plain: gkTrends | gkStruct | gkDBError}
	DbSvCoreGuard  = guardSpec{prefix: "db_sv_core_", kinds: gkSvCore}
	DbSvEstGuard   = guardSpec{prefix: "db_sv_est_", kinds: gkSvCore | gkCache}
	DbSvRouteGuard = guardSpec{prefix: "db_sv_route_", kinds: gkSvCore | gkCache | gkSvRoute}
	DbSvStoryGuard = guardSpec{prefix: "db_sv_story_", kinds: gkSvCore | gkCache | gkSvRoute}
	DbRunwayGuard  = guardSpec{prefix: "db_runway_",
		kinds: gkSvCore | gkCache | gkSvRoute | gkEffect | gkCounted | gkRunway | gkSvStory}
	DbSbarGuard = guardSpec{prefix: "db_sbar_",
		kinds: gkSvCore | gkCache | gkSvRoute | gkSvStory | gkDkMod | gkCounted}
)

// DbGuard is deferred by a unit's entry point (it must be the deferred call
// itself: recover only works there).
func DbGuard(g guardSpec) {
	r := recover()
	if r == nil {
		return
	}
	if why, ok := g.why(r); ok {
		pyx.PtQFail(g.prefix + why)
	}
	panic(r)
}

// why is the hand-off reason of panic payload r (without the prefix), false
// when this guard lets r go on.
func (g guardSpec) why(r any) (string, bool) {
	var k guardKind
	why := "uncaught_exception"
	switch r := r.(type) {
	case store.ColHandoff:
		return ColReasonSlug(r.Why), true
	case pyx.FallbackErr:
		return ColReasonSlug(r.Reason), true
	case store.ColDBError:
		k, why = gkDBError, "db_error"
	case ColCtdAbort:
		k, why = gkCounted, "uncaught_counted"
	case DbSvCoreRaise:
		k, why = gkSvCore, "uncaught_"+ColReasonSlug(r.What)
	case DbCacheRaise:
		k, why = gkCache, "uncaught_"+ColReasonSlug(r.Why)
	case DbSvRouteRaise:
		k, why = gkSvRoute, "uncaught_"+ColReasonSlug(r.Kind)
	case DbEffectRaise:
		k, why = gkEffect, "uncaught_"+ColReasonSlug(r.Class)
	case DbRunwayExc:
		k, why = gkRunway, "uncaught_"+ColReasonSlug(r.What)
	case DbSvStoryExc:
		k, why = gkSvStory, "uncaught_"+ColReasonSlug(r.What)
	case DkModExc:
		k, why = gkDkMod, "uncaught_"+ColReasonSlug(r.Class)
	case DbTrendsRaise:
		k = gkTrends
	case SsStructRaise:
		k = gkStruct
	case SsMiscAbort:
		k = gkMisc
	case DbPlanRaise:
		k = gkPlan
	default:
		return "", false
	}
	if k != gkDBError && g.kinds&k == 0 {
		return "", false
	}
	if g.plain&k != 0 {
		why = "uncaught_exception"
	}
	return why, true
}
