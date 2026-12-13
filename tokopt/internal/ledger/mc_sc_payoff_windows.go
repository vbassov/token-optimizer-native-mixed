//go:build windows

package ledger

// mc_sc_payoff_windows.go: the payoff scan behind `tokopt subagent-cache`
// (skills/token-optimizer/scripts/_measure/cache_policy.py):
//
//	subagent_cache_payoff        mcScPayoff
//	_subagent_cache_payoff_zero  mcScPayoffZero
//	subagent_cache_scan_run      McScScanCompute + (*McScScan).commit
//	sessions._extract_agent_type McScAgentType
//
// The scan reads the user's own sidechain transcripts and prices them with
// the active tier. A Python exception inside the payoff's try block is an
// honest zero (dbcore.SsMiscAbort); a value this port cannot judge hands off.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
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
func mcScPayoffZero(days int64) pyx.Dict {
	return pyx.Dict{
		{K: "window_days", V: days}, {K: "estimate", V: true},
		{K: "subagent_requests", V: int64(0)},
		{K: "subagent_5m_cache_writes", V: int64(0)}, {K: "write_tokens_5m", V: int64(0)},
		{K: "would_have_been_reads", V: int64(0)}, {K: "missed_read_tokens", V: int64(0)},
		{K: "within_agent_tokens", V: int64(0)}, {K: "across_spawn_tokens", V: int64(0)},
		{K: "subagent_1h_cache_writes", V: int64(0)}, {K: "write_tokens_1h", V: int64(0)},
		{K: "realized_reads", V: int64(0)}, {K: "realized_read_tokens", V: int64(0)},
		{K: "savings_usd_est", V: 0.0}, {K: "extra_write_cost_usd_est", V: 0.0},
		{K: "net_usd_est", V: 0.0},
		{K: "spawns", V: int64(0)}, {K: "groups", V: int64(0)}, {K: "groups_with_shared_prefix", V: int64(0)},
		{K: "agent_type_recorded_spawns", V: int64(0)},
		{K: "grouping", V: mcScGroupingNone},
		{K: "partial", V: false},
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
func mcScPayoff(x *keepwarm.McScEnv, days int64, now float64, since *float64, budget float64, maxFiles int) (res pyx.Dict) {
	if _, raised := platform.CatchAs[dbcore.SsMiscAbort](func() { res = mcScPayoffScan(x, days, now, since, budget, maxFiles) }); raised {
		return mcScPayoffZero(days) // except Exception: return zero
	}
	return res
}

// mcScPayoffScan is subagent_cache_payoff's body; dbcore.SsMiscAbort is the
// exception its caller turns into the zero payoff.
func mcScPayoffScan(x *keepwarm.McScEnv, days int64, now float64, since *float64, budget float64, maxFiles int) pyx.Dict {
	zero := mcScPayoffZero(days)
	var deadline time.Time
	if budget >= 0 {
		deadline = time.Now().Add(time.Duration(budget * float64(time.Second)))
	}
	outOfTime := func() bool { return !deadline.IsZero() && !time.Now().Before(deadline) }
	partial := func(why string) pyx.Dict {
		return append(quality.JsonObjSet(zero, "partial", true), pyx.DictItem{K: "partial_reason", V: why})
	}

	projectsBase := filepath.Join(x.E.ClaudeDir, "projects")
	if _, err := os.Stat(projectsBase); err != nil {
		return zero
	}
	cutoff := now - float64(days)*86400

	entries, err := quality.ColListDir(projectsBase)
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
		for _, jf := range McScRGlobJSONL(projectDir) {
			st, err := os.Stat(jf)
			if err != nil {
				continue
			}
			if mt := keepwarm.ColStatMtime(st); mt >= cutoff {
				candidates = append(candidates, mcScCandidate{mt, jf, ent.Name()})
			}
		}
	}
	if maxFiles >= 0 && len(candidates) > maxFiles {
		return partial("file cap exceeded (" + pyx.Itoa64(int64(len(candidates))) + " > " + pyx.Itoa64(int64(maxFiles)) + ")")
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
		if x.Dk.IsPriced(model) {
			mdl = model.(string)
		}
		card := x.Dk.Card(mdl)
		w5 := transcript.ModelCost(card, transcript.Buckets{Cc: tokens, Cc1h: 0, Cc5m: tokens}, false, true)
		rd := transcript.ModelCost(card, transcript.Buckets{Cr: tokens}, false, false)
		w1 := transcript.ModelCost(card, transcript.Buckets{Cc: tokens, Cc1h: tokens, Cc5m: 0}, false, true)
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
			if v, _ := store.ColClassifyJSONLIsSidechain(jf, 200); v == nil || !*v {
				continue
			}
		}
		parsed := ColParseSessionShared(x.E, jf) // read only
		if len(parsed) == 0 || !pyx.PtQTruthy(pyx.DictGetOr(parsed, "is_sidechain", nil)) {
			continue
		}
		var reqs []mcScReq
		ru := pyx.DictGetOr(parsed, "request_usage", nil)
		if pyx.PtQTruthy(ru) {
			ruObj, isObj := ru.(pyx.Dict)
			if !isObj {
				SsMiscAbortNow() // .values(): AttributeError
			}
			for _, kv := range ruObj {
				u, isObj := kv.V.(pyx.Dict)
				if !isObj {
					SsMiscAbortNow() // u.get: AttributeError
				}
				tsV := pyx.DictGetOr(u, "ts", nil)
				tsS, isStr := tsV.(string)
				if pyx.PtQTruthy(pyx.DictGetOr(u, "advisor", nil)) || !pyx.PtQTruthy(tsV) || !isStr {
					continue
				}
				ts, ok := mcScISOTimestamp(tsS)
				if !ok {
					continue
				}
				cc5 := SsPyIntOr(pyx.DictGetOr(u, "cc_5m", nil), 0)
				cc1 := SsPyIntOr(pyx.DictGetOr(u, "cc_1h", nil), 0)
				cr := SsPyIntOr(pyx.DictGetOr(u, "cr", nil), 0)
				cc := max(SsPyIntOr(pyx.DictGetOr(u, "cc", nil), 0), cc5+cc1)
				reqs = append(reqs, mcScReq{ts: ts, cc5: cc5, cc1: cc1, cr: cr, cc: cc, model: pyx.DictGetOr(u, "model", nil)})
			}
		}
		if len(reqs) == 0 {
			continue
		}
		sort.SliceStable(reqs, func(i, j int) bool { return reqs[i].ts < reqs[j].ts })
		agent := McScAgentType(jf)
		recorded := agent != "unknown"
		spawnCount++
		if recorded {
			recordedCount++
		}
		var model any = "unknown"
		for _, r := range reqs {
			if pyx.PtQTruthy(r.model) {
				model = r.model
				break
			}
		}
		ms, isStr := model.(string)
		if !isStr {
			pyx.Fail("subagent model id that is not a str")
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
			pyx.Itoa64(spawnCount-recordedCount) + " of " + pyx.Itoa64(spawnCount) + " spawns; " +
			"those are grouped by project+model)"
	}
	round6 := func(f float64) float64 { return pyx.RoundN(pyx.Fl(f), 6).Float() }
	return pyx.Dict{
		{K: "window_days", V: days}, {K: "estimate", V: true},
		{K: "subagent_requests", V: totalRequests},
		{K: "subagent_5m_cache_writes", V: writes5m},
		{K: "write_tokens_5m", V: tokens5m},
		{K: "would_have_been_reads", V: wouldReads},
		{K: "missed_read_tokens", V: withinTokens + acrossTokens},
		{K: "within_agent_tokens", V: withinTokens},
		{K: "across_spawn_tokens", V: acrossTokens},
		{K: "subagent_1h_cache_writes", V: writes1h},
		{K: "write_tokens_1h", V: tokens1h},
		{K: "realized_reads", V: realizedReads},
		{K: "realized_read_tokens", V: realizedTokens},
		{K: "savings_usd_est", V: round6(savingsUSD)},
		{K: "extra_write_cost_usd_est", V: round6(extraUSD)},
		{K: "net_usd_est", V: round6(float64(savingsUSD - extraUSD))},
		{K: "spawns", V: spawnCount},
		{K: "groups", V: int64(len(order))},
		{K: "groups_with_shared_prefix", V: sharedGroups},
		{K: "agent_type_recorded_spawns", V: recordedCount},
		{K: "grouping", V: agentNote},
		{K: "partial", V: false},
	}
}

// mcScISOTimestamp is datetime.fromisoformat(ts.replace("Z", "+00:00")).timestamp():
// an aware value is total_seconds() of the microsecond delta, a naive one
// mktime's whole seconds plus microsecond / 1e6.
func mcScISOTimestamp(raw string) (float64, bool) {
	us, ok := ColCtdParseISO(raw)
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

// McScRGlobJSONL is list(Path(root).rglob("*.jsonl")) as CPython 3.12 walks
// it: the root, then each directory's subdirectories in Path.walk order
// (top-down, symlinked directories not entered), each listed in os.scandir
// order for names matching *.jsonl (case-insensitive). Unreadable
// directories are skipped silently.
func McScRGlobJSONL(root string) []string {
	var dirs []string
	dirs = append(dirs, root)
	stack := []string{root}
	for len(stack) > 0 {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entries, err := quality.ColListDir(dir)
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
		entries, err := quality.ColListDir(dir)
		if err != nil {
			continue
		}
		for _, ent := range entries {
			if !ColGlobJSONL(ent.Name()) {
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

// McScAgentType is sessions._extract_agent_type(path): "Auto-Compaction",
// the .meta.json agentType, or "unknown". A decode error escapes (dbcore.SsMiscAbort).
func McScAgentType(path string) string {
	stem := platform.PathStem(path)
	if strings.Contains(stem, "acompact") {
		return "Auto-Compaction"
	}
	meta := ColCtdWithoutSuffix(path) + ".meta.json"
	f := platform.ReadJSONOrSkip(meta, false)
	switch f.State {
	case platform.JsonFileOK:
	case platform.JsonFileBadUTF8:
		SsMiscAbortNow() // UnicodeDecodeError is not caught there
	default:
		return "unknown" // missing, JSONDecodeError or OSError
	}
	o, isObj := f.V.(pyx.Dict)
	if !isObj {
		SsMiscAbortNow() // meta.get: AttributeError
	}
	at := pyx.DictGetOr(o, "agentType", "")
	if !pyx.PtQTruthy(at) {
		return "unknown"
	}
	s, isStr := at.(string)
	if !isStr {
		pyx.Fail("agentType that is not a str")
	}
	return s
}

// ---- subagent_cache_scan_run -----------------------------------------------------

// McScScan is a scan that ran: the verdict record still to be written and the
// lock token to free.
type McScScan struct {
	Rec   pyx.Dict
	lock  string
	token string
}

// McScScanCompute is subagent_cache_scan_run(now, since_ts, token) up to its
// finally block: nil when the lock is held. A lock it took itself is freed
// again when a hand-off panic passes through.
func McScScanCompute(x *keepwarm.McScEnv, now float64, since *float64, token string) (scan *McScScan) {
	lock := filepath.Join(x.E.SnapDir, SsSCScanLockName)
	if token == "" {
		t, ok := SsMiscLockAcquire(lock, SsSCLockStale, now)
		if !ok {
			return nil
		}
		token = t
		defer func() {
			if r := recover(); r != nil {
				SsMiscLockRelease(lock, token)
				panic(r)
			}
		}()
	}
	defer SsMiscLockHeartbeat(lock, token)()
	var sinceV any
	if since != nil {
		sinceV = *since
	}
	payoff := mcScPayoff(x, 30, now, since, mcScScanBudget, mcScScanMaxFiles)
	rec := pyx.Dict{{K: "version", V: int64(1)}, {K: "ts", V: now}, {K: "complete", V: false},
		{K: "since_ts", V: sinceV}, {K: "window_days", V: int64(30)}, {K: "payoff", V: nil}, {K: "reason", V: nil}}
	if pyx.PtQTruthy(pyx.DictGetOr(payoff, "partial", nil)) {
		why := pyx.DictGetOr(payoff, "partial_reason", nil)
		if !pyx.PtQTruthy(why) {
			why = "partial scan"
		}
		rec = quality.JsonObjSet(rec, "reason", why)
	} else {
		rec = quality.JsonObjSet(rec, "complete", true)
		rec = quality.JsonObjSet(rec, "payoff", payoff)
	}
	return &McScScan{Rec: rec, lock: lock, token: token}
}

// commit is the scan's finally: write the verdict, free the lock.
func (s *McScScan) Commit(x *keepwarm.McScEnv) {
	SsMiscWriteJSONAtomic(filepath.Join(x.E.SnapDir, SsSCVerdictName), s.Rec, ".subagent_verdict.")
	SsMiscLockRelease(s.lock, s.token)
}

// abandon frees the lock without writing (a hand-off after the scan).
func (s *McScScan) Abandon() {
	defer func() { _ = recover() }()
	SsMiscLockRelease(s.lock, s.token)
}

// McScFloorDiv is Python's a // b for b > 0.
func McScFloorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && a < 0 {
		q--
	}
	return q
}
