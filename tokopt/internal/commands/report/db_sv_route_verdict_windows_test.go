//go:build windows

package report

import (
	"math"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// A before/after direction is claimed only when messages and API calls are both covered
// and agree: same sign, within 10% of the larger (upstream 340c1932).
func TestBeforeAfterAgreementRule(t *testing.T) {
	pool := func(lead float64, cross *float64) *analytics.DbSvRoutePool {
		p := &analytics.DbSvRoutePool{Unit: "message", Transformation: lead}
		if cross != nil {
			p.Cross = &analytics.DbSvRouteCross{Unit: "api_call", T: *cross}
		}
		return p
	}
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		name string
		p    *analytics.DbSvRoutePool
		want string
	}{
		{"no pool", nil, "insufficient_coverage"},
		{"one covered unit", pool(100, nil), "insufficient_coverage"},
		{"agree", pool(100, f(95)), ""},
		{"exactly 10% apart", pool(100, f(90)), ""},
		{"more than 10% apart", pool(100, f(89)), "methods_disagree"},
		{"opposite directions", pool(100, f(-5)), "methods_disagree"},
		{"agreeing regression", pool(-100, f(-95)), ""},
		{"not finite", pool(math.NaN(), f(1)), "methods_disagree"},
	} {
		if got := analytics.DbSvRouteVerdictState(c.p); got != c.want {
			t.Errorf("%s: state %q, want %q", c.name, got, c.want)
		}
	}

	// The payload reader applies the same rule: no cross-check is no verdict.
	if rpSvCrosscheck(pyx.JsonObj{{K: "transformation_usd", V: 100.0}, {K: "crosscheck", V: nil}}) {
		t.Error("payload without a cross-check was taken as agreement")
	}
	if !rpSvCrosscheck(pyx.JsonObj{{K: "transformation_usd", V: 100.0}, {K: "crosscheck", V: pyx.JsonObj{{K: "transformation_usd", V: 95.0}}}}) {
		t.Error("agreeing payload rejected")
	}
}

// Message counts can lead only when every session has one and at most 5% of the
// tokens sit on days with none.
func TestMessagesComplete(t *testing.T) {
	arm := func(messages, sessions int64, unmessaged float64) pyx.JsonObj {
		return pyx.JsonObj{{K: "messages", V: messages}, {K: "sessions", V: sessions}, {K: "tokens", V: 1000.0}, {K: "unmessaged_tokens", V: unmessaged}}
	}
	for _, c := range []struct {
		arm  pyx.JsonObj
		want bool
	}{
		{arm(10, 10, 50), true},
		{arm(10, 10, 51), false},
		{arm(9, 10, 0), false},
		{arm(0, 0, 0), false},
	} {
		if got := collect.ColMessagesComplete(c.arm); got != c.want {
			t.Errorf("%v: %v, want %v", c.arm, got, c.want)
		}
	}
}
