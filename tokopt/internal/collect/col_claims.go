package collect

// col_claims.go: per-request usage across a session's files and the claims
// ledger that shares a request between sessions. Port of
// skills/token-optimizer/scripts/_measure/sessions.py:1457-1850:
// _merge_daily_usage, _session_merged_requests, _request_base_key,
// _usage_owner_id, _live_usage_owners, _empty_share, _claim_state,
// _net_of_counted, _retained_requests, _claim_requests, _net_and_record,
// _parsed_with_requests, _parsed_net_of_counted, _parsed_net_of_ledger,
// _stale_usage_row_paths, _stamp_usage_parser_version,
// _daily_usage_from_merged, _session_daily_metrics, _session_daily_usage, and
// _aggregate_request_usage (sessions.py:469) for the totals
// _parsed_with_requests reads.

import (
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colShareFields is measure._SHARE_FIELDS.
var colShareFields = [6]string{"inp", "out", "cr", "cc", "cc_1h", "cc_5m"}

// colReqs is a {request key: usage dict} with insertion order.
type colReqs struct {
	keys []string
	m    map[string]pyx.Dict
}

func newColReqs() *colReqs { return &colReqs{m: map[string]pyx.Dict{}} }

func (r *colReqs) get(k string) (pyx.Dict, bool) {
	u, ok := r.m[k]
	return u, ok
}

func (r *colReqs) set(k string, u pyx.Dict) {
	if _, ok := r.m[k]; !ok {
		r.keys = append(r.keys, k)
	}
	r.m[k] = u
}

func (r *colReqs) len() int {
	if r == nil {
		return 0
	}
	return len(r.keys)
}

// obj is the dict as a pyx.Dict (the entries are shared, not copied).
func (r *colReqs) obj() pyx.Dict {
	out := make(pyx.Dict, len(r.keys))
	for i, k := range r.keys {
		out[i] = pyx.DictItem{K: k, V: r.m[k]}
	}
	return out
}

// ReqsOf is a parsed "request_usage" dict as colReqs (nil for a falsy value).
func ReqsOf(v any) *colReqs {
	if !store.ColTruthy(v) {
		return nil
	}
	o, ok := v.(pyx.Dict)
	if !ok {
		store.ColFail("request_usage_not_a_dict")
	}
	r := newColReqs()
	for _, kv := range o {
		u, ok := kv.V.(pyx.Dict)
		if !ok {
			store.ColFail("request_usage_entry_not_a_dict")
		}
		r.set(kv.K, u)
	}
	return r
}

// colMergeReqs is {**a, **b}.
func colMergeReqs(a, b *colReqs) *colReqs {
	out := newColReqs()
	for _, x := range []*colReqs{a, b} {
		if x == nil {
			continue
		}
		for _, k := range x.keys {
			out.set(k, x.m[k])
		}
	}
	return out
}

// ColShare is one entry of the claim maps: _empty_share() plus, for the
// session's own shares, the model and day it recorded.
type ColShare struct {
	f     [6]int64
	n     int64
	model any
	day   any
}

// colRequestBaseKey is _request_base_key(key) (ok=false: None).
func colRequestBaseKey(key string) (string, bool) {
	if strings.HasPrefix(key, "__noreq__") || strings.Contains(key, ":__noreq__") {
		return "", false
	}
	return key, true
}

// colUsageOwnerID is _usage_owner_id(path).
func colUsageOwnerID(path string) string {
	if u := CanonicalUUID(path); u != "" {
		return u
	}
	return path
}

// colHashText is _stable_hash63(str(v)) for a column value.
func colHashText(v any) int64 {
	switch x := v.(type) {
	case string:
		return StableHash63(x)
	case int64:
		return StableHash63(strconv.FormatInt(x, 10))
	case float64:
		return StableHash63(pyx.FloatStr(x))
	}
	store.ColFail("hash_of_blob")
	return 0
}

// colLiveUsageOwners is _live_usage_owners(conn).
func colLiveUsageOwners(db *platform.SQLDB) map[int64]bool {
	live := map[int64]bool{}
	for _, table := range []string{"session_log", "session_log_aliases"} {
		rows, err := db.Query("SELECT session_uuid, jsonl_path FROM " + table)
		if err != nil {
			if store.ColDBErr(err) != nil {
				continue
			}
			panic(err)
		}
		for _, r := range rows {
			if store.ColTruthy(r[0]) {
				live[colHashText(r[0])] = true
			}
			if store.ColTruthy(r[1]) {
				live[colHashText(r[1])] = true
			}
		}
	}
	return live
}

// colClaimState is _claim_state(conn, owner_id, keys, live_owners) -> (others, own).
func colClaimState(db *platform.SQLDB, ownerID string, keys []string, live map[int64]bool) (map[string]*ColShare, map[string]*ColShare) {
	others, own, _ := colClaimStateUnknown(db, ownerID, keys, live)
	return others, own
}

// colClaimStateUnknown is colClaimState that also says whether a claim of
// another owner was skipped because that owner is not in live (dead, or
// ingested by another collect after live was read).
func colClaimStateUnknown(db *platform.SQLDB, ownerID string, keys []string, live map[int64]bool) (others, own map[string]*ColShare, unknown bool) {
	me := StableHash63(ownerID)
	byHash := map[int64]string{}
	var hashes []int64
	for _, k := range keys {
		if base, ok := colRequestBaseKey(k); ok {
			h := StableHash63(base)
			if _, seen := byHash[h]; !seen {
				hashes = append(hashes, h)
			}
			byHash[h] = base
		}
	}
	others, own = map[string]*ColShare{}, map[string]*ColShare{}
	for i := 0; i < len(hashes); i += 500 {
		batch := hashes[i:min(i+500, len(hashes))]
		args := make([]any, len(batch))
		for j, h := range batch {
			args[j] = h
		}
		rows, err := db.Query("SELECT request_hash, owner_hash, calls, inp, out, cr, cc, cc_1h, cc_5m, model, day "+
			"FROM usage_request_claims WHERE request_hash IN ("+strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")+")", args...)
		if err != nil {
			if store.ColDBErr(err) != nil {
				return map[string]*ColShare{}, map[string]*ColShare{}, false
			}
			panic(err)
		}
		for _, r := range rows {
			rh, _ := platform.SQLColInt(r[0])
			oh, ok := r[1].(int64)
			var target map[string]*ColShare
			isOwn := false
			switch {
			case ok && oh == me:
				target, isOwn = own, true
			case ok && live[oh]:
				target = others
			default:
				unknown = true
				continue
			}
			base, ok := byHash[rh]
			if !ok {
				store.ColFail("claim_row_hash_not_requested")
			}
			sh := target[base]
			if sh == nil {
				sh = &ColShare{}
				target[base] = sh
			}
			sh.n += PyInt(r[2])
			for j := range colShareFields {
				sh.f[j] += PyInt(r[3+j])
			}
			if isOwn {
				sh.model, sh.day = r[9], r[10]
			}
		}
	}
	return others, own, unknown
}

// colNetOfCounted is _net_of_counted(requests, counted, own).
func colNetOfCounted(requests *colReqs, counted, own map[string]*ColShare) *colReqs {
	net := newColReqs()
	for _, key := range requests.keys {
		u := requests.m[key]
		var share, prior *ColShare
		if base, ok := colRequestBaseKey(key); ok {
			share, prior = counted[base], own[base]
		}
		entry := ledger.ColCopyObj(u)
		if share != nil || prior != nil {
			p := prior
			if p == nil {
				p = &ColShare{}
			}
			for j, name := range colShareFields {
				raw := PyInt(ColGet(u, name))
				sub := int64(0)
				if share != nil {
					sub = share.f[j]
				}
				entry = quality.JsonObjSet(entry, name, max(p.f[j], raw-sub, 0))
			}
			calls := int64(1)
			if share != nil && share.n >= 1 {
				calls = 0
			}
			entry = quality.JsonObjSet(entry, "n", max(p.n, calls))
			if prior != nil {
				entry = quality.JsonObjSet(entry, "day", ledger.ColOr(prior.day, ColGet(u, "day")))
				rec := prior.model
				keep := false
				if store.ColTruthy(rec) {
					s := pyx.Str(rec)
					keep = s != "unknown" && !strings.HasPrefix(s, "<")
				}
				if keep {
					entry = quality.JsonObjSet(entry, "model", rec)
				} else {
					entry = quality.JsonObjSet(entry, "model", ledger.ColOr(ColGet(u, "model"), rec))
				}
			}
		} else {
			entry = quality.JsonObjSet(entry, "n", int64(1))
		}
		net.set(key, entry)
	}
	return net
}

// colRetainedRequests is _retained_requests(conn, owner_id, keys).
func colRetainedRequests(db *platform.SQLDB, ownerID string, keys []string) *colReqs {
	present := map[int64]bool{}
	for _, k := range keys {
		if b, ok := colRequestBaseKey(k); ok {
			present[StableHash63(b)] = true
		}
	}
	kept := newColReqs()
	rows, err := db.Query("SELECT request_hash, calls, inp, out, cr, cc, cc_1h, cc_5m, model, day "+
		"FROM usage_request_claims WHERE owner_hash = ?", StableHash63(ownerID))
	if err != nil {
		if store.ColDBErr(err) != nil {
			return kept
		}
		panic(err)
	}
	for _, r := range rows {
		rh, isInt := r[0].(int64)
		if isInt && present[rh] {
			continue
		}
		anyField := false
		for j := range colShareFields {
			if store.ColTruthy(r[2+j]) {
				anyField = true
			}
		}
		if !store.ColTruthy(r[1]) && !anyField {
			continue
		}
		entry := make(pyx.Dict, 0, 9)
		for j, name := range colShareFields {
			entry = append(entry, pyx.DictItem{K: name, V: PyInt(r[2+j])})
		}
		entry = append(entry, pyx.DictItem{K: "n", V: PyInt(r[1])}, pyx.DictItem{K: "model", V: ledger.ColOr(r[8], "unknown")}, pyx.DictItem{K: "day", V: r[9]})
		kept.set("__noreq__kept:"+pyx.Str(r[0]), entry)
	}
	return kept
}

// colClaimRequests is _claim_requests(conn, owner_id, net_requests).
//
// Who pays a request that copies, forks or resumes of a session share: the
// owner collect ingests first; later owners are netted against its claim
// (colNetOfCounted). The loop goes newest first with fixed tie-breaks
// (FindJSONLSince) and reads a large transcript whole (quality.ColTSCatchUp),
// so the same transcripts and the same starting rows always give the same
// owner. Across collects it stays with whoever claimed it first.
func colClaimRequests(db *platform.SQLDB, ownerID string, net *colReqs) {
	me := StableHash63(ownerID)
	var order []int64
	rows := map[int64][]any{}
	for _, key := range net.keys {
		base, ok := colRequestBaseKey(key)
		if !ok {
			continue
		}
		u := net.m[key]
		calls := int64(0)
		if !store.ColTruthy(ColGet(u, "advisor")) {
			calls = PyInt(GetDef(u, "n", int64(1)))
		}
		h := StableHash63(base)
		row := []any{h, me, calls}
		for _, name := range colShareFields {
			row = append(row, PyInt(ColGet(u, name)))
		}
		row = append(row, ColGet(u, "model"), ColGet(u, "day"))
		if _, seen := rows[h]; !seen {
			order = append(order, h)
		}
		rows[h] = row
	}
	if len(order) == 0 {
		return
	}
	const q = "INSERT OR REPLACE INTO usage_request_claims " +
		"(request_hash, owner_hash, calls, inp, out, cr, cc, cc_1h, cc_5m, model, day) " +
		"VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)"
	// One prepared statement for every row (collect holds the write lock while
	// it runs). The rows before a container still go in, as before.
	batch := make([][]any, 0, len(order))
	for _, h := range order {
		r := rows[h]
		stop := false
		for _, v := range r[9:] {
			switch v.(type) {
			case pyx.Dict, []any, map[string]any:
				stop = true // binding a container raises a sqlite3.Error: swallowed
			}
		}
		if stop {
			break
		}
		batch = append(batch, BindAll(r))
	}
	if len(batch) == 0 {
		return
	}
	if _, err := store.ColSchExecManyRaw(db, q, batch); err != nil && store.ColDBErr(err) == nil {
		panic(err)
	}
}

// NetAndRecord is _net_and_record(requests, ledger) -> (net, counted).
func NetAndRecord(requests *colReqs, ledger map[string]*ColShare) (*colReqs, map[string]*ColShare) {
	counted := map[string]*ColShare{}
	for _, k := range requests.keys {
		if b, ok := colRequestBaseKey(k); ok {
			if sh, in := ledger[b]; in {
				c := *sh
				counted[b] = &c
			}
		}
	}
	net := colNetOfCounted(requests, counted, nil)
	for _, k := range net.keys {
		b, ok := colRequestBaseKey(k)
		if !ok {
			continue
		}
		u := net.m[k]
		sh := ledger[b]
		if sh == nil {
			sh = &ColShare{}
			ledger[b] = sh
		}
		sh.n += PyInt(GetDef(u, "n", int64(1)))
		for j, name := range colShareFields {
			sh.f[j] += PyInt(ColGet(u, name))
		}
	}
	return net, counted
}

// colEmptyBuckets is _empty_model_buckets().
func colEmptyBuckets() pyx.Dict {
	return pyx.Dict{{K: "fresh_input", V: int64(0)}, {K: "cache_read", V: int64(0)}, {K: "cache_create", V: int64(0)},
		{K: "cache_create_1h", V: int64(0)}, {K: "cache_create_5m", V: int64(0)}, {K: "output", V: int64(0)}}
}

// colBucketsAdd adds one request's usage into a bucket dict built by colEmptyBuckets.
func colBucketsAdd(b pyx.Dict, u pyx.Dict, val func(pyx.Dict, string) int64) {
	add := func(i int, n int64) { b[i].V = b[i].V.(int64) + n }
	add(0, val(u, "inp"))
	add(1, val(u, "cr"))
	add(2, val(u, "cc"))
	add(3, val(u, "cc_1h"))
	add(4, val(u, "cc_5m"))
	add(5, val(u, "out"))
}

func colIntOrZero(u pyx.Dict, k string) int64 { return PyInt(ColGet(u, k)) }

// ClaimDailyUsage is _daily_usage_from_merged(merged) (P2's port).
func ClaimDailyUsage(merged *colReqs) pyx.Dict { return colDailyUsageFromMerged(merged.obj()) }

// MergeDailyUsage is _merge_daily_usage(into, other).
func MergeDailyUsage(into pyx.Dict, other any) pyx.Dict {
	for _, dkv := range colObjOrEmpty(other) {
		models, ok := dkv.V.(pyx.Dict)
		if !ok {
			continue
		}
		dstDay, isObj := GetDef(into, dkv.K, nil).(pyx.Dict)
		if _, has := pyx.DictGet(into, dkv.K); has && !isObj {
			store.ColFail("daily_usage_day_not_a_dict")
		}
		if dstDay == nil {
			dstDay = pyx.Dict{}
		}
		for _, mkv := range models {
			parts, ok := mkv.V.(pyx.Dict)
			if !ok {
				continue
			}
			dst, isObj := GetDef(dstDay, mkv.K, nil).(pyx.Dict)
			if _, has := pyx.DictGet(dstDay, mkv.K); has && !isObj {
				store.ColFail("daily_usage_model_not_a_dict")
			}
			if dst == nil {
				dst = pyx.Dict{}
			}
			for _, p := range parts {
				dst = quality.JsonObjSet(dst, p.K, PyInt(ColGet(dst, p.K))+PyInt(p.V))
			}
			dstDay = quality.JsonObjSet(dstDay, mkv.K, dst)
		}
		into = quality.JsonObjSet(into, dkv.K, dstDay)
	}
	return into
}

// Parse is _parse_session_jsonl(path) as a dict (nil = None), shared with
// the parse memo: read it, never change it (copy first, as colIngest does).
func Parse(e *store.ColEnv, path string) pyx.Dict { return DepParseSession(e, path) }

// SessionMergedRequests is _session_merged_requests(filepath, parsed,
// subagent_files) (nil = None).
func SessionMergedRequests(e *store.ColEnv, path string, parsed pyx.Dict, subs []string) *colReqs {
	type pf struct {
		path string
		p    pyx.Dict
	}
	perFile := []pf{{path, parsed}}
	for _, c := range ColDepSessionCopyFiles(e, path) {
		perFile = append(perFile, pf{c, Parse(e, c)})
	}
	for _, s := range subs {
		perFile = append(perFile, pf{s, Parse(e, s)})
	}
	for _, f := range perFile {
		if f.p == nil {
			continue
		}
		if _, ok := pyx.DictGet(f.p, "request_usage"); !ok {
			return nil
		}
	}
	merged := newColReqs()
	for _, f := range perFile {
		reqs := ReqsOf(ColGet(f.p, "request_usage"))
		if reqs == nil {
			continue
		}
		for _, key := range reqs.keys {
			u := reqs.m[key]
			if strings.HasPrefix(key, "__noreq__") {
				key = filepath.Base(f.path) + ":" + key
			}
			prev, ok := merged.get(key)
			if !ok {
				merged.set(key, ledger.ColCopyObj(u))
				continue
			}
			for _, field := range colShareFields {
				prev = quality.JsonObjSet(prev, field, max(PyInt(ColGet(prev, field)), PyInt(ColGet(u, field))))
			}
			var days []string
			for _, d := range []any{ColGet(prev, "day"), ColGet(u, "day")} {
				if store.ColTruthy(d) {
					s, ok := d.(string)
					if !ok {
						store.ColFail("request_day_not_str")
					}
					days = append(days, s)
				}
			}
			if len(days) > 0 {
				prev = quality.JsonObjSet(prev, "day", slicesMin(days))
			} else {
				prev = quality.JsonObjSet(prev, "day", nil)
			}
			var models []string
			for _, m := range []any{ColGet(prev, "model"), ColGet(u, "model")} {
				if store.ColTruthy(m) {
					s, ok := m.(string)
					if !ok {
						store.ColFail("request_model_not_str")
					}
					if s != "unknown" {
						models = append(models, s)
					}
				}
			}
			if len(models) > 0 {
				sort.Strings(models)
				prev = quality.JsonObjSet(prev, "model", models[0])
			} else {
				prev = quality.JsonObjSet(prev, "model", ledger.ColOr(ColGet(prev, "model"), ColGet(u, "model")))
			}
			merged.m[key] = prev
		}
	}
	return merged
}

func slicesMin(s []string) string {
	m := s[0]
	for _, x := range s[1:] {
		if x < m {
			m = x
		}
	}
	return m
}

// colAggTotals is the part of _aggregate_request_usage(requests)
// _parsed_with_requests reads.
type colAggTotals struct {
	input, output, cacheRead, cacheCreate, cc1h, cc5m, apiCalls int64
	modelUsage, breakdown                                       pyx.Dict
}

func colReqField(u pyx.Dict, k string) int64 {
	v, ok := pyx.DictGet(u, k)
	if !ok {
		store.ColFail("request_usage_key_error")
	}
	n, isNum := colNum(v)
	if !isNum || n.IsF {
		store.ColFail("request_usage_non_int")
	}
	return n.I
}

func colAggregateTotals(requests *colReqs) colAggTotals {
	t := colAggTotals{modelUsage: pyx.Dict{}, breakdown: pyx.Dict{}}
	for _, k := range requests.keys {
		u := requests.m[k]
		if colNetRequestIsEmpty(u) {
			continue
		}
		inp, out, cr, cc := colReqField(u, "inp"), colReqField(u, "out"), colReqField(u, "cr"), colReqField(u, "cc")
		t.input += inp
		t.output += out
		t.cacheRead += cr
		t.cacheCreate += cc
		t.cc1h += colReqField(u, "cc_1h")
		t.cc5m += colReqField(u, "cc_5m")
		if !store.ColTruthy(ColGet(u, "advisor")) && store.ColTruthy(GetDef(u, "n", int64(1))) {
			t.apiCalls++
		}
		mv, ok := pyx.DictGet(u, "model")
		if !ok {
			store.ColFail("request_usage_key_error")
		}
		model, ok := mv.(string)
		if !ok {
			store.ColFail("request_model_not_str")
		}
		prev, _ := ColGet(t.modelUsage, model).(int64)
		t.modelUsage = quality.JsonObjSet(t.modelUsage, model, prev+inp+cc+out)
		bd, _ := ColGet(t.breakdown, model).(pyx.Dict)
		if bd == nil {
			bd = colEmptyBuckets()
		}
		colBucketsAdd(bd, u, colReqField)
		t.breakdown = quality.JsonObjSet(t.breakdown, model, bd)
	}
	return t
}

// colParsedWithRequests is _parsed_with_requests(parsed, requests).
func colParsedWithRequests(parsed pyx.Dict, requests *colReqs) pyx.Dict {
	agg := colAggregateTotals(requests)
	full := agg.input + agg.cacheRead + agg.cacheCreate
	hit := 0.0
	if full > 0 {
		hit = float64(agg.cacheRead) / float64(full)
	}
	out := ledger.ColCopyObj(parsed)
	for _, kv := range []pyx.DictItem{
		{K: "total_input_tokens", V: full},
		{K: "total_output_tokens", V: agg.output},
		{K: "total_cache_read", V: agg.cacheRead},
		{K: "total_cache_create", V: agg.cacheCreate},
		{K: "total_cache_create_1h", V: agg.cc1h},
		{K: "total_cache_create_5m", V: agg.cc5m},
		{K: "cache_hit_rate", V: hit},
		{K: "model_usage", V: agg.modelUsage},
		{K: "model_usage_breakdown", V: agg.breakdown},
		{K: "daily_usage", V: ClaimDailyUsage(requests)},
		{K: "api_calls", V: agg.apiCalls},
		{K: "request_usage", V: requests.obj()},
	} {
		out = quality.JsonObjSet(out, kv.K, kv.V)
	}
	return out
}

// ParsedNetOfCounted is _parsed_net_of_counted(parsed, counted, own).
func ParsedNetOfCounted(parsed pyx.Dict, counted, own map[string]*ColShare) pyx.Dict {
	requests := ReqsOf(ColGet(parsed, "request_usage"))
	if requests == nil || (len(counted) == 0 && len(own) == 0) {
		return parsed
	}
	return colParsedWithRequests(parsed, colNetOfCounted(requests, counted, own))
}

// ParsedNetOfLedger is _parsed_net_of_ledger(parsed, ledger).
func ParsedNetOfLedger(parsed pyx.Dict, ledger map[string]*ColShare) pyx.Dict {
	requests := ReqsOf(ColGet(parsed, "request_usage"))
	if requests == nil {
		return parsed
	}
	net, counted := NetAndRecord(requests, ledger)
	if len(counted) == 0 {
		return parsed
	}
	return colParsedWithRequests(parsed, net)
}

// colStaleUsageRowPaths is _stale_usage_row_paths(conn).
func colStaleUsageRowPaths(db *platform.SQLDB) map[string]bool {
	out := map[string]bool{}
	rows, err := db.Query("SELECT jsonl_path FROM session_log WHERE jsonl_path IS NOT NULL "+
		"AND (usage_parser_version IS NULL OR usage_parser_version < ?)", int64(colUsageParserVersion))
	if err != nil {
		if store.ColDBErr(err) != nil {
			return map[string]bool{}
		}
		panic(err)
	}
	for _, r := range rows {
		out[pyx.Str(r[0])] = true
	}
	// Rows counted before the message rule (col_msgs.go) are re-parsed too, within
	// collect's per-pass caps; a row whose transcript is gone keeps its numbers.
	if rows, err := db.Query("SELECT jsonl_path FROM session_log WHERE jsonl_path IS NOT NULL "+
		"AND COALESCE(messages_version, 0) < ?", int64(colMessagesVersion)); err == nil {
		for _, r := range rows {
			out[pyx.Str(r[0])] = true
		}
	} else if store.ColDBErr(err) == nil {
		panic(err)
	}
	return out
}

// colStampUsageParserVersion is _stamp_usage_parser_version(conn, filepath): the
// usage parser and the message rule the row now follows.
func colStampUsageParserVersion(db *platform.SQLDB, path string) {
	colSW(db, "UPDATE session_log SET usage_parser_version = ? WHERE jsonl_path = ?",
		[]any{int64(colUsageParserVersion), path}, nil)
	colSW(db, "UPDATE session_log SET messages_version = ? WHERE jsonl_path = ?",
		[]any{int64(colMessagesVersion), path}, nil)
}

// SessionDailyMetrics is _session_daily_metrics(parsed, subagent_files).
func SessionDailyMetrics(e *store.ColEnv, parsed pyx.Dict, subs []string) pyx.Dict {
	metrics := ledger.ColDeepCopy(colObjOrEmpty(ColGet(parsed, "daily_metrics"))).(pyx.Dict)
	for _, path := range subs {
		child := Parse(e, path)
		for _, dkv := range colObjOrEmpty(ColGet(child, "daily_metrics")) {
			values, ok := dkv.V.(pyx.Dict)
			if !ok {
				store.ColFail("daily_metrics_day_not_a_dict")
			}
			target, has := pyx.DictGet(metrics, dkv.K)
			tgt, isObj := target.(pyx.Dict)
			if !has {
				tgt = pyx.Dict{{K: "message_count", V: int64(0)}, {K: "duration_minutes", V: int64(0)},
					{K: "skills", V: pyx.Dict{}}, {K: "subagents", V: pyx.Dict{}}, {K: "tool_calls", V: pyx.Dict{}}}
			} else if !isObj {
				store.ColFail("daily_metrics_day_not_a_dict")
			}
			for _, name := range []string{"skills", "subagents"} {
				src, has := pyx.DictGet(values, name)
				if !has {
					src = pyx.Dict{}
				}
				srcObj, ok := src.(pyx.Dict)
				if !ok {
					store.ColFail("daily_metrics_counts_not_a_dict")
				}
				for _, ckv := range srcObj {
					cur, has := pyx.DictGet(tgt, name)
					if !has {
						cur = pyx.Dict{}
					}
					curObj, ok := cur.(pyx.Dict)
					if !ok {
						store.ColFail("daily_metrics_counts_not_a_dict")
					}
					curObj = quality.JsonObjSet(curObj, ckv.K, colAddNum(GetDef(curObj, ckv.K, int64(0)), ckv.V))
					tgt = quality.JsonObjSet(tgt, name, curObj)
				}
			}
			metrics = quality.JsonObjSet(metrics, dkv.K, tgt)
		}
	}
	return metrics
}

// ActivityBounds is session_activity.activity_bounds(*maps): the sorted
// set of valid days of every dict among maps.
func ActivityBounds(maps ...any) []string {
	set := map[string]bool{}
	for _, m := range maps {
		if o, ok := m.(pyx.Dict); ok {
			for _, d := range store.ColActivityDays(o) {
				set[d] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for d := range set {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

// SessionDailyUsage is _session_daily_usage(filepath, parsed,
// subagent_files, conn, live_owners). parsed nil: parsed here (Python's None);
// subs nil with haveSubs false: _session_subagent_files; db nil: no claims.
func SessionDailyUsage(e *store.ColEnv, path string, parsed pyx.Dict, subs []string, haveSubs bool, db *platform.SQLDB, live map[int64]bool) pyx.Dict {
	if parsed == nil {
		parsed = Parse(e, path)
	}
	if !haveSubs {
		subs = ColDepSessionSubagentFiles(e, path)
	}
	merged := SessionMergedRequests(e, path, parsed, subs)
	if merged == nil {
		combined := pyx.Dict{}
		combined = MergeDailyUsage(combined, colObjOrEmpty(ColGet(parsed, "daily_usage")))
		for _, s := range subs {
			combined = MergeDailyUsage(combined, colObjOrEmpty(ColGet(Parse(e, s), "daily_usage")))
		}
		return combined
	}
	if db != nil {
		if live == nil {
			live = colLiveUsageOwners(db)
		}
		owner := colUsageOwnerID(path)
		counted, own := colClaimState(db, owner, merged.keys, live)
		if len(counted) > 0 || len(own) > 0 {
			merged = colNetOfCounted(merged, counted, own)
		}
		if live[StableHash63(owner)] {
			merged = colMergeReqs(merged, colRetainedRequests(db, owner, merged.keys))
		}
	}
	return ClaimDailyUsage(merged)
}

// colEvidence is what _session_activity_evidence returns.
type colEvidence struct {
	DailyUsage  pyx.Dict // "daily_usage"
	ParentUsage pyx.Dict // "parent_usage"
	Calls       pyx.Dict // "calls"
	Metrics     pyx.Dict // "metrics"
	Bounds      []string // "bounds"
}

// colSessionActivityEvidence is _session_activity_evidence(filepath, parsed,
// subagent_files, conn, live_owners); nil when the transcript does not parse.
// parsed nil means None (parsed here); haveSubs false means subagent_files
// None; db nil means conn None.
func colSessionActivityEvidence(e *store.ColEnv, path string, parsed pyx.Dict, subs []string, haveSubs bool, db *platform.SQLDB, live map[int64]bool) *colEvidence {
	if parsed == nil {
		parsed = Parse(e, path)
		if parsed == nil {
			return nil
		}
	}
	if !haveSubs {
		subs = ColDepSessionSubagentFiles(e, path)
	}
	metrics := SessionDailyMetrics(e, parsed, subs)
	merged := SessionMergedRequests(e, path, parsed, subs)
	parent := parsed
	var dailyUsage pyx.Dict
	var callReqs *colReqs
	if merged == nil {
		dailyUsage = pyx.Dict{}
		dailyUsage = MergeDailyUsage(dailyUsage, colObjOrEmpty(ColGet(parsed, "daily_usage")))
		for _, s := range subs {
			dailyUsage = MergeDailyUsage(dailyUsage, colObjOrEmpty(ColGet(Parse(e, s), "daily_usage")))
		}
		callReqs = ReqsOf(ColGet(parsed, "request_usage"))
	} else {
		netMerged := merged
		if db != nil {
			if live == nil {
				live = colLiveUsageOwners(db)
			}
			owner := colUsageOwnerID(path)
			counted, own := colClaimState(db, owner, merged.keys, live)
			if len(counted) > 0 || len(own) > 0 {
				netMerged = colNetOfCounted(merged, counted, own)
				parent = ParsedNetOfCounted(parsed, counted, own)
				metrics = colNetReplayedMessages(metrics, ReqsOf(ColGet(parsed, "request_usage")),
					ReqsOf(ColGet(parent, "request_usage")))
			}
			if live[StableHash63(owner)] {
				retained := colRetainedRequests(db, owner, merged.keys)
				if retained.len() > 0 {
					netMerged = colMergeReqs(netMerged, retained)
					base := ReqsOf(ColGet(parent, "request_usage"))
					parent = colParsedWithRequests(parent, colMergeReqs(base, retained))
				}
			}
		}
		dailyUsage = ClaimDailyUsage(netMerged)
		callReqs = netMerged
	}
	calls := DailyCalls(parent, callReqs)
	return &colEvidence{
		DailyUsage:  dailyUsage,
		ParentUsage: colObjOrEmpty(ColGet(parent, "daily_usage")),
		Calls:       calls,
		Metrics:     metrics,
		Bounds:      ActivityBounds(dailyUsage, ColGet(parent, "daily_usage"), metrics),
	}
}

// DailyCalls is `calls = dict(parsed.get("daily_calls") or {})` plus one
// per counted, dated, non-advisor request.
func DailyCalls(parsed pyx.Dict, reqs *colReqs) pyx.Dict {
	calls := ledger.ColCopyObj(colObjOrEmpty(ColGet(parsed, "daily_calls")))
	if reqs == nil {
		return calls
	}
	for _, k := range reqs.keys {
		u := reqs.m[k]
		if store.ColTruthy(ColGet(u, "advisor")) || !store.ColTruthy(GetDef(u, "n", int64(1))) || !store.ColTruthy(ColGet(u, "day")) {
			continue
		}
		day, ok := ColGet(u, "day").(string)
		if !ok {
			store.ColFail("request_day_not_str")
		}
		calls = quality.JsonObjSet(calls, day, colAddNum(GetDef(calls, day, int64(0)), int64(1)))
	}
	return calls
}
