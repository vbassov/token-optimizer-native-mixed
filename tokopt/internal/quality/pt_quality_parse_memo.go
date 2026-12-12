package quality

import (
	"bytes"
	"math/big"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pt_quality_parse_memo.go: a per-process memo of the full transcript parse.
//
// One hook can parse the same transcript several times: a first-event Stop
// runs coldQualitySummary in the dry and the live capture and then
// PlanQualityCacheBody with no checkpoint, three full parses of one file. A
// parse without a checkpoint is a pure function of the transcript bytes, its
// device and inode (written into the checkpoint), and four environment inputs
// (TZ for naive timestamps; the two context-size variables and
// AvCLIContextSize for model_context_window). The memo keys on exactly those:
// the file is read every time and compared byte for byte, so a transcript
// that grew between two calls is parsed again.
//
// Callers change the data they get (PlanQualityCacheBody sets Compactions,
// result dicts take QualityCheckpoint), so the memo keeps a private copy and
// every call gets its own deep copy. A parse that panics (a hand-off) or
// fails to read is not stored. Only the last two parses are kept.

const ptQParseMemoKeep = 2

type ptQParseMemoEntry struct {
	path     string
	dev, ino *big.Int
	envSig   string
	data     []byte
	qd       *PtQualityData // private: never handed out
	reason   string
}

var ptQParseMemo struct {
	mu      sync.Mutex
	entries []*ptQParseMemoEntry // most recent last
}

// ptQParseEnvSig is the environment the parse reads, ok=false when it cannot
// be read without side effects (then the parse is not memoized).
func ptQParseEnvSig(e *platform.Env) (string, bool) {
	if e == nil || e.Lookup == nil {
		return "", false
	}
	var b []byte
	for _, k := range [...]string{"TZ", "CLAUDE_CODE_DISABLE_1M_CONTEXT", "TOKEN_OPTIMIZER_CONTEXT_SIZE"} {
		v, set := e.Lookup(k)
		if set {
			b = append(b, '1')
		} else {
			b = append(b, '0')
		}
		b = strconv.AppendQuote(b, v)
	}
	b = strconv.AppendInt(b, AvCLIContextSize, 10)
	return string(b), true
}

func ptQParseMemoGet(path string, t *ptQTranscript, sig string) (*PtQualityData, string, bool) {
	ptQParseMemo.mu.Lock()
	defer ptQParseMemo.mu.Unlock()
	for _, m := range ptQParseMemo.entries {
		if m.path == path && m.envSig == sig && m.dev.Cmp(t.dev) == 0 && m.ino.Cmp(t.ino) == 0 &&
			bytes.Equal(m.data, t.data) {
			return ptQCopyQualityData(m.qd), m.reason, true
		}
	}
	return nil, "", false
}

func ptQParseMemoPut(path string, t *ptQTranscript, sig string, qd *PtQualityData, reason string) {
	ent := &ptQParseMemoEntry{path: path, dev: t.dev, ino: t.ino, envSig: sig, data: t.data,
		qd: ptQCopyQualityData(qd), reason: reason}
	ptQParseMemo.mu.Lock()
	defer ptQParseMemo.mu.Unlock()
	es := ptQParseMemo.entries
	for i, m := range es {
		if m.path == path && m.envSig == sig {
			es = slices.Delete(es, i, i+1)
			break
		}
	}
	es = append(es, ent)
	if len(es) > ptQParseMemoKeep {
		es = slices.Delete(es, 0, len(es)-ptQParseMemoKeep)
	}
	ptQParseMemo.entries = es
}

// ptQParseMemoOff turns the memo off for the rest of the process.
var ptQParseMemoOff atomic.Bool

// DisableParseMemo turns the parse memo off and drops what it holds. The
// long-running processes (the `serve` daemon, `dashboard --serve`) call it
// first: there a build parses the newest transcript and the memo would keep
// up to two copies of up to 96 MB each for the life of the process. Hooks and
// one-shot commands keep the memo.
func DisableParseMemo() {
	ptQParseMemoOff.Store(true)
	ptQParseMemoReset()
	ptQDominantMemoReset()
	ptQLineMemoReset()
}

// ptQParseMemoReset drops every entry (tests).
func ptQParseMemoReset() {
	ptQParseMemo.mu.Lock()
	ptQParseMemo.entries = nil
	ptQParseMemo.mu.Unlock()
}

// ptQCopyQualityData is a deep copy of a parse result: no slice, map, pointer
// or JSON container is shared with qd. nil stays nil.
func ptQCopyQualityData(qd *PtQualityData) *PtQualityData {
	if qd == nil {
		return nil
	}
	c := *qd
	c.ParseReason = ptQCopyPtr(qd.ParseReason)
	c.QualityCheckpoint = ptQCopyJSON(qd.QualityCheckpoint)
	c.Reads = ptQCopyFileOps(qd.Reads)
	c.Writes = ptQCopyFileOps(qd.Writes)
	c.ToolResults = slices.Clone(qd.ToolResults)
	for i := range c.ToolResults {
		c.ToolResults[i].ToolID = ptQCopyJSON(c.ToolResults[i].ToolID)
	}
	c.ToolResultMeta = ptQCopyDicts(qd.ToolResultMeta)
	c.SystemReminders = slices.Clone(qd.SystemReminders)
	c.Messages = slices.Clone(qd.Messages)
	c.AgentDispatches = slices.Clone(qd.AgentDispatches)
	c.Decisions = slices.Clone(qd.Decisions)
	c.ContextTokens = ptQCopyPtr(qd.ContextTokens)
	c.Model = ptQCopyPtr(qd.Model)
	c.CompactionEvents = ptQCopyDicts(qd.CompactionEvents)
	c.FirstTS = ptQCopyPtr(qd.FirstTS)
	c.LastTS = ptQCopyPtr(qd.LastTS)
	c.ModelContextWindow = ptQCopyPtr(qd.ModelContextWindow)
	c.LastMeasuredScore = ptQCopyJSON(qd.LastMeasuredScore)
	return &c
}

// ptQCopyJSON copies the containers of a decoded JSON value; unlike
// PtQDeepCopy a nil Dict or list stays nil, so the copy encodes the same.
func ptQCopyJSON(v any) any {
	switch x := v.(type) {
	case pyx.Dict:
		if x == nil {
			return x
		}
		out := make(pyx.Dict, len(x))
		for i, kv := range x {
			out[i] = pyx.DictItem{K: kv.K, V: ptQCopyJSON(kv.V)}
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = ptQCopyJSON(e)
		}
		return out
	}
	return v
}

func ptQCopyPtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func ptQCopyFileOps(ops []ptQFileOp) []ptQFileOp {
	out := slices.Clone(ops)
	for i := range out {
		out[i].TS = ptQCopyJSON(out[i].TS)
	}
	return out
}

func ptQCopyDicts(ds []pyx.Dict) []pyx.Dict {
	if ds == nil {
		return nil
	}
	out := make([]pyx.Dict, len(ds))
	for i, d := range ds {
		out[i] = ptQCopyJSON(d).(pyx.Dict)
	}
	return out
}
