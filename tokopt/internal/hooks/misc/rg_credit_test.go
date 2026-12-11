package hookmisc

// Ported from upstream tests/test_refetch_credit.py (a2fb843c, 02d801e8): a
// blocked re-fetch is credited the preview it displaced, the full result only
// when the host ignored the replacement, never above the archived size, less
// the denial the model reads instead, never below zero. The ledger is a fresh
// database under t.TempDir(); all data is invented.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	rcSID    = "sess1"
	rcKey    = "toolu_fresh"
	rcFull   = int64(5000) // manifest tokens_est
	rcDenial = "Token Optimizer: this exact mcp__x__list call already ran; read the saved copy instead."
)

// rcLedger makes <snap>/trends.db with one archive_verifications row unless
// pointer < 0; verdict "" stays NULL.
func rcLedger(t *testing.T, pointer int64, verdict string) string {
	t.Helper()
	snap := t.TempDir()
	if pointer < 0 {
		return snap
	}
	db, err := platform.SqlConnect(filepath.Join(snap, "trends.db"), 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v any
	if verdict != "" {
		v = verdict
	}
	if _, err := db.Exec(posttool.PtVerifySchema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("INSERT INTO archive_verifications VALUES (?,?,1,'mcp__x__list',16500,?,?,'2031-01-01T00:00:00',?,NULL)",
		rcKey, rcSID, pointer, filepath.Join(snap, "none.jsonl"), v); err != nil {
		t.Fatal(err)
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	return snap
}

func rcTok(chars int) int64 { return int64(float64(chars) / posttool.PtCodeCharsPerTok) }

func TestRefetchCredit(t *testing.T) {
	denial := rcTok(len(rcDenial))
	cases := []struct {
		name    string
		pointer int64
		verdict string
		want    int64
	}{
		{"the preview when the replacement landed", 1650, "pointer", 500 - denial},
		{"the preview when the replacement is not judged yet", 1650, "", 500 - denial},
		{"the full result when the host ignored the replacement", 1650, "full", rcFull - denial},
		{"never above the archived size", 33000, "", rcFull - denial},
		{"nothing when the denial is as large as the preview", 60, "", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			snap := rcLedger(t, c.pointer, c.verdict)
			if got := rgRefetchCredit(snap, rcSID, rcKey, "x", rcFull, rcDenial); got != c.want {
				t.Errorf("credit = %d, want %d", got, c.want)
			}
		})
	}
}

func TestRefetchCreditRebuildsThePreviewWithoutARecord(t *testing.T) {
	savedRoot := platform.PtPluginRoot
	platform.PtPluginRoot = `C:\plugin`
	t.Cleanup(func() { platform.PtPluginRoot = savedRoot })
	snap := rcLedger(t, -1, "")
	response := strings.Repeat("x", 16500)
	got := rgRefetchCredit(snap, rcSID, rcKey, response, rcFull, rcDenial)
	if !posttool.PtMCPRegex() {
		t.Fatal("regexes")
	}
	body := pyx.RuneLen(posttool.PtStructuredPreview(response))
	lo, hi := rcTok(body)-rcTok(len(rcDenial))-1, rcTok(body+300)-rcTok(len(rcDenial))
	if got < lo || got > hi || got >= rcFull {
		t.Errorf("credit = %d, want the preview (%d..%d), well under %d", got, lo, hi, rcFull)
	}
}
