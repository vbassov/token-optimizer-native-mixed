package checkpoint

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type PrrKind int

type PrrOp int

// PrrEntry is a file_reads row as read_cache holds it.
type PrrEntry struct {
	MtimeNS, SizeBytes, TokensEst, ReadCount int64
	Ranges                                   [][2]int64
	ContentHash                              any // nil or string
	LastAccess                               float64
	Fingerprint, ReplType, StructReason      string
	Repeat                                   int64
	StructConf                               float64
	LastToolUseID                            string
	DeltaDebit                               int64
}

// PrrCacheOp is what the changed-file branch does with cached_content.
type PrrCacheOp int

type PrrJob struct {
	Kind     PrrKind
	Snap     string
	Fun      *PrrFunnel
	NeedStat bool // a redaction ran in the plan: the status file is due

	StderrLine string // prrSuppress
	StdoutJSON string // prrBinary

	// prrBinary and prrStoreRun
	SessionID string      // the decision's session (agent id or session id)
	Decision  pyx.JsonObj // extra keys of the decision line ("" decision = none)
	DecName   string
	DecReason string
	FilePath  string

	// prrStoreRun
	Sid            string
	Cursor         string
	PrevCursor     any  // the compact_scan_cursor value read at plan time
	HadCursor      bool // ... and whether the row existed
	Epoch          int64
	Op             PrrOp
	Entry          *PrrEntry
	CacheOp        PrrCacheOp
	CacheText      string
	CacheHash      string
	ExitName       string
	ToolUseID      string
	Shadow         *PrrShadow
	Periphery      *PrrPeriphery  // an active cohort's periphery maps (prr_periphery.go)
	Big            *PrrBig        // the big non-code preview (prr_bignoncode.go)
	Revive         *PrrRevive     // a re-promoted cohort's target outline (prr_revive.go)
	ParentSID      string         // str(hook_input.get("session_id") or "")
	Savings        *PrrSavings    // the measured removal this deny logs
	StructBeta     *PrrStructBeta // the structure-map beta telemetry row (prr_structbeta.go)
	UnexpectedTool string         // prrNoop: a non-Read tool_name to log (prr_structbeta.go)
	Comp           *PtCompressionEvent
	DebitSav       *PrrSavings // the reversal of a delta credit (emit_reread_debit)
	DebitEv        *PtCompressionEvent
	Codemap        *PrrCodemapNote // codemap_ledger.note_read for this file (prr_codemap.go)
	Outline        *CmServed       // the code-map outline this deny serves (cm_reread.go)
	Hint           *PrrHintClaim   // claim_hint_follow for this file (prr_hint.go)
	Reset          *PrrResetPlan   // a compaction boundary's context reset (prr_compact.go)
	HandBack       bool            // the run could not do what the plan decided: Python takes the call
}

type PrrView struct {
	Exists     bool
	Hint       bool // an uncredited, fresh hint_serves row names this file
	HintKeys   []string
	Cursor     any
	HaveCursor bool
	Epoch      int64
	Entry      map[string]any
	Cached     map[string]any
}
