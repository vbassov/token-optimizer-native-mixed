//go:build windows

package main

// mc_sc_payoff_windows.go: the payoff scan behind `tokopt subagent-cache`
// (skills/token-optimizer/scripts/_measure/cache_policy.py):
//
//	subagent_cache_payoff        mcScPayoff
//	_subagent_cache_payoff_zero  mcScPayoffZero
//	subagent_cache_scan_run      mcScScanCompute + (*mcScScan).commit
//	sessions._extract_agent_type mcScAgentType
//
// The scan reads the user's own sidechain transcripts and prices them with
// the active tier. A Python exception inside the payoff's try block is an
// honest zero (ssMiscAbort); a value this port cannot judge hands off.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	mcScGapLow       = 300   // _SUBAGENT_CACHE_GAP_LOW
	mcScGapHigh      = 3600  // _SUBAGENT_CACHE_GAP_HIGH
	mcScScanBudget   = 120.0 // _SUBAGENT_CACHE_SCAN_BUDGET_SECONDS
	mcScScanMaxFiles = 20000 // _SUBAGENT_CACHE_SCAN_MAX_FILES
	mcScSilentCap    = 4000  // _SUBAGENT_SCAN_MAX_FILES (max_files=None)
	mcScGroupingNone = "project+model (agent type not recorded in these transcripts)"
)

// mcScPayoffZero is _subagent_cache_payoff_zero(days).
func mcScPayoffZero(days int64) jsonObj {
	return jsonObj{
		{"window_days", days}, {"estimate", true},
		{"subagent_requests", int64(0)},
		{"subagent_5m_cache_writes", int64(0)}, {"write_tokens_5m", int64(0)},
		{"would_have_been_reads", int64(0)}, {"missed_read_tokens", int64(0)},
		{"within_agent_tokens", int64(0)}, {"across_spawn_tokens", int64(0)},
		{"subagent_1h_cache_writes", int64(0)}, {"write_tokens_1h", int64(0)},
		{"realized_reads", int64(0)}, {"realized_read_tokens", int64(0)},
		{"savings_usd_est", 0.0}, {"extra_write_cost_usd_est", 0.0},
		{"net_usd_est", 0.0},
		{"spawns", int64(0)}, {"groups", int64(0)}, {"groups_with_shared_prefix", int64(0)},
		{"agent_type_recorded_spawns", int64(0)},
		{"grouping", mcScGroupingNone},
		{"partial", false},
	}
}

// mcScCandidate is one (mtime, jf, project_dir.name) tuple.
type mcScCandidate struct {
	mtime   float64
	path    string
	project string
}

// mcScReq is one priced request of a spawn.
type mcScReq struct {
	ts               float64
	cc5, cc1, cr, cc int64
	model            any
}

type mcScGroupKey struct{ project, agent, model string }

// mcScPayoff is subagent_cache_payoff(days, now, since_ts, time_budget,
// max_files): budget < 0 is time_budget=None, maxFiles < 0 is max_files=None.
func mcScPayoff(x *mcScEnv, days int64, now float64, since *float64, budget float64, maxFiles int) (res jsonObj) {
	if _, raised := catchAs[ssMiscAbort](func() { res = mcScPayoffScan(x, days, now, since, budget, maxFiles) }); raised {
		return mcScPayoffZero(days) // except Exception: return zero
	}
	return res
}

