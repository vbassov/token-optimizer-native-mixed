package preread

import (
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
)

// Ported from upstream tests/test_archive_result_kept.py (1ffec3f4): an
// archived result holds what the hook says it holds, or the host result
// stays. The plan is checked; nothing is written. All data is invented.

const (
	akCap  = posttool.PtArchiveMaxSize
	akSize = akCap + 100_000
	akSID  = "33333333-3333-3333-3333-333333333333"
)

var akToken = "ghp_" + "Q7r8T9u0V1w2X3y4Z5a6B7c8D9e0F1g2H3i4"

func akPlan(t *testing.T, body string) *posttool.PtArchiveJob {
	t.Helper()
	rdIsolateHome(t)
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", t.TempDir())
	in := map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_kept1", "session_id": akSID,
		"tool_input": map[string]any{"command": "dump"}, "tool_response": body}
	job, ok := posttool.PtArchiveBigPlan(in, "Bash", body, time.Now())
	if !ok || job == nil {
		t.Fatalf("plan: job=%v ok=%v", job, ok)
	}
	return job
}

func TestArchiveSingleLineExportKeepsItsFirst5MB(t *testing.T) {
	for _, start := range []string{"", `{"rows": "`} {
		body := start + strings.Repeat("abcdefgh,", akSize/9)
		job := akPlan(t, body)
		kept := job.SafeResponse
		if job.NoArchive || len(kept) < akCap || kept[:akCap] != body[:akCap] {
			t.Errorf("start %q: kept %d of %d characters", start, len(kept), akCap)
			continue
		}
		if !strings.Contains(kept[akCap:], "TRUNCATED at 5MB") {
			t.Errorf("start %q: no truncation notice", start)
		}
	}
}

func TestArchiveSecretAcrossTheCapIsHidden(t *testing.T) {
	for _, before := range []int{1, 18, 39} {
		body := strings.Repeat("abcdefgh,", (akCap-before)/9) + strings.Repeat(",", (akCap-before)%9) +
			akToken + strings.Repeat(",abcdefgh", 10_000)
		kept := akPlan(t, body).SafeResponse
		if kept == "" || strings.Contains(kept, "Q7r8") || strings.Contains(kept[max(0, len(kept)-400):], "ghp") {
			t.Errorf("before %d: the token shows in the archive", before)
		}
	}
}

func TestArchiveBlankAfterRedactionIsNotArchived(t *testing.T) {
	job := akPlan(t, strings.Repeat(" \n", 3000))
	if !job.NoArchive || job.SafeResponse != "" || job.InsertRow {
		t.Errorf("a blank result was planned for the archive: noArchive=%v insertRow=%v", job.NoArchive, job.InsertRow)
	}
}
