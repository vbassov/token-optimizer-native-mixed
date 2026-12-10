//go:build windows

package main

import (
	"strings"
	"testing"
)

// The pilot report's weekly-limit figure matches the dashboard card (weekly_limit_card.js):
// upstream tests/test_pilot_report_weekly_limit.py.
func TestPilotWeeklyLimitMatchesCard(t *testing.T) {
	data := jsonObj{
		{"overall_headline", jsonObj{{"usd", 800.0}}},
		{"since_install", jsonObj{{"install_date", "2026-03-03"}, {"total_usd", 100.0}, {"spend_usd", 10000.0}}},
	}
	w, ok := avPilotWeeklyLimit(data).(jsonObj)
	if !ok {
		t.Fatal("expected a weekly figure")
	}
	if got := colGet(w, "label"); got != "+13 hours" {
		t.Errorf("label = %v, want +13 hours", got)
	}
	if got := colGet(w, "pct"); got != int64(8) {
		t.Errorf("pct = %#v, want 8", got)
	}
	report := jsonObj{{"version", "x"}, {"weekly_limit", w}}
	text := strings.Join(avPilotRender(report), "\n")
	want := "Weekly limit since install: +13 hours of work in every weekly limit (about +8% more work, estimated)"
	if !strings.Contains(text, want) || strings.Contains(text, "not measured yet") {
		t.Errorf("render:\n%s", text)
	}

	// No headline: the since-install total is used.
	w2, _ := avPilotWeeklyLimit(jsonObj{{"since_install", jsonObj{{"total_usd", 800.0}, {"spend_usd", 10000.0}}}}).(jsonObj)
	if colGet(w2, "label") != "+13 hours" {
		t.Errorf("fallback label = %v", colGet(w2, "label"))
	}

	// Days with one decimal, JS rounding (floor(x+0.5)), singular at exactly one.
	w3, _ := avPilotWeeklyLimit(jsonObj{{"since_install", jsonObj{{"total_usd", 2500.0}, {"spend_usd", 10000.0}}}}).(jsonObj)
	if colGet(w3, "label") != "+1.8 days" || colGet(w3, "pct") != int64(25) {
		t.Errorf("days figure = %v / %v", colGet(w3, "label"), colGet(w3, "pct"))
	}
	w4, _ := avPilotWeeklyLimit(jsonObj{{"since_install", jsonObj{{"total_usd", 1.0}, {"spend_usd", 150.0}}}}).(jsonObj)
	if colGet(w4, "label") != "+1 hour" {
		t.Errorf("singular = %v", colGet(w4, "label"))
	}

	for _, si := range []jsonObj{
		{{"total_usd", 0.0}, {"spend_usd", 10000.0}},
		{{"total_usd", 800.0}, {"spend_usd", 0.0}},
		{{"total_usd", 800.0}},
		{{"spend_usd", 10000.0}},
		{{"total_usd", 5.0}, {"spend_usd", 10000.0}},
	} {
		if v := avPilotWeeklyLimit(jsonObj{{"since_install", si}}); v != nil {
			t.Errorf("%v: want None, got %v", si, v)
		}
	}
}