// mcScPayoffScan is subagent_cache_payoff's body; ssMiscAbort is the
// exception its caller turns into the zero payoff.
func mcScPayoffScan(x *mcScEnv, days int64, now float64, since *float64, budget float64, maxFiles int) jsonObj {
	zero := mcScPayoffZero(days)
	var deadline time.Time
	if budget >= 0 {
		deadline = time.Now().Add(time.Duration(budget * float64(time.Second)))
	}
	outOfTime := func() bool { return !deadline.IsZero() && !time.Now().Before(deadline) }
	partial := func(why string) jsonObj {
		return append(jsonObjSet(zero, "partial", true), jsonKV{"partial_reason", why})
	}

	projectsBase := filepath.Join(x.e.claudeDir, "projects")
	if _, err := os.Stat(projectsBase); err != nil {
		return zero
	}
	cutoff := now - float64(days)*86400

	entries, err := colListDir(projectsBase)
	if err != nil {
		return zero // iterdir() raised inside the try
	}
	var candidates []mcScCandidate
	for _, ent := range entries {
		projectDir := filepath.Join(projectsBase, ent.Name())
		if st, err := os.Stat(projectDir); err != nil || !st.IsDir() {
			continue
		}
		if outOfTime() {
			return partial("time budget exceeded")
		}
		for _, jf := range mcScRGlobJSONL(projectDir) {
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if mt := colStatMtime(st); mt >= cutoff {
				candidates = append(candidates, mcScCandidate{mt, jf, ent.Name()})
			}
		}
	}
	if maxFiles >= 0 && len(candidates) > maxFiles {
		return partial("file cap exceeded (" + itoa64(int64(len(candidates))) + " > " + itoa64(int64(maxFiles)) + ")")
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].mtime > candidates[j].mtime })
	limit := mcScSilentCap
	if maxFiles >= 0 {
		limit = maxFiles
	}
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}

	// _price(model, tokens): (write_5m, read, write_1h), per_request=False.
	price := func(model any, tokens int64) (float64, float64, float64) {
		mdl := "sonnet" // _default_model_for_runtime()
		if x.dk.isPriced(model) {
			mdl = model.(string)
		}
		card := x.dk.card(mdl)
		w5 := modelCost(card, buckets{cc: tokens, cc1h: 0, cc5m: tokens}, false, true)
		rd := modelCost(card, buckets{cr: tokens}, false, false)
		w1 := modelCost(card, buckets{cc: tokens, cc1h: tokens, cc5m: 0}, false, true)
		return w5, rd, w1
	}

	// 1. Collect spawns (one sidechain transcript = one spawn) into groups.
	groups := map[mcScGroupKey][][]mcScReq{}
	var order []mcScGroupKey
	spawnCount, recordedCount := int64(0), int64(0)
	for _, cand := range candidates {
		if outOfTime() {
			return partial("time budget exceeded")
		}
		jf := cand.path
		if filepath.Base(filepath.Dir(jf)) != "subagents" {
			if v, _ := colClassifyJSONLIsSidechain(jf, 200); v == nil || !*v {
				continue
			}
		}
		parsed := colParseSession(x.e, jf)
		if len(parsed) == 0 || !ptQTruthy(ptQGet(parsed, "is_sidechain", nil)) {
			continue
		}
		var reqs []mcScReq
		ru := ptQGet(parsed, "request_usage", nil)
		if ptQTruthy(ru) {
			ruObj, isObj := ru.(jsonObj)
			if !isObj {
				ssMiscAbortNow() // .values(): AttributeError
			}
			for _, kv := range ruObj {
				u, isObj := kv.v.(jsonObj)
				if !isObj {
					ssMiscAbortNow() // u.get: AttributeError
				}
				tsV := ptQGet(u, "ts", nil)
				tsS, isStr := tsV.(string)
				if ptQTruthy(ptQGet(u, "advisor", nil)) || !ptQTruthy(tsV) || !isStr {
					continue
				}
				ts, ok := mcScISOTimestamp(tsS)
				if !ok {
					continue
				}
				cc5 := ssPyIntOr(ptQGet(u, "cc_5m", nil), 0)
				cc1 := ssPyIntOr(ptQGet(u, "cc_1h", nil), 0)
				cr := ssPyIntOr(ptQGet(u, "cr", nil), 0)
				cc := max(ssPyIntOr(ptQGet(u, "cc", nil), 0), cc5+cc1)
				reqs = append(reqs, mcScReq{ts: ts, cc5: cc5, cc1: cc1, cr: cr, cc: cc, model: ptQGet(u, "model", nil)})
			}
		}
		if len(reqs) == 0 {
			continue
		}
		sort.SliceStable(reqs, func(i, j int) bool { return reqs[i].ts < reqs[j].ts })
		agent := mcScAgentType(jf)
		recorded := agent != "unknown"
		spawnCount++
		if recorded {
			recordedCount++
		}
		var model any = "unknown"
		for _, r := range reqs {
			if ptQTruthy(r.model) {
				model = r.model
				break
			}
		}
		ms, isStr := model.(string)
		if !isStr {
			ptQFail("subagent model id that is not a str")
		}
		key := mcScGroupKey{cand.project, "", ms}
		if recorded {
			key.agent = agent
		}
		if _, seen := groups[key]; !seen {
			order = append(order, key)
		}
		groups[key] = append(groups[key], reqs)
	}

	// 2. Walk each group chronologically.
	var totalRequests, writes5m, tokens5m, wouldReads, withinTokens, acrossTokens int64
	var writes1h, tokens1h, realizedReads, realizedTokens, sharedGroups int64
	savingsUSD, extraUSD := 0.0, 0.0
	counted := func(ts float64) bool { return ts >= cutoff && (since == nil || ts >= *since) }
	type event struct {
		ts     float64
		si, ri int
	}
	for _, key := range order {
		spawns := groups[key]
		shared := int64(0)
		if len(spawns) >= 2 {
			shared = spawns[0][0].cr + spawns[0][0].cc
			for _, sp := range spawns[1:] {
				shared = min(shared, sp[0].cr+sp[0].cc)
			}
		}
		if shared > 0 {
			sharedGroups++
		}
		var events []event
		for si, sp := range spawns {
			for ri, r := range sp {
				events = append(events, event{r.ts, si, ri})
			}
		}
		sort.Slice(events, func(i, j int) bool {
			a, b := events[i], events[j]
			if a.ts != b.ts {
				return a.ts < b.ts
			}
			if a.si != b.si {
				return a.si < b.si
			}
			return a.ri < b.ri
		})
		var latest *float64
		lastRegime := ""
		for _, ev := range events {
			r := spawns[ev.si][ev.ri]
			isFirst := ev.ri == 0
			var prev *float64
			if isFirst {
				prev = latest
			} else {
				p := spawns[ev.si][ev.ri-1].ts
				prev = &p
			}
			inGap := false
			if prev != nil {
				gap := ev.ts - *prev
				inGap = mcScGapLow <= gap && gap <= mcScGapHigh
			}
			cc5, cc1, cr := r.cc5, r.cc1, r.cr
			regime1h := lastRegime == "1h"
			if cc5 > 0 || cc1 > 0 {
				regime1h = cc1 > 0
			}
			if counted(ev.ts) {
				if cc5 > 0 || cc1 > 0 || cr > 0 {
					totalRequests++
				}
				if cc5 > 0 {
					writes5m++
					tokens5m += cc5
					w5, _, w1 := price(r.model, cc5)
					extraUSD = float64(extraUSD + float64(w1-w5))
					if inGap {
						credited := cc5
						if isFirst {
							credited = min(cc5, shared)
						}
						if credited > 0 {
							wouldReads++
							cw5, crd, _ := price(r.model, credited)
							savingsUSD = float64(savingsUSD + float64(cw5-crd))
							if isFirst {
								acrossTokens += credited
							} else {
								withinTokens += credited
							}
						}
					}
				}
				if cc1 > 0 {
					writes1h++
					tokens1h += cc1
					w5, _, w1 := price(r.model, cc1)
					extraUSD = float64(extraUSD + float64(w1-w5))
				}
				if regime1h && cr > 0 && inGap {
					realizedReads++
					realizedTokens += cr
					w5, rd, _ := price(r.model, cr)
					savingsUSD = float64(savingsUSD + float64(w5-rd))
				}
			}
			if cc5 > 0 || cc1 > 0 {
				if cc1 > 0 {
					lastRegime = "1h"
				} else {
					lastRegime = "5m"
				}
			}
			if latest == nil || ev.ts > *latest {
				t := ev.ts
				latest = &t
			}
		}
	}

	agentNote := ""
	switch {
	case spawnCount == 0:
		agentNote = mcScGroupingNone
	case recordedCount == spawnCount:
		agentNote = "project+agent type+model"
	case recordedCount == 0:
		agentNote = mcScGroupingNone
	default:
		agentNote = "project+agent type+model (agent type not recorded for " +
			itoa64(spawnCount-recordedCount) + " of " + itoa64(spawnCount) + " spawns; " +
			"those are grouped by project+model)"
	}
	round6 := func(f float64) float64 { return pyRoundN(pyFl(f), 6).float() }
	return jsonObj{
		{"window_days", days}, {"estimate", true},
		{"subagent_requests", totalRequests},
		{"subagent_5m_cache_writes", writes5m},
		{"write_tokens_5m", tokens5m},
		{"would_have_been_reads", wouldReads},
		{"missed_read_tokens", withinTokens + acrossTokens},
		{"within_agent_tokens", withinTokens},
		{"across_spawn_tokens", acrossTokens},
		{"subagent_1h_cache_writes", writes1h},
		{"write_tokens_1h", tokens1h},
		{"realized_reads", realizedReads},
		{"realized_read_tokens", realizedTokens},
		{"savings_usd_est", round6(savingsUSD)},
		{"extra_write_cost_usd_est", round6(extraUSD)},
		{"net_usd_est", round6(float64(savingsUSD - extraUSD))},
		{"spawns", spawnCount},
		{"groups", int64(len(order))},
		{"groups_with_shared_prefix", sharedGroups},
		{"agent_type_recorded_spawns", recordedCount},
		{"grouping", agentNote},
		{"partial", false},
	}
}

