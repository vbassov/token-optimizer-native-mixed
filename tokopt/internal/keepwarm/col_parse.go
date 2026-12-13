package keepwarm

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/valyala/fastjson"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

const ColModelRoundsMax = 3 // native_compute._MODEL_ROUNDS_MAX

// ColPathKey is native_index._key(path): normcase(abspath(path)).
func ColPathKey(path string) string {
	if a, err := filepath.Abs(path); err == nil {
		path = a
	}
	return strings.ToLower(strings.ReplaceAll(path, "/", `\`))
}

// ColTurns is parse_session_turns(path) as a JSON value: DmTurns, except that
// a transcript still changing after the third projection is read as a
// snapshot (colTurnsSnapshot) instead of handing off, as Python reads what is
// there. ok=false is a transcript the native compute cannot answer.
func ColTurns(e *store.ColEnv, path string) (any, bool) {
	job := transcript.ComputeJob{Kind: "turns", Src: ColPathKey(path)}
	if e.CacheRoot == "" {
		return colTurnsSnapshot(e, path, job) // no projection cache: Python parses the file itself
	}
	transcript.ColComputeCacheOnce.Do(func() { transcript.InitComputeCache(e.CacheRoot) })
	if st, err := os.Stat(path); err == nil && st.Size() > transcript.LargeBytes {
		return dmTurnsLarge(e, path)
	}
	colTurnsFlight.mu.Lock()
	done := colTurnsFlight.m[path]
	colTurnsFlight.mu.Unlock()
	if done != nil {
		<-done // a warm-up computes them: its "ok" result is in the compute cache
	}
	var p fastjson.Parser
	changed := 0
	for rounds := 0; rounds < ColModelRoundsMax+3; rounds++ {
		line := transcript.ComputeOne(ColBuildComputeCtx(e, nil), job, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Reason string   `json:"reason"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			return nil, false
		}
		switch {
		case h.Status == "ok":
			v, err := pyx.Loads(string(body))
			return v, err == nil
		case h.Status == "need_models":
			ColBuildComputeCtx(e, h.Models)
		case h.Reason == "projection" || h.Reason == "stat":
			if changed < 2 {
				changed++ // a live transcript changed under the projection
				continue
			}
			return colTurnsSnapshot(e, path, job)
		default:
			return nil, false
		}
	}
	return nil, false
}

// ColPrefetchTurns computes what ColTurns(e, path) would, ahead of it, on
// another goroutine (ledger.ColPrefetch): an "ok" result lands in the compute
// cache, where ColTurns finds it. A large, live or failing transcript is left
// to ColTurns: no snapshot, no hand-off, nothing returned. A ColTurns of the
// same path meanwhile waits for it rather than computing the turns twice.
func ColPrefetchTurns(e *store.ColEnv, path string) {
	if e.CacheRoot == "" {
		return
	}
	transcript.ColComputeCacheOnce.Do(func() { transcript.InitComputeCache(e.CacheRoot) })
	if st, err := os.Stat(path); err != nil || st.Size() > transcript.LargeBytes {
		return
	}
	colTurnsFlight.mu.Lock()
	if _, dup := colTurnsFlight.m[path]; dup {
		colTurnsFlight.mu.Unlock()
		return
	}
	if colTurnsFlight.m == nil {
		colTurnsFlight.m = map[string]chan struct{}{}
	}
	done := make(chan struct{})
	colTurnsFlight.m[path] = done
	colTurnsFlight.mu.Unlock()
	defer func() {
		colTurnsFlight.mu.Lock()
		delete(colTurnsFlight.m, path)
		colTurnsFlight.mu.Unlock()
		close(done)
	}()
	job := transcript.ComputeJob{Kind: "turns", Src: ColPathKey(path)}
	var p fastjson.Parser
	for range ColModelRoundsMax {
		line := transcript.ComputeOne(ColBuildComputeCtx(e, nil), job, &p)
		head, _, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil || h.Status != "need_models" {
			return
		}
		ColBuildComputeCtx(e, h.Models)
	}
}

// colTurnsFlight holds the paths a ColPrefetchTurns is computing, each with
// a channel closed when it ends.
var colTurnsFlight struct {
	mu sync.Mutex
	m  map[string]chan struct{}
}

// colTurnsSnapshot is colParseSnapshot for the "turns" kind: the first size
// bytes the stat saw, projected with transcript.ProjectTurns into a temporary file. A
// file that cannot be stat'ed or opened has no turns (parse_session_turns
// catches OSError and returns the empty list).
func colTurnsSnapshot(e *store.ColEnv, path string, job transcript.ComputeJob) (v any, ok bool) {
	if _, handed := platform.CatchAs[store.ColHandoff](func() { v, ok = colTurnsSnapshotRaw(e, path, job) }); handed {
		return nil, false
	}
	return v, ok
}

func colTurnsSnapshotRaw(e *store.ColEnv, path string, job transcript.ComputeJob) (v any, ok bool) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return []any{}, true
	}
	if st.Size() > transcript.LargeBytes {
		return dmTurnsLarge(e, path)
	}
	proj, opened := ColSnapshotProject(path, st.Size(), transcript.ProjectTurns)
	if !opened {
		return []any{}, true
	}
	defer os.Remove(proj)
	var p fastjson.Parser
	for rounds := 0; rounds < ColModelRoundsMax; rounds++ {
		line := ColComputeProjFile(ColBuildComputeCtx(e, nil), job, proj, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			return nil, false
		}
		switch h.Status {
		case "ok":
			v, err := pyx.Loads(string(body))
			return v, err == nil
		case "need_models":
			ColBuildComputeCtx(e, h.Models)
		default:
			return nil, false
		}
	}
	return nil, false
}

