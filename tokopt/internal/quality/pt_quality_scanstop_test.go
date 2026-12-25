package quality

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// A scan that ran out of time gives nothing to write, so the last score stays,
// and the counters go on from where they were.
func TestStoppedScanKeepsTheLastState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	const rows = `{"type":"user","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"Fix the parser"}}
{"type":"assistant","timestamp":"2026-12-08T10:00:02Z","message":{"usage":{"input_tokens":10},"content":[{"type":"text","text":"Fixed."}]}}
`
	if err := os.WriteFile(path, []byte(rows), 0o600); err != nil {
		t.Fatal(err)
	}
	e := ptQMemoEnv(t, nil)
	prev, err := pyx.Loads(pyx.Dumps(statusTelemetryRaw(e, path, nil), true, false))
	if err != nil {
		t.Fatal(err)
	}

	e.ScanUntil = time.Now().Add(-time.Second)
	if plan := PlanQualityCacheBody(e, path, filepath.Join(t.TempDir(), "quality-cache-s.json")); plan != nil {
		t.Errorf("a stopped scan planned a write: %s", pyx.Dumps(plan.Result, true, false))
	}
	if got := statusTelemetryRaw(e, path, prev); pyx.Dumps(got, true, false) != pyx.Dumps(prev, true, false) {
		t.Errorf("telemetry = %s", pyx.Dumps(got, true, false))
	}
	// Nothing of the stop is remembered.
	e.ScanUntil = time.Time{}
	if qd, reason := ParseJSONLForQualityRaw(e, path, nil); qd == nil || len(qd.Messages) == 0 {
		t.Errorf("after a stop: %v %q", qd, reason)
	}
}
