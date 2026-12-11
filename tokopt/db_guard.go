package main

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// db_guard.go: the one deferred guard of the dashboard units. A unit's entry
// point defers dbGuard(spec): a hand-off of the reused collect / compute code
// (store.ColFail, store.ColDBFail, fallback) or an emulated Python exception the unit lets
// escape becomes pyx.PtQFail(spec.prefix + reason); every other panic goes on.

// guardKind is a panic payload that a unit's guard translates besides the
// three hand-offs every guard translates (store.ColHandoff, pyx.FallbackErr, store.ColDBError).
type guardKind uint

const (
	gkSvCore  guardKind = 1 << iota // dbSvCoreRaise: "uncaught_<what>"
	gkCache                         // dbCacheRaise: "uncaught_<why>"
	gkSvRoute                       // dbSvRouteRaise: "uncaught_<kind>"
	gkEffect                        // dbEffectRaise: "uncaught_<class>"
	gkRunway                        // dbRunwayExc: "uncaught_<what>"
	gkSvStory                       // dbSvStoryExc: "uncaught_<what>"
	gkDkMod                         // dkModExc: "uncaught_<class>"
	gkCounted                       // colCtdAbort: "uncaught_counted"
	gkTrends                        // dbTrendsRaise
	gkStruct                        // ssStructRaise
	gkMisc                          // ssMiscAbort
	gkPlan                          // dbPlanRaise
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
	dbCacheGuard   = guardSpec{prefix: "db_cache_"}
	dbDetectGuard  = guardSpec{prefix: "db_detect_"}
	dbEffectGuard  = guardSpec{prefix: "db_effect_"}
	dbPricingGuard = guardSpec{prefix: "db_pricing_"}
	dbCoachGuard   = guardSpec{prefix: "db_coach_", kinds: gkMisc | gkPlan | gkStruct, plain: gkMisc | gkPlan | gkStruct}
	dbTrendsGuard  = guardSpec{prefix: "db_trends_", kinds: gkTrends | gkStruct, plain: gkTrends | gkStruct | gkDBError}
	dbSvCoreGuard  = guardSpec{prefix: "db_sv_core_", kinds: gkSvCore}
	dbSvEstGuard   = guardSpec{prefix: "db_sv_est_", kinds: gkSvCore | gkCache}
	dbSvRouteGuard = guardSpec{prefix: "db_sv_route_", kinds: gkSvCore | gkCache | gkSvRoute}
	dbSvStoryGuard = guardSpec{prefix: "db_sv_story_", kinds: gkSvCore | gkCache | gkSvRoute}
	dbRunwayGuard  = guardSpec{prefix: "db_runway_",
		kinds: gkSvCore | gkCache | gkSvRoute | gkEffect | gkCounted | gkRunway | gkSvStory}
	dbSbarGuard = guardSpec{prefix: "db_sbar_",
		kinds: gkSvCore | gkCache | gkSvRoute | gkSvStory | gkDkMod | gkCounted}
)

// dbGuard is deferred by a unit's entry point (it must be the deferred call
// itself: recover only works there).
func dbGuard(g guardSpec) {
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
		return colReasonSlug(r.Why), true
	case pyx.FallbackErr:
		return colReasonSlug(r.Reason), true
	case store.ColDBError:
		k, why = gkDBError, "db_error"
	case colCtdAbort:
		k, why = gkCounted, "uncaught_counted"
	case dbSvCoreRaise:
		k, why = gkSvCore, "uncaught_"+colReasonSlug(r.what)
	case dbCacheRaise:
		k, why = gkCache, "uncaught_"+colReasonSlug(r.why)
	case dbSvRouteRaise:
		k, why = gkSvRoute, "uncaught_"+colReasonSlug(r.kind)
	case dbEffectRaise:
		k, why = gkEffect, "uncaught_"+colReasonSlug(r.class)
	case dbRunwayExc:
		k, why = gkRunway, "uncaught_"+colReasonSlug(r.what)
	case dbSvStoryExc:
		k, why = gkSvStory, "uncaught_"+colReasonSlug(r.what)
	case dkModExc:
		k, why = gkDkMod, "uncaught_"+colReasonSlug(r.class)
	case dbTrendsRaise:
		k = gkTrends
	case ssStructRaise:
		k = gkStruct
	case ssMiscAbort:
		k = gkMisc
	case dbPlanRaise:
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
