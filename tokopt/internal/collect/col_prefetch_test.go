package collect

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

const fxPrefetchLines = `{"type":"user","timestamp":"2026-12-08T10:00:00Z","sessionId":"s","message":{"role":"user","content":"Implement the following plan:\n# Ship it"}}
{"type":"assistant","timestamp":"2026-12-08T10:00:05Z","requestId":"r1","message":{"id":"m1","model":"claude-opus-4-5","usage":{"input_tokens":10,"output_tokens":20,"cache_read_input_tokens":300,"cache_creation_input_tokens":40},"content":[{"type":"tool_use","name":"Read","input":{}},{"type":"tool_use","name":"Skill","input":{"skill":"pdf"}}]}}
{"type":"assistant","timestamp":"2026-12-08T10:03:05Z","requestId":"r2","message":{"id":"m2","model":"claude-opus-4-5","usage":{"input_tokens":1,"output_tokens":2,"cache_read_input_tokens":3,"cache_creation_input_tokens":4}}}
`

// A session parse warmed on other goroutines while the caller asks for it
// gives the caller what a serial parse gives, and the stale-waste count the
// loop takes from the prefetch is the one it would compute.
func TestPrefetchedParseMatchesSerial(t *testing.T) {
	e := fxEnv(t)
	t.Cleanup(transcript.CloseComputeCache) // before the temp folder goes
	dir := filepath.Join(e.Home, ".claude", "projects", "p")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	serialPath := filepath.Join(dir, fxUUID1+".jsonl")
	warmPath := filepath.Join(dir, fxUUID2+".jsonl")
	for _, p := range []string{serialPath, warmPath} {
		if err := os.WriteFile(p, []byte(fxPrefetchLines), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := pyx.Dumps(ledger.ColParseSession(e, serialPath), true, false)
	if want == "null" {
		t.Fatal("the fixture parses to nothing")
	}
	var wg sync.WaitGroup
	got := make([]string, 8)
	for i := range got {
		wg.Add(2)
		go func() { defer wg.Done(); ledger.ColPrefetchSession(e, warmPath) }()
		go func() { defer wg.Done(); got[i] = pyx.Dumps(ledger.ColParseSession(e, warmPath), true, false) }()
	}
	wg.Wait()
	for i, g := range got {
		if g != want {
			t.Fatalf("call %d: %s\nwant %s", i, g, want)
		}
	}

	serial := colSessionStaleWasteTokens(e, serialPath)
	if en := colStaleClaim(warmPath); en != nil {
		colStalePrefetch(e, warmPath, en, func(int64) bool { return true })
	}
	if w, ok := colStalePrefetched(warmPath); !ok || w != serial {
		t.Fatalf("prefetched stale waste = %d, %v; serial %d", w, ok, serial)
	}
	if strings.Contains(want, warmPath) {
		t.Fatal("the result names its path: the comparison would not hold")
	}

	// The skills and agents read ahead are the ones read in place.
	sk, ag := colExtractSkillsAndAgentsRead(e, serialPath)
	colSkillsMemo.mu.Lock()
	colSkillsMemo.m = map[string]*colSkillsEntry{}
	colSkillsMemo.mu.Unlock()
	t.Cleanup(colDropPrefetched)
	colSkillsPrefetch(e, warmPath)
	if _, _, ok := colSkillsPrefetched(serialPath); ok {
		t.Fatal("a file never prefetched was served")
	}
	s2, a2, ok := colSkillsPrefetched(warmPath)
	if !ok || pyx.Dumps(s2, true, false) != pyx.Dumps(sk, true, false) || pyx.Dumps(a2, true, false) != pyx.Dumps(ag, true, false) {
		t.Fatalf("prefetched skills %v %v (%v), read %v %v", s2, a2, ok, sk, ag)
	}
	if len(sk) == 0 {
		t.Fatal("the fixture names no skill: the comparison would not hold")
	}

	// ColParseSession hands out its own copy: changing it leaves the shared
	// value (what Parse and the read-only callers get) as parsed.
	own := ledger.ColParseSession(e, serialPath)
	own[0].V = "changed"
	if d, ok := own[len(own)-1].V.(pyx.Dict); ok && len(d) > 0 {
		d[0].V = "changed"
	}
	if got := pyx.Dumps(Parse(e, serialPath), true, false); got != want {
		t.Fatalf("the shared parse changed with a caller's copy: %s", got)
	}
}

// The loop's ingest and the dashboard's netting read the shared parse
// (ColParseSessionShared) and change nothing in it.
func TestSharedParseUnchangedByIngestAndNetting(t *testing.T) {
	e := fxEnv(t)
	fxInit(t, e)
	t.Cleanup(transcript.CloseComputeCache)
	dir := filepath.Join(e.Home, ".claude", "projects", "p")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, fxUUID1+".jsonl")
	if err := os.WriteFile(path, []byte(fxPrefetchLines), 0o600); err != nil {
		t.Fatal(err)
	}
	shared := ledger.ColParseSessionShared(e, path)
	want := pyx.Dumps(shared, true, false)
	if len(shared) == 0 {
		t.Fatal("the fixture parses to nothing")
	}

	db, err := platform.SQLConnect(e.TrendsPath, 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e.DB = db
	defer func() { e.DB = nil }()
	cols, err := store.ColTableColumns(db, "session_log")
	if err != nil {
		t.Fatal(err)
	}
	opt := colLogCols{cols["origin"], cols["usage_parser_version"], cols["messages_version"]}
	lv := &colLive{m: colLiveUsageOwners(db), dv: colDataVersion(db)}
	var out colLoopOut
	if !colIngest(e, db, ColFile{Path: path, Mtime: 1, Project: "p"}, &out, lv, false, opt) {
		t.Fatalf("the transcript was not counted: %+v", out)
	}
	colCommitFile(db)

	shares := map[string]*ColShare{}
	ParsedNetOfLedger(shared, shares) // records its requests
	if net := ParsedNetOfLedger(shared, shares); pyx.Dumps(net, true, false) == want {
		t.Fatal("the second netting changed nothing: the test would not hold")
	}
	if got := pyx.Dumps(ledger.ColParseSessionShared(e, path), true, false); got != want {
		t.Fatalf("the shared parse changed:\n%s\nwant %s", got, want)
	}
}
