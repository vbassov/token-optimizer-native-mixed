package checkpoint

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// PtSavingsRow is one savings_events row of _log_savings_event, stamped now.
func PtSavingsRow(eventType string, tokens int64, cost float64, sid string, uuid any, detail, model string,
	unjoinable int64, origin string) *store.TrendsRow {
	return &store.TrendsRow{Table: "savings_events",
		Cols: []string{"timestamp", "event_type", "tokens_saved", "cost_saved_usd", "session_id", "session_uuid",
			"detail", "model", "unjoinable", "origin"},
		Vals: []any{pyx.PtPyNowISO(time.Now()), eventType, tokens, cost, sid, uuid, detail, model, unjoinable, origin}}
}