// ColSnapshotProject writes the projection (a binary-reader profile:
// transcript.ProjectSession, transcript.ProjectTurns) of the first size bytes of path to a
// temporary file, the way projectReader reads the real file: split on "\n" only,
// a line over transcript.LineBytes (newline included) skipped. The last line may be cut
// by a writer that is still appending: one without its newline that json.loads
// surely rejects is dropped, as Python's parsers skip it. ok=false: path
// cannot be opened. The caller removes the file; a hand-off leaves none.
func ColSnapshotProject(path string, size int64, project func([]byte) ([]byte, bool)) (name string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	tmp, err := os.CreateTemp("", "tokopt-snapshot-*.jsonl")
	if err != nil {
		store.ColFail("parse_snapshot_projection")
	}
	name = tmp.Name()
	done := false
	defer func() {
		if !done {
			tmp.Close()
			os.Remove(name)
		}
	}()
	w := bufio.NewWriterSize(tmp, 1<<20)
	r := bufio.NewReaderSize(io.LimitReader(f, size), 1<<20) // longer lines are joined in acc
	var acc []byte
	total := 0 // physical line length in bytes, newline included
	for {
		chunk, rerr := r.ReadSlice('\n')
		total += len(chunk)
		if total <= transcript.LineBytes {
			acc = append(acc, chunk...)
		}
		if rerr == bufio.ErrBufferFull {
			continue
		}
		if rerr != nil && rerr != io.EOF {
			store.ColFail("parse_snapshot_read")
		}
		if total > 0 && total <= transcript.LineBytes && !(rerr == io.EOF && colSnapshotCutLine(acc)) {
			if out, keep := project(acc); keep {
				w.Write(out)
				w.WriteByte('\n')
			}
		}
		acc, total = acc[:0], 0
		if rerr == io.EOF {
			break
		}
	}
	if w.Flush() != nil || tmp.Close() != nil {
		store.ColFail("parse_snapshot_projection")
	}
	done = true
	return name, true
}

// colSnapshotCutLine: the last line of a snapshot has no newline and is
// surely not JSON once an incomplete trailing UTF-8 sequence (the cut) is set
// aside: a record the writer had not finished.
func colSnapshotCutLine(line []byte) bool {
	if len(line) == 0 || line[len(line)-1] == '\n' {
		return false
	}
	for i := 1; i <= utf8.UTFMax && i <= len(line); i++ {
		if c := line[len(line)-i]; c < 0x80 {
			break
		} else if utf8.RuneStart(c) {
			if !utf8.FullRune(line[len(line)-i:]) {
				line = line[:len(line)-i]
			}
			break
		}
	}
	return transcript.SurelyNotJSON(line)
}

// ColProjectTemp writes the projection (transcript.ProjectSession, transcript.ProjectTurns) of every
// line of r (closed here) to a temporary file and returns its path.
func ColProjectTemp(r io.ReadCloser, project func(line []byte) ([]byte, bool)) string {
	defer r.Close()
	tmp, err := os.CreateTemp("", "tokopt-session-*.jsonl")
	if err != nil {
		store.ColFail("parse_large_projection")
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done { // a hand-off while reading
			tmp.Close()
			os.Remove(name)
		}
	}()
	w := bufio.NewWriterSize(tmp, 1<<20)
	ColTSEachLine(r, func(line []byte) {
		if out, keep := project(line); keep {
			w.Write(out)
			w.WriteByte('\n')
		}
	})
	if w.Flush() != nil || tmp.Close() != nil {
		store.ColFail("parse_large_projection")
	}
	done = true
	return name
}

// ColComputeProjFile is transcript.ComputeOne's "session" or "turns" step over a
// projection that is not cached (no result cache either: the index may still
// be catching up).
func ColComputeProjFile(ctx *transcript.ComputeCtx, j transcript.ComputeJob, proj string, p *fastjson.Parser) (line []byte) {
	f, err := os.Open(proj)
	if err != nil {
		return transcript.Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr("projection open")}})
	}
	defer f.Close()
	js := &transcript.JobState{Ctx: ctx, Missing: map[string]bool{}}
	defer func() {
		if r := recover(); r != nil {
			reason := fmt.Sprint(r)
			if fe, ok := r.(pyx.FallbackErr); ok {
				reason = fe.Reason
			}
			line = transcript.Header(j, "fallback", pyx.Obj{{K: "reason", V: pyx.JSONStr(reason)}})
		}
	}()
	var result []byte
	if j.Kind == "turns" {
		result = transcript.ComputeTurns(js, transcript.ProjectionLines(f, p, &js.Sm))
		if js.Sm.LeakedBytes(result) {
			pyx.Fb("surrogate escape") // as transcript.ComputeOne
		}
	} else {
		result = transcript.ComputeSession(js, transcript.SessionProjectionLines(f, p, &js.Sm), j)
	}
	if len(js.Missing) > 0 {
		names := make([]string, 0, len(js.Missing))
		for m := range js.Missing {
			names = append(names, m)
		}
		sort.Strings(names)
		items := make([][]byte, len(names))
		for i, n := range names {
			items[i] = pyx.JSONStr(n)
		}
		return transcript.Header(j, "need_models", pyx.Obj{{K: "models", V: pyx.EncodeArr(items)}})
	}
	return append(append(transcript.Header(j, "ok", nil), '\t'), result...)
}
