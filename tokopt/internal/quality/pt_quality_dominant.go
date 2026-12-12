package quality

import (
	"bytes"
	"io"
	"os"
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

// ptQDominantMemoMatchFile is ptQDominantMemoGet(os.ReadFile(path)) without
// reading the file into a new buffer: a hook resolves the model several times
// and each hit used to allocate and fill a copy of the whole transcript. The
// file is compared in chunks against the entries of its size, and must end
// where they end. A miss (or any error) leaves it to the caller's full read.
func ptQDominantMemoMatchFile(path string) (string, bool) {
	if ptQParseMemoOff.Load() {
		return "", false
	}
	ptQDominantMemo.mu.Lock()
	cands := slices.Clone(ptQDominantMemo.entries)
	ptQDominantMemo.mu.Unlock()
	if len(cands) == 0 {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", false
	}
	cands = slices.DeleteFunc(cands, func(m ptQDominantEntry) bool { return int64(len(m.data)) != st.Size() })
	if len(cands) == 0 {
		return "", false
	}
	buf := make([]byte, 1<<20)
	var off int
	for {
		n, err := f.Read(buf)
		if n > 0 {
			cands = slices.DeleteFunc(cands, func(m ptQDominantEntry) bool {
				return off+n > len(m.data) || !bytes.Equal(m.data[off:off+n], buf[:n])
			})
			if len(cands) == 0 {
				return "", false
			}
			off += n
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", false
		}
	}
	for _, m := range cands {
		if len(m.data) == off {
			return m.model, true
		}
	}
	return "", false
}

// ptQDominantMemoReset drops every entry.
func ptQDominantMemoReset() {
	ptQDominantMemo.mu.Lock()
	ptQDominantMemo.entries = nil
	ptQDominantMemo.mu.Unlock()
}
