package quality

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// pt_quality_dominant_state.go: PtQDominantModel across processes.
//
// Hooks resolve the session model on most events, and each process read and
// scanned the whole transcript (up to ~100 MB) for it. A transcript only
// grows, and the dominant model is a count over its "\n"-separated lines, so
// the counts of the complete lines up to an offset are kept in a small state
// file per transcript (<hook state dir>/dominant-model/), and the next process
// reads only what was appended since. The state holds the offset, the counts
// of message.model as the lines spell it (in first-seen order: the first seen
// wins a tie; normalized when the answer is read, so a change to
// PtQNormalizeModelName never meets an old count) and two SHA-256 digests of
// the file as it was counted: of its first 4 KiB and of the 4 KiB before the
// offset, and the file's identity (volume serial and file index). When the
// file is another one (an atomic rewrite), is shorter than the offset or
// either digest differs, the file is counted again from its start. A file with a "\r" byte goes to
// the full read (its lines follow universal-newline rules). The answer for the
// bytes read is the one ptQDominantOf gives for them.

const (
	ptQDomStateVersion = 2                   // 2: raw names (1 held normalized ones)
	ptQDomEdge         = 4096                // bytes behind each digest
	ptQDomStateMax     = 1 << 20             // a larger state file is not read
	ptQDomKeepAge      = 30 * 24 * time.Hour // states untouched this long are removed
	ptQDomPruneEvery   = 24 * time.Hour
	ptQDomPruneMarker  = ".pruned"
)

type ptQDomState struct {
	V      int            `json:"v"`
	Path   string         `json:"path"`
	ID     string         `json:"id"` // ptQDomFileID of the file counted
	Off    int64          `json:"off"`
	Head   string         `json:"head"`
	Anchor string         `json:"anchor"`
	Order  []string       `json:"order"`
	Counts map[string]int `json:"counts"`
}

// ptQDomStateDir is where the states live; a test sets its own.
var ptQDomStateDir = ptQDomStateDirDefault

// ptQDomTestBinary: under `go test` the home is the developer's, and no state
// is kept there.
var ptQDomTestBinary = sync.OnceValue(func() bool {
	self, err := os.Executable()
	return err != nil || strings.HasSuffix(strings.ToLower(self), ".test.exe")
})

func ptQDomStateDirDefault() (string, bool) {
	if ptQDomTestBinary() {
		return "", false
	}
	dir, ok := platform.HookStateDir()
	if !ok {
		return "", false
	}
	return filepath.Join(dir, "dominant-model"), true
}

func ptQDomStatePath(dir, transcript string) string {
	sum := sha256.Sum256([]byte(transcript))
	return filepath.Join(dir, hex.EncodeToString(sum[:16])+".json")
}

func ptQDomDigest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ptQDomLoad reads the state of transcript and the counter it holds; ok=false
// when there is none usable.
func ptQDomLoad(statePath, transcript string) (ptQDomState, ptQDominantCounter, bool) {
	var st ptQDomState
	var dm ptQDominantCounter
	fi, err := os.Stat(statePath)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > ptQDomStateMax {
		return st, dm, false
	}
	data, err := os.ReadFile(statePath)
	if err != nil || json.Unmarshal(data, &st) != nil {
		return st, dm, false
	}
	if st.V != ptQDomStateVersion || st.Path != transcript || st.Off <= 0 || len(st.Order) != len(st.Counts) {
		return st, dm, false
	}
	for _, n := range st.Order {
		if st.Counts[n] <= 0 {
			return st, dm, false
		}
	}
	dm.counts = map[string]int{}
	for _, n := range st.Order {
		if n == "" || dm.counts[n] != 0 {
			return st, dm, false // an empty name, or one twice
		}
		dm.counts[n] = st.Counts[n]
		dm.order = append(dm.order, n)
	}
	return st, dm, true
}

