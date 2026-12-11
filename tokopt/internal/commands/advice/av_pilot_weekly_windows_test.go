//go:build windows

package advice

import (
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The pilot report's weekly-limit figure matches the dashboard card (weekly_limit_card.js):
// upstream tests/test_pilot_report_weekly_limit.py.
func TestPilotWeeklyLimitMatchesCard(t *testing.T) {
	data := pyx.JsonObj{
		{K: "overall_headline", V: pyx.JsonObj{{K: "usd", V: 800.0}}},
		{K: "since_install", V: pyx.JsonObj{{K: "install_date", V: "2026-03-03"}, {K: "total_usd", V: 100.0}, {K: "spend_usd", V: 10000.0}}},
	}
	w, ok := avPilotWeeklyLimit(data).(pyx.JsonObj)
	if !ok {
		t.Fatal("expected a weekly figure")
	}
	if got := collect.ColGet(w, "label"); got != "+13 hours" {
		t.Errorf("label = %v, want +13 hours", got)
	}
	if got := collect.ColGet(w, "pct"); got != int64(8) {
		t.Errorf("pct = %#v, want 8", got)
	}
	report := pyx.JsonObj{{K: "version", V: "x"}, {K: "weekly_limit", V: w}}
	text := strings.Join(avPilotRender(report), "\n")
	want := "Weekly limit since install: +13 hours of work in every weekly limit (about +8% more work, estimated)"
	if !strings.Contains(text, want) || strings.Contains(text, "not measured yet") {
		t.Errorf("render:\n%s", text)
	}

	// No headline: the since-install total is used.
	w2, _ := avPilotWeeklyLimit(pyx.JsonObj{{K: "since_install", V: pyx.JsonObj{{K: "total_usd", V: 800.0}, {K: "spend_usd", V: 10000.0}}}}).(pyx.JsonObj)
	if collect.ColGet(w2, "label") != "+13 hours" {
		t.Errorf("fallback label = %v", collect.ColGet(w2, "label"))
	}

	// Days with one decimal, JS rounding (floor(x+0.5)), singular at exactly one.
	w3, _ := avPilotWeeklyLimit(pyx.JsonObj{{K: "since_install", V: pyx.JsonObj{{K: "total_usd", V: 2500.0}, {K: "spend_usd", V: 10000.0}}}}).(pyx.JsonObj)
	if collect.ColGet(w3, "label") != "+1.8 days" || collect.ColGet(w3, "pct") != int64(25) {
		t.Errorf("days figure = %v / %v", collect.ColGet(w3, "label"), collect.ColGet(w3, "pct"))
	}
	w4, _ := avPilotWeeklyLimit(pyx.JsonObj{{K: "since_install", V: pyx.JsonObj{{K: "total_usd", V: 1.0}, {K: "spend_usd", V: 150.0}}}}).(pyx.JsonObj)
	if collect.ColGet(w4, "label") != "+1 hour" {
		t.Errorf("singular = %v", collect.ColGet(w4, "label"))
	}

	for _, si := range []pyx.JsonObj{
		{{K: "total_usd", V: 0.0}, {K: "spend_usd", V: 10000.0}},
		{{K: "total_usd", V: 800.0}, {K: "spend_usd", V: 0.0}},
		{{K: "total_usd", V: 800.0}},
		{{K: "spend_usd", V: 10000.0}},
		{{K: "total_usd", V: 5.0}, {K: "spend_usd", V: 10000.0}},
	} {
		if v := avPilotWeeklyLimit(pyx.JsonObj{{K: "since_install", V: si}}); v != nil {
			t.Errorf("%v: want None, got %v", si, v)
		}
	}
}
