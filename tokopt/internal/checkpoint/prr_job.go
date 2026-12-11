package checkpoint

// prr_job.go: the state of one pre-read (PreToolUse:Read) decision: the job,
// its ledger entry and view, and the records of each step (big non-code file,
// codemap note, hint claim, periphery, revive, shadow, structure beta,
// savings, funnel log). They sit here, below hooks/preread, because the
// compaction scan (prr_compact.go) and codemap read them too.

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// CmServed is what try_outline returns to deny with.
type CmServed struct {
	Reason, Context string
	OutlineTokens   int64
}

type BnResult struct {
	Reason, Context           string
	OrigTokens, PreviewTokens int64
}

// PrrBig is a planned try_big_noncode_read: the archive is always written;
// res != nil: the preview is then served.
type PrrBig struct {
	Kind, Key, SafeContent, SafePath, Name string
	OrigChars                              int
	Size                                   int64
	Res                                    *BnResult
	Savings                                *PrrSavings
	Decision                               pyx.JsonObj
	StdoutJSON                             string
}

// PrrCodemapNote is a decided note_read.
type PrrCodemapNote struct {
	Pending string  // <snap>/codemap/pending.json
	Expired bool    // the window closed: the file is deleted
	Ids     []int64 // lookups that covered this file
	Path    string
}

// PrrHintClaim is a decided claim_hint_follow for this read.
type PrrHintClaim struct {
	Keys []string
	Sav  *PrrSavings
}

// PrrFunnel is _measure.structure_funnel.Funnel (hashed ids, tri-state fields).
type PrrFunnel struct {
	SessionKey, AgentKey, ToolKey string
	State                         *bool
	Mtime, Size, Covered          *bool
	StructElig                    *bool
	StructReason                  *string
	ExitReason                    *string
	Mode                          string
	OutputEmitted, EventWritten   bool
}

// PrrPeriphery is what _inject_periphery_skeletons writes.
type PrrPeriphery struct {
	StdoutJSON string   // _emit_pretool_response(None, None, text)
	Shown      []string // the paths whose maps were included, in order
	Keys       []string // _marker_key("active_fr", p) per shown path
	Language   string
	Band       string
	ToolUseID  string
}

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

// PrrRevive is a planned first_read_revive.serve.
type PrrRevive struct {
	Key, SafeContent, SafePath, Language, Band string
	OrigChars                                  int
	MtimeNS, Size                              int64
	Serve                                      bool // the outline passes the cap and token checks
	StdoutJSON                                 string
	OrigTokens, ReplTokens                     int64
	ToolUseID, ParentSID                       string
}

// PrrSavings is one planned savings_events row.
type PrrSavings struct {
	EventType, SessionID, Detail, Model string
	Tokens                              int64
	Cost                                float64
	Uuid                                any
	Unjoinable                          int64
}

// PrrShadow is what the shadow measurement writes.
type PrrShadow struct {
	MarkerKey  string
	Marker     pyx.JsonObj // the stored JSON, without its timestamp
	Event      PtCompressionEvent
	Language   string
	Band       string
	ToolOutput []any // the 15 values of the spooled tool_outputs row, timestamp at [8]
}

type PrrStructBeta struct {
	E   *platform.Env
	Ev  *quality.PtQPlannedEvent
	Cmd any // command_pattern after redaction
}

type PtCompressionEvent struct {
	Feature, SessionID, CommandPattern, Tier, Detail string
	OriginalTokens, CompressedTokens                 int64
	Verified, QualityPreserved                       bool
}