// ptQDomReadAt reads exactly n bytes at off.
func ptQDomReadAt(f *os.File, off, n int64) ([]byte, bool) {
	b := make([]byte, n)
	got, err := f.ReadAt(b, off)
	if int64(got) != n || (err != nil && err != io.EOF) {
		return nil, false
	}
	return b, true
}

// ptQDominantIncremental is PtQDominantModel through the state file; ok=false
// leaves it to the full read.
func ptQDominantIncremental(path string) (string, bool) {
	if ptQParseMemoOff.Load() {
		return "", false
	}
	dir, ok := ptQDomStateDir()
	if !ok {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	size := fi.Size()
	id, ok := ptQDomFileID(f)
	if !ok {
		return "", false
	}
	statePath := ptQDomStatePath(dir, path)

	// What the state covers, re-read and checked: the same file, and the
	// bytes of both digests.
	var off int64
	var head, anchor []byte
	st, dm, loaded := ptQDomLoad(statePath, path)
	if loaded && st.ID == id && st.Off <= size {
		h, okH := ptQDomReadAt(f, 0, min(st.Off, ptQDomEdge))
		a0 := max(0, st.Off-ptQDomEdge)
		a, okA := ptQDomReadAt(f, a0, st.Off-a0)
		if okH && okA && ptQDomDigest(h) == st.Head && ptQDomDigest(a) == st.Anchor {
			off, head, anchor = st.Off, h, a
		}
	}
	if off == 0 {
		dm = ptQDominantCounter{}
	}

	// The rest in chunks: a first count of a large transcript never holds it
	// whole (a hook that parsed it already holds one copy).
	var partial []byte // an unterminated line carried to the next chunk
	newOff := off
	buf := make([]byte, min(ptQDomChunk, size-off))
	for pos := off; pos < size; {
		chunk, ok := ptQDomReadInto(f, buf, pos, min(int64(len(buf)), size-pos))
		if !ok || bytes.IndexByte(chunk, '\r') >= 0 {
			return "", false
		}
		pos += int64(len(chunk))
		lastNL := bytes.LastIndexByte(chunk, '\n')
		if lastNL < 0 {
			partial = append(partial, chunk...)
			continue
		}
		// The first line ends a carried one.
		first := bytes.IndexByte(chunk, '\n')
		if len(partial) > 0 {
			line := append(partial, chunk[:first]...)
			dm.addRaw(line)
			head, anchor = ptQDomEdges(head, anchor, line, []byte{'\n'})
		} else {
			dm.addRaw(chunk[:first])
			head, anchor = ptQDomEdges(head, anchor, chunk[:first+1], nil)
		}
		rest := chunk[first+1 : lastNL+1]
		head, anchor = ptQDomEdges(head, anchor, rest, nil)
		for len(rest) > 0 {
			nl := bytes.IndexByte(rest, '\n')
			dm.addRaw(rest[:nl])
			rest = rest[nl+1:]
		}
		newOff = pos - int64(len(chunk)-lastNL-1)
		partial = append(partial[:0], chunk[lastNL+1:]...)
	}
	if newOff > off {
		ptQDomSave(dir, statePath, path, id, newOff, head, anchor, &dm)
	}
	if len(partial) == 0 {
		return dm.best(), true
	}
	last := dm.clone()
	last.addRaw(partial)
	return last.best(), true
}

// ptQDomChunk is the read size of a count (a test makes it small).
var ptQDomChunk int64 = 1 << 20

// ptQDomReadInto reads exactly n bytes at off into buf.
func ptQDomReadInto(f *os.File, buf []byte, off, n int64) ([]byte, bool) {
	got, err := f.ReadAt(buf[:n], off)
	if int64(got) != n || (err != nil && err != io.EOF) {
		return nil, false
	}
	return buf[:n], true
}

// ptQDomEdges moves the digested edges over counted bytes (a, then b):
// head grows to the file's first 4 KiB, anchor keeps the last 4 KiB.
func ptQDomEdges(head, anchor, a, b []byte) ([]byte, []byte) {
	for _, p := range [][]byte{a, b} {
		if len(p) == 0 {
			continue
		}
		if len(head) < ptQDomEdge {
			head = append(head, p[:min(ptQDomEdge-len(head), len(p))]...)
		}
		if len(p) >= ptQDomEdge {
			anchor = append(anchor[:0], p[len(p)-ptQDomEdge:]...)
		} else {
			anchor = append(anchor, p...)
			if over := len(anchor) - ptQDomEdge; over > 0 {
				anchor = append(anchor[:0], anchor[over:]...)
			}
		}
	}
	return head, anchor
}

// clone is a copy the caller may count into.
func (c *ptQDominantCounter) clone() ptQDominantCounter {
	out := ptQDominantCounter{order: append([]string(nil), c.order...), norm: c.norm}
	if c.counts != nil {
		out.counts = make(map[string]int, len(c.counts))
		for k, v := range c.counts {
			out.counts[k] = v
		}
	}
	return out
}

// ptQDomSave writes the state after counting the complete lines up to newOff:
// head is the file's bytes [0, min(newOff, 4 KiB)), anchor the up to 4 KiB
// before newOff.
func ptQDomSave(dir, statePath, transcript, id string, newOff int64, head, anchor []byte, dm *ptQDominantCounter) {
	st := ptQDomState{V: ptQDomStateVersion, Path: transcript, ID: id, Off: newOff, Head: ptQDomDigest(head),
		Anchor: ptQDomDigest(anchor), Order: dm.order, Counts: dm.counts}
	if st.Order == nil {
		st.Order, st.Counts = []string{}, map[string]int{}
	}
	for _, n := range st.Order {
		if !utf8.ValidString(n) {
			return // JSON would store U+FFFD for it: another name
		}
	}
	data, err := json.Marshal(st)
	if err != nil || os.MkdirAll(dir, 0o777) != nil {
		return
	}
	_ = platform.WriteFileAtomic(statePath, data, 0o666)
	ptQDomPrune(dir, time.Now())
}

// ptQDomPrune removes, at most once a day, the state files of transcripts
// no hook has counted for ptQDomKeepAge, and the temp files of state writes
// (".<hex>.json.<pid>.<hex>.tmp", platform.AtomicTempName) a killed process
// left over a day ago. Only such files directly in dir are candidates.
func ptQDomPrune(dir string, now time.Time) {
	marker := filepath.Join(dir, ptQDomPruneMarker)
	if fi, err := os.Stat(marker); err == nil && now.Sub(fi.ModTime()) < ptQDomPruneEvery {
		return
	}
	if err := os.WriteFile(marker, nil, 0o666); err != nil {
		return
	}
	_ = os.Chtimes(marker, now, now)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() {
			continue
		}
		keep := ptQDomKeepAge
		if ptQDomIsStateTemp(name) {
			keep = ptQDomTempAge
		} else if !ptQDomIsStateName(name) {
			continue
		}
		if fi, err := e.Info(); err == nil && now.Sub(fi.ModTime()) > keep {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// ptQDomTempAge is the age past which a state write's temp file is an orphan.
const ptQDomTempAge = 24 * time.Hour

// ptQDomIsStateName: name is "<32 hex>.json", a state file.
func ptQDomIsStateName(name string) bool {
	stem, isJSON := strings.CutSuffix(name, ".json")
	if !isJSON || len(stem) != 32 {
		return false
	}
	_, err := hex.DecodeString(stem)
	return err == nil
}

// ptQDomIsStateTemp: name is the temp file of a state write,
// "." + state name + ".<pid>.<8 hex>.tmp".
func ptQDomIsStateTemp(name string) bool {
	if !platform.IsAtomicTempName(name) || len(name) < 1+32+len(".json.") {
		return false
	}
	return ptQDomIsStateName(name[1:1+32+len(".json")]) && name[1+32+len(".json")] == '.'
}
