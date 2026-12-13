//go:build windows

package analytics

// db_plan_product_windows.go: what transcript_product.scan reads from one
// transcript, independent of the clock and of the other files, so it can be
// cached per file (db_filecache.go) and read in parallel. dbPlanProductScan
// applies the windows and the call dedupe when it merges the files.

import (
	"runtime"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	gojson "github.com/goccy/go-json"
	"github.com/valyala/fastjson"
)

// dbPlanProductXVersion changes whenever what the extractor keeps changes
// (scan_versions_test.go fails until it does).
const dbPlanProductXVersion = 1

// Record kinds, in the order the reader loop met them.
const (
	dbPlanXListing      = 'L' // an initial skill_listing with a timestamp
	dbPlanXDeferred     = 'D' // a deferred_tools_delta with a timestamp
	dbPlanXInstructions = 'I' // an mcp_instructions_delta with a timestamp
	dbPlanXCall         = 'C' // a tool_use of an mcp__ server
	dbPlanXBadLine      = 'B' // a tagged line that does not parse
)

// Fail codes: what Python raises once the record is inside its window.
const (
	dbPlanXAbort = 1 // a TypeError (from_facade's except: the scan is incomplete)
	dbPlanXQFail = 2 // a value this port cannot judge
)

type dbPlanXSet struct {
	Name string `json:"n"`
	Len  int64  `json:"l"`
}

type dbPlanXRec struct {
	Kind     byte         `json:"k"`
	T        int64        `json:"t,omitempty"`
	HasT     bool         `json:"h,omitempty"`
	Size     int64        `json:"s,omitempty"`
	Count    int64        `json:"c,omitempty"`
	CountOK  bool         `json:"co,omitempty"`
	Removed  []string     `json:"r,omitempty"`
	Set      []dbPlanXSet `json:"set,omitempty"`
	Mismatch bool         `json:"m,omitempty"` // names and values differ in length
	Server   string       `json:"sv,omitempty"`
	ID       string       `json:"id,omitempty"`
	Fail     byte         `json:"f,omitempty"`
}

// dbPlanProductX is one transcript: OK=false when it could not be opened or read.
type dbPlanProductX struct {
	OK   bool         `json:"ok"`
	Recs []dbPlanXRec `json:"recs,omitempty"`
}

// dbPlanProductExtractAll returns the extract of every path, in order: cached
// entries where the file has not changed, the rest read by a few workers.
func dbPlanProductExtractAll(cacheRoot string, paths []string) []dbPlanProductX {
	out := make([]dbPlanProductX, len(paths))
	type stat struct {
		size, mtime int64
		ok          bool
	}
	stats := make([]stat, len(paths))
	fc := ledger.DbBuildFileCache
	if fc == nil {
		fc = DbOpenFileCache(cacheRoot)
		defer DbFileCacheClose(fc)
	}
	var todo []int
	for i, p := range paths {
		size, mtime, ok := ledger.DbFileStat(p)
		stats[i] = stat{size, mtime, ok}
		if ok {
			if data, hit := fc.Lookup("product", dbPlanProductXVersion, keepwarm.ColPathKey(p), size, mtime); hit {
				if gojson.Unmarshal(data, &out[i]) == nil && out[i].OK {
					continue
				}
				out[i] = dbPlanProductX{}
			}
		}
		todo = append(todo, i)
	}

	// A panic in a worker (pyx.Fail, a carriage return) is raised again here, the
	// first one in path order, as the sequential loop would have raised it.
	panics := make([]any, len(paths))
	work := make(chan int)
	var wg sync.WaitGroup
	for range min(len(todo), dbScanWorkers()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var p fastjson.Parser
			var buf []byte
			for i := range work {
				func() {
					defer func() {
						if r := recover(); r != nil {
							panics[i] = r
						}
					}()
					pyx.Quiet(func() { out[i], buf = dbPlanProductExtract(paths[i], &p, buf) })
				}()
			}
		}()
	}
	for _, i := range todo {
		work <- i
	}
	close(work)
	wg.Wait()
	for _, r := range panics {
		if r != nil {
			dbScanRaise(r)
		}
	}

	for _, i := range todo {
		size, mtime, ok := ledger.DbFileStat(paths[i])
		if !out[i].OK || !ok || !stats[i].ok || size != stats[i].size || mtime != stats[i].mtime {
			continue // the file changed while it was read: not stored
		}
		if data, err := gojson.Marshal(&out[i]); err == nil {
			fc.Store("product", dbPlanProductXVersion, keepwarm.ColPathKey(paths[i]), size, mtime, data)
		}
	}
	return out
}

// dbScanWorkers is how many transcripts a dashboard scan reads at once.
func dbScanWorkers() int { return max(1, min(4, runtime.GOMAXPROCS(0))) }

// dbScanRaise raises again, on the scan's own goroutine, what a worker's scan
// panicked with. The worker ran under pyx.Quiet, so a hand-off's reason is set
// here, as the serial loop's pyx.Fail or store.ColFail would have set it.
func dbScanRaise(p any) {
	switch h := p.(type) {
	case pyx.Unsure:
		pyx.SetWhy(h.Why)
	case store.ColHandoff:
		pyx.SetWhy(h.Why)
	}
	panic(p)
}

