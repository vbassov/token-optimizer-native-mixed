package quality

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The telemetry keeps one ring entry per reply (the records of one message id
// collapse into the last), sees the drop of a compaction, carries the ring to
// the next incremental read, and turn_cost prices the session model with the
// rhythm of the recent calls.
func TestTurnCostFromTelemetry(t *testing.T) {
	ptQLineMemoReset()
	t.Cleanup(ptQLineMemoReset)
	var b strings.Builder
	rec := func(sec int, id string, ctx, out int) {
		fmt.Fprintf(&b, `{"type":"assistant","timestamp":"2026-12-08T10:%02d:%02dZ","message":{"id":%q,"model":"claude-opus-4-5","usage":{"input_tokens":0,"cache_read_input_tokens":%d,"cache_creation_input_tokens":0,"output_tokens":%d},"content":[]}}`+"\n",
			sec/60, sec%60, id, ctx, out)
	}
	rec(0, "m1", 400_000, 10)
	rec(0, "m1", 400_000, 300) // the same reply, streamed further
	rec(30, "m2", 420_000, 100)
	rec(60, "m3", 50_000, 200) // after a compaction
	rec(90, "m4", 60_000, 400)
	path := filepath.Join(t.TempDir(), "s.jsonl")
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	// No plugin root here: the built-in rates, without pricing/prices.json.
	e := ptQMemoEnv(t, map[string]string{"TOKEN_OPTIMIZER_PRICES_FILE": filepath.Join(t.TempDir(), "none.json")})
	tel := statusTelemetryRaw(e, path, nil)
	ring := ptQCallRingOf(pyx.DictGetOr(tel, "_calls", nil))
	if len(ring) != 4 || ring[0].outp != 300 || ring[3].ctx != 60_000 {
		t.Fatalf("ring = %+v", ring)
	}
	if got := ptQNumOrZero(pyx.DictGetOr(tel, "post_compact_ctx", nil)); got != 50_000 {
		t.Fatalf("post_compact_ctx = %d", got)
	}

	// An incremental read adds to the carried ring.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	b.Reset()
	rec(120, "m5", 70_000, 500)
	_, _ = f.WriteString(b.String())
	_ = f.Close()
	ptQLineMemoReset()
	// The stored telemetry comes back from JSON: numbers as json.Number.
	prev, err := pyx.Loads(pyx.Dumps(tel, true, false))
	if err != nil {
		t.Fatal(err)
	}
	tel = statusTelemetryRaw(e, path, prev)
	if ring = ptQCallRingOf(pyx.DictGetOr(tel, "_calls", nil)); len(ring) != 5 || ring[4].ctx != 70_000 {
		t.Fatalf("after the incremental read: %+v", ring)
	}

	tc := ptQTurnCost(e, "claude-opus-4-5", tel)
	if tc == nil {
		t.Fatal("no turn_cost")
	}
	per, _ := pyx.DictGetOr(tc, "per_mtok", nil).(pyx.Dict)
	if cr, _ := pyx.DictGetOr(per, "cache_read", nil).(float64); cr <= 0 {
		t.Fatalf("per_mtok = %v", per)
	}
	// 5 calls in 2 minutes: 2 per minute.
	if v, _ := pyx.DictGetOr(tc, "calls_per_min", nil).(float64); v != 2 {
		t.Fatalf("calls_per_min = %v", v)
	}
	if v := pyx.DictGetOr(tc, "last_ctx", nil); v != int64(70_000) {
		t.Fatalf("last_ctx = %v", v)
	}
	if ptQTurnCost(e, "", tel) != nil {
		t.Fatal("a session without a model is priced")
	}
}
