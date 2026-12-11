//go:build windows

package analytics

// db_runway_counted_windows.go: the counted ledger priced inside one real window, for the
// runway card's weekly dollars (see db_runway_windows.go).
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	savings._counted_window_summary (the keys runway_snapshot reads)   dbRunwayCountedWindow
//	counted_orphans.window_events                                     dbRunwayWindowEvents
//	savings._counted_coverage_totals / _counted_pricing_note           dbCountedTotals.obj
//
// The walk, the session scope, the file proof and the per-turn pricing reuse the collect
// port (ledger.ColCtdWalk, ledger.ColCtdNewScope / applyScope / turnsFor, ledger.ColCtdFileProof,
// ledger.ColCtdScoreDetail). _counted_refresh_native is not ported: it only re-sends changed
// transcripts to the native walker and never raises.
//
// _counted_window_summary catches AttributeError, OSError, sqlite3.Error, TypeError and
// ValueError ({"available": False}); dbcore.ColCtdAbort is the collect port's form of those.

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// dbRunwayCounted is the part of _counted_window_summary's result the card reads.
type dbRunwayCounted struct {
	available bool
	rereadUSD float64
	totals    *dbCountedTotals
}

// pricing is runway_snapshot's _overage_pricing entry for this window.
func (w dbRunwayCounted) pricing() pyx.JsonObj {
	if !w.available {
		return pyx.JsonObj{
			{K: "reread_pricing_complete", V: true}, {K: "reread_unpriced_tokens", V: int64(0)},
			{K: "reread_pricing_note", V: ""}, {K: "unmeasured_events", V: int64(0)},
			{K: "unmeasured_removed_tokens", V: int64(0)},
		}
	}
	o := w.totals.obj()
	pick := func(k string) any { v, _ := pyx.JsonObjGet(o, k); return v }
	return pyx.JsonObj{
		{K: "reread_pricing_complete", V: pick("reread_pricing_complete")},
		{K: "reread_unpriced_tokens", V: pick("reread_unpriced_tokens")},
		{K: "reread_pricing_note", V: pick("reread_pricing_note")},
		{K: "unmeasured_events", V: pick("unmeasured_events")},
		{K: "unmeasured_removed_tokens", V: pick("unmeasured_removed_tokens")},
	}
}

// dbRunwayCountedWindow is _counted_window_summary(conn, start, end) for naive UTC
// microseconds (startOK=false: the start is None, so .tzinfo raises AttributeError).
func dbRunwayCountedWindow(c *dbcore.DbCtx, db *platform.SqlDB, startUS int64, startOK bool, endUS int64) (out dbRunwayCounted) {
	if _, raised := platform.CatchWhere(func() { out = dbRunwayCountedRun(c, db, startUS, startOK, endUS) }, func(p any) bool {
		switch x := p.(type) {
		case dbcore.ColCtdAbort, store.ColDBError, dbcore.DbRunwayExc:
			return true
		case error:
			return store.ColDBErr(x) != nil
		}
		return false
	}); raised {
		return dbRunwayCounted{} // the caller's except: an empty window
	}
	return out
}

func dbRunwayCountedRun(c *dbcore.DbCtx, db *platform.SqlDB, startUS int64, startOK bool, endUS int64) dbRunwayCounted {
	exists, err := db.QueryRow("SELECT 1 FROM sqlite_master WHERE type='table' AND name='counted_reread'")
	if err != nil {
		if store.ColDBErr(err) != nil {
			ledger.ColCtdRaise()
		}
		panic(err)
	}
	if exists == nil || !startOK || endUS < startUS {
		return dbRunwayCounted{}
	}
	td := dbcore.DbPricingTierData(c, "")
	tables := dbcore.UpsPriceTables{Models: td.Models, Lc: td.Lc}
	e := dbDetectColEnv(c)
	cands, direct := dbRunwayWindowEvents(e, db, ledger.ColCtdCandidates(db))

	t := &dbCountedTotals{hasMissing: true}
	scopes := map[string]*ledger.ColCtdScope{}
	var rereadUSD float64
	for _, ev := range cands {
		evUS, ok := ledger.ColCtdEventUTC(ev.Ts)
		if !ok || evUS < startUS || evUS > endUS {
			continue
		}
		path, hasPath := ledger.ColCtdSessionPath(e, db, ev.Uuid)
		var turns []ledger.ColCtdTurn
		var compacts []int64
		if hasPath {
			d := ledger.ColCtdWalk(path, false) // shared memo: read only
			turns, compacts = d.Turns, d.Compacts
		}
		sk := dbRunwayUUIDKey(ev.Uuid)
		if len(turns) > 0 {
			if _, built := scopes[sk]; !built {
				// v6: a sub-agent's removal scores on its own turns.
				var evs []ledger.ColCtdEvTS
				own := map[string]string{}
				for _, other := range cands {
					if dbRunwayUUIDKey(other.Uuid) != sk {
						continue
					}
					evs = append(evs, ledger.ColCtdEvTS{Key: other.Key, Ts: other.Ts})
					if p, in := direct[other.Key]; in {
						own[other.Key] = p
					}
				}
				s := ledger.ColCtdNewScope(db, path, evs)
				s.ApplyScope(own, path)
				scopes[sk] = s
			}
			if scopes[sk].Unresolved[ev.Key] {
				turns = nil
			}
		}
		if len(turns) > 0 {
			turns, compacts, _ = scopes[sk].TurnsFor(ev.Key, turns, compacts)
		}
		tokens := ledger.ColCtdIntOr0(ev.Tok)
		if len(turns) == 0 {
			t.unmeasured++
			dbCountedAdd(&t.unmeasTok, tokens)
			if tokens >= 0 {
				dbCountedAdd(&t.unmeasCred, tokens)
			} else {
				dbCountedAdd(&t.unmeasDebt, pyx.AbsN(pyx.I(tokens)).I)
			}
			continue
		}
		var inTurns []ledger.ColCtdTurn
		for _, turn := range turns {
			if startUS <= turn.Us && turn.Us <= endUS {
				inTurns = append(inTurns, turn)
			}
		}
		var inCompacts []int64
		for _, cp := range compacts {
			if startUS <= cp && cp <= endUS {
				inCompacts = append(inCompacts, cp)
			}
		}
		score := ledger.ColCtdScoreDetail(inTurns, inCompacts, evUS, tokens, tables, false)
		if !score.Observed {
			continue
		}
		rereadUSD = float64(rereadUSD + score.RereadUSD)
		for i := range t.cov {
			dbCountedAdd(&t.cov[i], score.Cov[i])
		}
	}
	t.rereadUSD = dbRunwayRound(rereadUSD, 6)
	return dbRunwayCounted{available: true, rereadUSD: t.rereadUSD, totals: t}
}

