//go:build windows

package main

import (
	"math"
	"testing"
)

// A before/after direction is claimed only when messages and API calls are both covered
// and agree: same sign, within 10% of the larger (upstream 340c1932).
func TestBeforeAfterAgreementRule(t *testing.T) {
	pool := func(lead float64, cross *float64) *dbSvRoutePool {
		p := &dbSvRoutePool{unit: "message", transformation: lead}
		if cross != nil {
			p.cross = &dbSvRouteCross{"api_call", *cross}
		}
		return p
	}
	f := func(v float64) *float64 { return &v }
	for _, c := range []struct {
		name string
		p    *dbSvRoutePool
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
		if got := dbSvRouteVerdictState(c.p); got != c.want {
			t.Errorf("%s: state %q, want %q", c.name, got, c.want)
		}
	}

	// The payload reader applies the same rule: no cross-check is no verdict.
	if rpSvCrosscheck(jsonObj{{"transformation_usd", 100.0}, {"crosscheck", nil}}) {
		t.Error("payload without a cross-check was taken as agreement")
	}
	if !rpSvCrosscheck(jsonObj{{"transformation_usd", 100.0}, {"crosscheck", jsonObj{{"transformation_usd", 95.0}}}}) {
		t.Error("agreeing payload rejected")
	}
}

// Message counts can lead only when every session has one and at most 5% of the
// tokens sit on days with none.
func TestMessagesComplete(t *testing.T) {
	arm := func(messages, sessions int64, unmessaged float64) jsonObj {
		return jsonObj{{"messages", messages}, {"sessions", sessions}, {"tokens", 1000.0}, {"unmessaged_tokens", unmessaged}}
	}
	for _, c := range []struct {
		arm  jsonObj
		want bool
	}{
		{arm(10, 10, 50), true},
		{arm(10, 10, 51), false},
		{arm(9, 10, 0), false},
		{arm(0, 0, 0), false},
	} {
		if got := colMessagesComplete(c.arm); got != c.want {
			t.Errorf("%v: %v, want %v", c.arm, got, c.want)
		}
	}
}