// dbPlanProductExtract reads one transcript.
func dbPlanProductExtract(path string, p *fastjson.Parser, buf []byte) (dbPlanProductX, []byte) {
	var x dbPlanProductX
	bad := false
	buf, ok := dbPlanProductFile(path, p, buf, func(rec pyx.Val) { dbPlanProductRecord(&x, rec) }, &bad)
	if !ok {
		return dbPlanProductX{}, buf
	}
	x.OK = true
	if bad {
		x.Recs = append(x.Recs, dbPlanXRec{Kind: dbPlanXBadLine})
	}
	return x, buf
}

// dbPlanProductRecord is the body of the reader loop for one record, minus what
// depends on the clock or on the other files.
func dbPlanProductRecord(x *dbPlanProductX, rec pyx.Val) {
	var a pyx.Val
	if av := pyx.Get(rec, "attachment"); pyx.Truthy(av) {
		if !pyx.IsObj(av) {
			return // the record is skipped
		}
		a = av
	}
	kind := pyx.Get(a, "type")
	stamp, hasStamp := dbPlanStamp(dbPlanAny(pyx.Get(rec, "timestamp")))
	if hasStamp && pyx.StrEq(kind, "skill_listing") && pyx.Truthy(pyx.Get(a, "isInitial")) {
		if content := pyx.Get(a, "content"); pyx.IsStr(content) {
			n, nok := dbPlanPyInt(dbPlanAny(pyx.Get(a, "skillCount")))
			x.Recs = append(x.Recs, dbPlanXRec{Kind: dbPlanXListing, T: stamp, HasT: true,
				Size: int64(pyx.RuneLen(pyx.StrVal(content))), Count: n, CountOK: nok})
		}
	}
	deferred := pyx.StrEq(kind, "deferred_tools_delta")
	if hasStamp && (deferred || pyx.StrEq(kind, "mcp_instructions_delta")) {
		r := dbPlanXRec{Kind: dbPlanXInstructions, T: stamp, HasT: true}
		if deferred {
			r.Kind = dbPlanXDeferred
		}
		dbPlanProductDelta(&r, a, deferred)
		x.Recs = append(x.Recs, r)
	}
	if !pyx.StrEq(pyx.Get(rec, "type"), "assistant") {
		return
	}
	mv := pyx.Get(rec, "message")
	if !pyx.Truthy(mv) || !pyx.IsObj(mv) {
		return // no content list for a missing or non-dict message
	}
	for _, item := range pyx.Items(pyx.Get(mv, "content")) {
		if !pyx.IsObj(item) || !pyx.StrEq(pyx.Get(item, "type"), "tool_use") {
			continue
		}
		server := dbPlanServer(dbPlanAny(pyx.Get(item, "name")))
		if server == "" {
			continue
		}
		r := dbPlanXRec{Kind: dbPlanXCall, T: stamp, HasT: hasStamp, Server: server}
		if callID := dbPlanAny(pyx.Get(item, "id")); pyx.PtQTruthy(callID) {
			switch id := callID.(type) {
			case string:
				r.ID = id
			case []any, pyx.Dict:
				r.Fail = dbPlanXAbort
			default:
				r.Fail = dbPlanXQFail
			}
		}
		x.Recs = append(x.Recs, r)
	}
}

// dbPlanProductDelta fills a delta record with the removals and assignments the
// loop makes on the session's tools or instructions; a TypeError on the way
// becomes Fail (raised only if the record is inside its window).
func dbPlanProductDelta(r *dbPlanXRec, a pyx.Val, deferred bool) {
	if _, aborted := platform.CatchAs[dbPlanScanAbort](func() { dbPlanProductDeltaFill(r, a, deferred) }); aborted {
		r.Fail, r.Removed, r.Set, r.Mismatch = dbPlanXAbort, nil, nil, false
	}
}

func dbPlanProductDeltaFill(r *dbPlanXRec, a pyx.Val, deferred bool) {
	rawNames := dbPlanAny(pyx.Get(a, "addedNames"))
	valuesKey := "addedBlocks"
	if deferred {
		valuesKey = "addedLines"
	}
	rawValues := dbPlanAny(pyx.Get(a, valuesKey))
	for _, n := range dbPlanIter(dbPlanAny(pyx.Get(a, "removedNames"))) {
		switch s := n.(type) {
		case string:
			r.Removed = append(r.Removed, s)
		case []any, pyx.Dict:
			panic(dbPlanScanAbort{}) // target.pop(<unhashable>)
		}
	}
	var names []any
	values := dbPlanIter(rawValues)
	if !deferred {
		names = dbPlanIter(rawNames) // len() of the names: only this branch takes it
	}
	switch {
	case deferred:
		for _, v := range values {
			s, ok := v.(string)
			if !ok {
				continue
			}
			name := ""
			if pyx.StripSpace(s) != "" {
				name = transcript.FirstToken(s)
			}
			if dbPlanServer(name) != "" {
				r.Set = append(r.Set, dbPlanXSet{name, int64(pyx.RuneLen(s))})
			}
		}
	case len(names) == len(values):
		for j := range names {
			n, ok1 := names[j].(string)
			v, ok2 := values[j].(string)
			if ok1 && ok2 {
				r.Set = append(r.Set, dbPlanXSet{n, int64(pyx.RuneLen(v))})
			}
		}
	default:
		r.Mismatch = true
	}
}