// dbRunwayUUIDKey is a session uuid as a dict key (None or str; other types hand off).
func dbRunwayUUIDKey(uuid any) string {
	switch x := uuid.(type) {
	case nil:
		return "n"
	case string:
		return "s:" + x
	}
	pyx.PtQFail("db_runway_uuid_type")
	return ""
}

// dbRunwayWindowEvents is counted_orphans.window_events(facade, conn, events): the events,
// with an unjoined one taking its stored session when the stored transcript prefix still
// matches, and the proven transcript path of each such event.
func dbRunwayWindowEvents(e *store.ColEnv, db *platform.SqlDB, events []ledger.ColCtdEvent) ([]ledger.ColCtdEvent, map[string]string) {
	rows, err := db.Query("SELECT event_key, session_uuid, event_ts, tokens, pricing_detail FROM counted_reread")
	if err != nil {
		if store.ColDBErr(err) != nil {
			ledger.ColCtdRaise()
		}
		panic(err)
	}
	stored := map[string][]any{}
	for _, r := range rows {
		if k, isStr := r[0].(string); isStr { // other key types never equal a str event key
			stored[k] = r[1:]
		}
	}
	out := make([]ledger.ColCtdEvent, 0, len(events))
	paths := map[string]string{}
	proofs := map[string]*ledger.ColCtdProof{}
	for _, ev := range events {
		row, has := stored[ev.Key]
		if store.ColTruthy(ev.Uuid) || !has || !store.ColTruthy(row[0]) || !quality.ColCtdEqDB(row[1], ev.Ts) ||
			ledger.ColCtdIntOr0(row[2]) != ledger.ColCtdIntOr0(ev.Tok) {
			out = append(out, ev)
			continue
		}
		path, ok := dbRunwayProvenPath(e, db, row, proofs)
		if !ok {
			out = append(out, ev)
			continue
		}
		paths[ev.Key] = path
		ev.Uuid = row[0]
		out = append(out, ev)
	}
	return out, paths
}

// dbRunwayProvenPath is window_events' try block for one stored row: the transcript whose
// old prefix still hashes to the stored file_sha256; ok=false where the block raises one of
// the caught OSError / ValueError / TypeError / KeyError.
func dbRunwayProvenPath(e *store.ColEnv, db *platform.SqlDB, row []any, proofs map[string]*ledger.ColCtdProof) (string, bool) {
	src := row[3]
	if !dbcore.DbPricingSQLTruthy(src) {
		src = "{}"
	}
	v, ok := dbRunwayLoads(src)
	if !ok {
		return "", false
	}
	parent, hasParent := ledger.ColCtdSessionPath(e, db, row[0])
	detail, isDict := v.(pyx.JsonObj)
	if !isDict {
		dbRunwayRaise("attribute") // detail.get: AttributeError leaves window_events
	}
	agent := ledger.ColCtdGet(detail, "resolved_agent")
	if !hasParent || !ledger.ColCtdAllowedPath(parent) || pyx.PtQTruthy(ledger.ColCtdGet(detail, "refresh_incomplete")) ||
		!pyx.PtQTruthy(ledger.ColCtdGet(detail, "file_sha256")) {
		return "", false // no evidence
	}
	if ledger.ColCtdJSONEqStr(ledger.ColCtdGet(detail, "scope"), "subagent") && !pyx.PtQTruthy(agent) {
		return "", false // missing agent identity
	}
	path := parent
	if pyx.PtQTruthy(agent) {
		name, isStr := agent.(string)
		if !isStr {
			return "", false // Path(agent): TypeError
		}
		if strings.ContainsAny(name, `/\`) || !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
			return "", false // invalid agent name
		}
		path = filepath.Join(ledger.ColCtdWithoutSuffix(parent), "subagents", name)
	}
	sizeV, has := pyx.JsonObjGet(detail, "file_size")
	if !has {
		return "", false // KeyError
	}
	size, st := ledger.ColCtdIntConv(sizeV)
	if st != ledger.CtdIntOK {
		return "", false
	}
	key := strings.ToLower(filepath.Clean(path)) + "|" + strconv.FormatInt(size, 10)
	proof, seen := proofs[key]
	if !seen {
		p, err := ledger.ColCtdFileProof(path, []any{size})
		if err != nil {
			return "", false // OSError
		}
		proofs[key] = p
		proof = p
	}
	prefix, in := proof.Prefixes[size]
	if !in || !ledger.ColCtdJSONEqStr(ledger.ColCtdGet(detail, "file_sha256"), prefix) {
		return "", false // transcript changed
	}
	return path, true
}