// mcScISOTimestamp is datetime.fromisoformat(ts.replace("Z", "+00:00")).timestamp():
// an aware value is total_seconds() of the microsecond delta, a naive one
// mktime's whole seconds plus microsecond / 1e6.
func mcScISOTimestamp(raw string) (float64, bool) {
	us, ok := colCtdParseISO(raw)
	if !ok {
		return 0, false
	}
	s := strings.ReplaceAll(raw, "Z", "+00:00")
	if len(s) > 11 && strings.ContainsAny(s[11:], "+-") {
		return float64(us) / 1e6, true
	}
	sec := us / 1_000_000
	frac := us % 1_000_000
	if frac < 0 {
		sec, frac = sec-1, frac+1_000_000
	}
	return float64(float64(sec) + float64(frac)/1e6), true
}

// mcScRGlobJSONL is list(Path(root).rglob("*.jsonl")) as CPython 3.12 walks
// it: the root, then each directory's subdirectories in Path.walk order
// (top-down, symlinked directories not entered), each listed in os.scandir
// order for names matching *.jsonl (case-insensitive). Unreadable
// directories are skipped silently.
func mcScRGlobJSONL(root string) []string {
	var dirs []string
	dirs = append(dirs, root)
	stack := []string{root}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := colListDir(dir)
		if err != nil {
			continue
		}
		var sub []string
		for _, ent := range entries {
			if mcScIsWalkDir(dir, ent) {
				sub = append(sub, filepath.Join(dir, ent.Name()))
			}
		}
		dirs = append(dirs, sub...)
		for i := len(sub) - 1; i >= 0; i-- {
			stack = append(stack, sub[i])
		}
	}
	var out []string
	seen := map[string]bool{}
	for _, dir := range dirs {
		entries, err := colListDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !colGlobJSONL(ent.Name()) {
				continue
			}
			p := filepath.Join(dir, ent.Name())
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// mcScIsWalkDir is DirEntry.is_dir(follow_symlinks=False): a real directory
// or a junction (a mount point is not a symlink to os.DirEntry), never a symlink.
func mcScIsWalkDir(dir string, ent os.DirEntry) bool {
	t := ent.Type()
	switch {
	case t&os.ModeSymlink != 0:
		return false
	case t.IsDir():
		return true
	case t&os.ModeIrregular != 0:
		st, err := os.Stat(filepath.Join(dir, ent.Name()))
		return err == nil && st.IsDir()
	}
	return false
}

// mcScAgentType is sessions._extract_agent_type(path): "Auto-Compaction",
// the .meta.json agentType, or "unknown". A decode error escapes (ssMiscAbort).
func mcScAgentType(path string) string {
	stem := pathStem(path)
	if strings.Contains(stem, "acompact") {
		return "Auto-Compaction"
	}
	meta := colCtdWithoutSuffix(path) + ".meta.json"
	f := ptQReadJSON(meta, false)
	switch f.state {
	case jsonFileOK:
	case jsonFileBadUTF8:
		ssMiscAbortNow() // UnicodeDecodeError is not caught there
	default:
		return "unknown" // missing, JSONDecodeError or OSError
	}
	o, isObj := f.v.(jsonObj)
	if !isObj {
		ssMiscAbortNow() // meta.get: AttributeError
	}
	at := ptQGet(o, "agentType", "")
	if !ptQTruthy(at) {
		return "unknown"
	}
	s, isStr := at.(string)
	if !isStr {
		ptQFail("agentType that is not a str")
	}
	return s
}

// ---- subagent_cache_scan_run -----------------------------------------------------

// mcScScan is a scan that ran: the verdict record still to be written and the
// lock token to free.
type mcScScan struct {
	rec   jsonObj
	lock  string
	token string
}

// mcScScanCompute is subagent_cache_scan_run(now, since_ts, token) up to its
// finally block: nil when the lock is held. A lock it took itself is freed
// again when a hand-off panic passes through.
func mcScScanCompute(x *mcScEnv, now float64, since *float64, token string) (scan *mcScScan) {
	lock := filepath.Join(x.e.SnapDir, ssSCScanLockName)
	if token == "" {
		t, ok := ssMiscLockAcquire(lock, ssSCLockStale, now)
		if !ok {
			return nil
		}
		token = t
		defer func() {
			if r := recover(); r != nil {
				ssMiscLockRelease(lock, token)
				panic(r)
			}
		}()
	}
	var sinceV any
	if since != nil {
		sinceV = *since
	}
	payoff := mcScPayoff(x, 30, now, since, mcScScanBudget, mcScScanMaxFiles)
	rec := jsonObj{{"version", int64(1)}, {"ts", now}, {"complete", false},
		{"since_ts", sinceV}, {"window_days", int64(30)}, {"payoff", nil}, {"reason", nil}}
	if ptQTruthy(ptQGet(payoff, "partial", nil)) {
		why := ptQGet(payoff, "partial_reason", nil)
		if !ptQTruthy(why) {
			why = "partial scan"
		}
		rec = jsonObjSet(rec, "reason", why)
	} else {
		rec = jsonObjSet(rec, "complete", true)
		rec = jsonObjSet(rec, "payoff", payoff)
	}
	return &mcScScan{rec: rec, lock: lock, token: token}
}

// commit is the scan's finally: write the verdict, free the lock.
func (s *mcScScan) commit(x *mcScEnv) {
	ssMiscWriteJSONAtomic(filepath.Join(x.e.SnapDir, ssSCVerdictName), s.rec, ".subagent_verdict.")
	ssMiscLockRelease(s.lock, s.token)
}

// abandon frees the lock without writing (a hand-off after the scan).
func (s *mcScScan) abandon() {
	defer func() { _ = recover() }()
	ssMiscLockRelease(s.lock, s.token)
}

// mcScFloorDiv is Python's a // b for b > 0.
func mcScFloorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}
