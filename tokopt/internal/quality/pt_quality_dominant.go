package quality

import (
	"bytes"
	"slices"
	"sync"
)

// pt_quality_dominant.go: a per-process memo of PtQDominantModel.
//
// One hook resolves the session model several times (the tick messages, each
// compression event, the fresh-session nudge's economics), and each call read
// and decoded the whole transcript. The dominant model is a function of the
// file's bytes alone, so the memo keys on the bytes: every call still reads
// the file and compares it byte for byte, so a transcript that grew is
// counted again. A full strict parse of the same bytes fills the memo too
// (parseTranscriptForQuality), so a hook that parses first decodes once. Only
// the last two answers are kept; DisableParseMemo turns this memo off with
// the parse memo.

const ptQDominantMemoKeep = 2

type ptQDominantEntry struct {
	data  []byte // shared with the reader that filled it; never written
	model string
}

var ptQDominantMemo struct {
	mu      sync.Mutex
	entries []ptQDominantEntry // most recent last
}

func ptQDominantMemoGet(data []byte) (string, bool) {
	if ptQParseMemoOff.Load() {
		return "", false
	}
	ptQDominantMemo.mu.Lock()
	defer ptQDominantMemo.mu.Unlock()
	for _, m := range ptQDominantMemo.entries {
		if bytes.Equal(m.data, data) {
			return m.model, true
		}
	}
	return "", false
}

func ptQDominantMemoPut(data []byte, model string) {
	if ptQParseMemoOff.Load() {
		return
	}
	ptQDominantMemo.mu.Lock()
	defer ptQDominantMemo.mu.Unlock()
	es := ptQDominantMemo.entries
	for i, m := range es {
		if bytes.Equal(m.data, data) {
			es = slices.Delete(es, i, i+1)
			break
		}
	}
	es = append(es, ptQDominantEntry{data: data, model: model})
	if len(es) > ptQDominantMemoKeep {
		es = slices.Delete(es, 0, len(es)-ptQDominantMemoKeep)
	}
	ptQDominantMemo.entries = es
}

// ptQDominantMemoReset drops every entry.
func ptQDominantMemoReset() {
	ptQDominantMemo.mu.Lock()
	ptQDominantMemo.entries = nil
	ptQDominantMemo.mu.Unlock()
}
