package ledger

// col_counted_scan.go (P5a): transcript walks and event location of the
// counted ledger. Ports of counted_subagents.py (walk 114-128 through the
// native "counted" kind with its in-process memo, subagent_files 235-241,
// _stored_command 312-318, event_info 321-348, SessionScope 351-460) and
// counted_orphans.py (_parent 7-9, _event_details 12-20, group_events 23-84,
// assign 95-127, apply_scope 130-143), with fixture_context.benchmark_path /
// allowed_path (23-58).

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/valyala/fastjson"
)

// colCtdMarker is one "Full result archived" marker: (datetime or None, tokens or None).
type colCtdMarker struct {
	us     int64
	hasTS  bool
	tok    int64
	hasTok bool
}

// colCtdResult is one index_results row: (datetime, tool_use_id, tool name,
// command, pointer chars).
type colCtdResult struct {
	Us      int64
	tid     string
	hasTid  bool // tool_use_id is a str (else None)
	Name    string
	NameStr bool // the tool name is a str
	Cmd     string
	HasCmd  bool
	size    int64
	hasSize bool
}

// colCtdData is the decoded native "counted" result of one file state.
type colCtdData struct {
	Turns     []ColCtdTurn
	Compacts  []int64
	markers   []colCtdMarker
	markersOK bool // false: collecting markers raises in Python (or is not ported)
	Results   []colCtdResult
}

var colCtdMemo = map[string]*colCtdData{}

func colCtdEmpty() *colCtdData { return &colCtdData{markersOK: true} }

// colCtdNeedsResume is transcript_stream.needs_resume(path): only a file over
// LARGE_BYTES can need it, and that one is read through the transcript index.
func colCtdNeedsResume(path string) bool {
	return ColTSNeedsResume(path)
}

// ColCtdWalk is counted_subagents.walk / index_results for one file (both
// come from one native pass). A file that cannot be opened yields nothing.
func ColCtdWalk(path string, sidechain bool) *colCtdData {
	st, err := os.Stat(path)
	if err != nil {
		return colCtdEmpty()
	}
	if st.Size() > transcript.LargeBytes {
		// walk_transcript / index_transcript_results each read it through
		// open_transcript (one index pass per call) and are never memoized.
		r, err := quality.ColTSOpenIndexed(path)
		if err != nil {
			return colCtdEmpty()
		}
		defer r.Close()
		var p fastjson.Parser
		return colCtdDecode(transcript.ComputeCounted(r, sidechain, &p))
	}
	if st.IsDir() {
		return colCtdEmpty() // open(dir) raises OSError
	}
	abs := path
	if a, err := filepath.Abs(path); err == nil {
		abs = a
	}
	key := strings.ToLower(abs) + "|" + strconv.FormatInt(st.Size(), 10) + "|" +
		strconv.FormatInt(st.ModTime().UnixNano(), 10) + "|" + strconv.FormatBool(sidechain)
	if d, ok := colCtdMemo[key]; ok {
		return d
	}
	// In a dashboard build the result is kept across runs (db_filecache.go).
	scan := "counted"
	if sidechain {
		scan = "counted-sidechain"
	}
	fc := DbBuildFileCache
	version := int64(transcript.ScanVerCounted)
	size, mtime := st.Size(), st.ModTime().UnixNano()
	var raw []byte
	cached := false
	if fc != nil {
		raw, cached = fc.Lookup(scan, version, keepwarm.ColPathKey(path), size, mtime)
	}
	if !cached {
		f, err := os.Open(path)
		if err != nil {
			return colCtdEmpty()
		}
		var p fastjson.Parser
		raw = transcript.ComputeCounted(f, sidechain, &p)
		f.Close()
		if fc != nil {
			if s2, m2, ok := DbFileStat(path); ok && s2 == size && m2 == mtime {
				fc.Store(scan, version, keepwarm.ColPathKey(path), size, mtime, raw)
			}
		}
	}
	d := colCtdDecode(raw)
	if len(colCtdMemo) >= 512 {
		colCtdMemo = map[string]*colCtdData{}
	}
	colCtdMemo[key] = d
	return d
}

func colCtdISOUS(v pyx.Val) int64 {
	t, err := time.Parse("2006-01-02T15:04:05", pyx.StrVal(v))
	if err != nil {
		store.ColFail("counted_walk_timestamp")
	}
	return t.UnixMicro()
}

func colCtdDecode(raw []byte) *colCtdData {
	var p fastjson.Parser
	doc, err := p.ParseBytes(raw)
	if err != nil {
		store.ColFail("counted_walk_decode")
	}
	d := &colCtdData{}
	for _, t := range pyx.Items(pyx.Get(doc, "turns")) {
		a := pyx.Items(t)
		turn := ColCtdTurn{Us: colCtdISOUS(a[0])}
		if pyx.IsStr(a[1]) {
			turn.model, turn.modelOK = pyx.StrVal(a[1]), true
		}
		if !pyx.IsNone(a[2]) {
			turn.HasPrompt = true
			turn.prompt = a[2].GetInt64()
			for k, c := range pyx.Items(a[3]) {
				turn.Cc[k] = c.GetInt64()
			}
		}
		d.Turns = append(d.Turns, turn)
	}
	for _, c := range pyx.Items(pyx.Get(doc, "compacts")) {
		d.Compacts = append(d.Compacts, colCtdISOUS(c))
	}
	if m := pyx.Get(doc, "markers"); pyx.IsArr(m) {
		d.markersOK = true
		for _, mk := range pyx.Items(m) {
			a := pyx.Items(mk)
			var x colCtdMarker
			if !pyx.IsNone(a[0]) {
				x.us, x.hasTS = colCtdISOUS(a[0]), true
			}
			if !pyx.IsNone(a[1]) {
				x.tok, x.hasTok = a[1].GetInt64(), true
			}
			d.markers = append(d.markers, x)
		}
	}
	for _, r := range pyx.Items(pyx.Get(doc, "results")) {
		a := pyx.Items(r)
		x := colCtdResult{Us: colCtdISOUS(a[0])}
		if pyx.IsStr(a[1]) {
			x.tid, x.hasTid = pyx.StrVal(a[1]), true
		}
		if pyx.IsStr(a[2]) {
			x.Name, x.NameStr = pyx.StrVal(a[2]), true
		}
		if pyx.IsStr(a[3]) {
			x.Cmd, x.HasCmd = pyx.StrVal(a[3]), true
		}
		if !pyx.IsNone(a[4]) {
			x.size, x.hasSize = a[4].GetInt64(), true
		}
		d.Results = append(d.Results, x)
	}
	return d
}

// colCtdSubagentFiles is counted_subagents.subagent_files(path): "*.jsonl"
// in <path without suffix>/subagents, sorted as WindowsPaths (case-folded).
func colCtdSubagentFiles(path string) []string {
	folder := filepath.Join(ColCtdWithoutSuffix(path), "subagents")
	if !quality.ColIsDir(folder) {
		return nil
	}
	ents, err := quality.ColListDir(folder)
	if err != nil {
		return nil
	}
	var out []string
	for _, en := range ents {
		if ColGlobJSONL(en.Name()) {
			out = append(out, filepath.Join(folder, en.Name()))
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return strings.ToLower(out[a]) < strings.ToLower(out[b]) })
	return out
}

// ColCtdWithoutSuffix is Path(p).with_suffix("").
func ColCtdWithoutSuffix(p string) string {
	dir, base := filepath.Split(p)
	if i := strings.LastIndex(base, "."); i > 0 && i < len(base)-1 {
		base = base[:i]
	}
	return dir + base
}

// colCtdParent is counted_orphans._parent(path).
func colCtdParent(p string) string {
	dir := filepath.Dir(p)
	if filepath.Base(dir) == "subagents" {
		return ColCtdWithoutSuffix(filepath.Dir(dir)) + ".jsonl"
	}
	return p
}

// ColCtdStoredCommand is counted_subagents._stored_command(command).
func ColCtdStoredCommand(cmd string) string {
	red, ok := redact.RedactCredentials(cmd, false)
	if !ok {
		store.ColFail("counted_redact_command")
	}
	return pyx.RuneHead(red, 100)
}

// ---- fnmatch / fixture_context ---------------------------------------------------------

// ColFnmatchCase is fnmatch.fnmatchcase(name, pat) (*, ?, [seq], [!seq]).
func ColFnmatchCase(name, pat string) bool {
	return colFnmatchRunes([]rune(name), []rune(pat))
}

func colFnmatchRunes(s, p []rune) bool {
	for len(p) > 0 {
		switch p[0] {
		case '*':
			for len(p) > 0 && p[0] == '*' {
				p = p[1:]
			}
			if len(p) == 0 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if colFnmatchRunes(s[i:], p) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
			s, p = s[1:], p[1:]
		case '[':
			j := 1
			if j < len(p) && p[j] == '!' {
				j++
			}
			if j < len(p) && p[j] == ']' {
				j++
			}
			for j < len(p) && p[j] != ']' {
				j++
			}
			if j >= len(p) { // no closing bracket: a literal "["
				if len(s) == 0 || s[0] != '[' {
					return false
				}
				s, p = s[1:], p[1:]
				continue
			}
			if len(s) == 0 {
				return false
			}
			set := p[1:j]
			neg := len(set) > 0 && set[0] == '!'
			if neg {
				set = set[1:]
			}
			hit := false
			for k := 0; k < len(set); k++ {
				if k+2 < len(set) && set[k+1] == '-' {
					if s[0] >= set[k] && s[0] <= set[k+2] {
						hit = true
					}
					k += 2
					continue
				}
				if s[0] == set[k] {
					hit = true
				}
			}
			if hit == neg {
				return false
			}
			s, p = s[1:], p[j+1:]
		default:
			if len(s) == 0 || s[0] != p[0] {
				return false
			}
			s, p = s[1:], p[1:]
		}
	}
	return len(s) == 0
}

// ColCtdAllowedPath is fixture_context.allowed_path(path).
func ColCtdAllowedPath(p string) bool {
	text := strings.ReplaceAll(p, `\`, "/")
	bench := false
	if text != "" {
		for _, pat := range store.ColBenchTranscriptPatterns {
			if ColFnmatchCase(text, pat) {
				bench = true
				break
			}
		}
	}
	return !bench || store.ColHasUsage(p)
}

// ---- event_info ----------------------------------------------------------------------

// colCtdInfo is event_info's (kind, detail, scope marker / tool hash).
type colCtdInfo struct {
	kind   any
	detail any
	third  any
}

func ColCtdInClause(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// colCtdEventInfo is counted_subagents.event_info(conn, keys).
func colCtdEventInfo(db *platform.SqlDB, keys []string) (map[string]colCtdInfo, error) {
	out := map[string]colCtdInfo{}
	var se, ce []any
	for _, k := range keys {
		if len(k) > 3 && colCtdDigitsOnly(k[3:]) {
			n, err := strconv.ParseInt(k[3:], 10, 64)
			if err != nil {
				store.ColFail("counted_event_id_range")
			}
			switch k[:3] {
			case "se:":
				se = append(se, n)
			case "ce:":
				ce = append(ce, n)
			}
		}
	}
	for c := 0; c < len(se); c += 500 {
		part := se[c:min(c+500, len(se))]
		rows, err := db.Query("SELECT id, event_type, detail FROM savings_events WHERE id IN ("+ColCtdInClause(len(part))+")", part...)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out["se:"+colCtdIDStr(r[0])] = colCtdInfo{r[1], ColOr(r[2], ""), nil}
		}
	}
	for c := 0; c < len(ce); c += 500 {
		part := ce[c:min(c+500, len(ce))]
		rows, err := db.Query("SELECT id, feature, command_pattern, detail FROM compression_events WHERE id IN ("+ColCtdInClause(len(part))+")", part...)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			var marker any
			if r[1] == "first_read_skeleton" {
				if s, ok := ColOr(r[3], "").(string); ok && strings.HasSuffix(s, "; subagent") {
					marker = "missing-scope"
				}
			}
			out["ce:"+colCtdIDStr(r[0])] = colCtdInfo{r[1], ColOr(r[2], ""), marker}
		}
		rows, err = db.Query("SELECT event_id,tool_id_hash FROM first_read_confirmation_scopes WHERE event_id IN ("+ColCtdInClause(len(part))+")", part...)
		if err != nil {
			if platform.IsOperational(err) {
				continue
			}
			return nil, err
		}
		for _, r := range rows {
			k := "ce:" + colCtdIDStr(r[0])
			if cur, ok := out[k]; ok {
				out[k] = colCtdInfo{cur.kind, cur.detail, r[1]}
			}
		}
	}
	return out, nil
}

func colCtdDigitsOnly(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// colCtdIDStr is "%d" % rid for an INTEGER PRIMARY KEY value.
func colCtdIDStr(v any) string {
	n, ok := v.(int64)
	if !ok {
		store.ColFail("counted_event_id_type")
	}
	return strconv.FormatInt(n, 10)
}

// ---- SessionScope -----------------------------------------------------------------------

type ColCtdEvTS struct {
	Key string
	Ts  any
}

type ColCtdScope struct {
	files      []string
	location   map[string]int
	required   map[string]bool
	failClosed bool
	Unresolved map[string]bool
	walks      map[int]*colCtdData
}

type colCtdScoped struct {
	r     colCtdResult
	scope int // -1: the parent transcript
}

var (
	colCtdToolUseIDRx   = pyx.LazyPy(`\b(toolu_[A-Za-z0-9_\-]+)`, 0)
	colCtdArchiveDetail = pyx.LazyPy(`replaced (\S+) \(([\d,]+) chars`, 0)
)

func colCtdTidKey(r colCtdResult) string {
	if r.hasTid {
		return "s:" + r.tid
	}
	return "n"
}

// ColCtdNewScope is SessionScope(facade, conn, path, events).
func ColCtdNewScope(db *platform.SqlDB, path string, events []ColCtdEvTS) *ColCtdScope {
	s := &ColCtdScope{files: colCtdSubagentFiles(path), location: map[string]int{}, required: map[string]bool{},
		Unresolved: map[string]bool{}, walks: map[int]*colCtdData{}}
	if len(events) == 0 {
		return s
	}
	keys := make([]string, len(events))
	for i, ev := range events {
		keys[i] = ev.Key
	}
	info, err := colCtdEventInfo(db, keys)
	if err != nil {
		s.failClosed = true
		return s
	}
	for k, d := range info {
		if d.kind == "first_read_skeleton" && store.ColTruthy(d.third) {
			s.required[k] = true
		}
	}
	if len(s.files) == 0 {
		return s
	}
	var results []colCtdScoped
	for _, r := range ColCtdWalk(path, false).Results {
		results = append(results, colCtdScoped{r, -1})
	}
	for i, sub := range s.files {
		for _, r := range ColCtdWalk(sub, true).Results {
			results = append(results, colCtdScoped{r, i})
		}
	}
	byID := map[string]colCtdScoped{}
	for _, r := range results {
		if r.r.hasTid && r.r.tid != "" {
			byID[r.r.tid] = r
		}
	}
	used := map[string]bool{}
	stored := map[string]string{}
	sorted := append([]ColCtdEvTS(nil), events...)
	sort.SliceStable(sorted, func(a, b int) bool { return colCtdStrTS(sorted[a].Ts) < colCtdStrTS(sorted[b].Ts) })
	for _, ev := range sorted {
		evDT, ok := ColCtdEventUTC(ev.Ts)
		kind, known := info[ev.Key]
		if !ok || !known {
			continue
		}
		if s.required[ev.Key] {
			var hits []colCtdScoped
			scopes := map[int]bool{}
			for _, r := range results {
				if r.r.hasTid && r.r.tid != "" && kind.third == ColCtdSHA(r.r.tid) {
					hits = append(hits, r)
					scopes[r.scope] = true
				}
			}
			if len(scopes) == 1 && hits[0].scope >= 0 {
				s.place(ev.Key, hits[:1], evDT, used, true)
			}
			continue
		}
		detail := ""
		if store.ColTruthy(kind.detail) {
			d, isStr := kind.detail.(string)
			if !isStr {
				store.ColFail("counted_event_detail_type")
			}
			detail = d
		}
		var cands []colCtdScoped
		switch {
		case kind.kind == "tool_archive_reexpand":
			if m := pyx.ReSearch(colCtdToolUseIDRx(), detail); m != nil {
				g, _, _, _ := pyx.PyreGroup(m, 1)
				if hit, in := byID[g]; in {
					cands = []colCtdScoped{hit}
				}
			}
			s.place(ev.Key, cands, evDT, used, true)
			continue
		case kind.kind == "tool_archive":
			m := pyx.ReSearch(colCtdArchiveDetail(), detail)
			if m == nil {
				continue
			}
			tool, _, _, _ := pyx.PyreGroup(m, 1)
			digits, _, _, _ := pyx.PyreGroup(m, 2)
			digits = strings.ReplaceAll(digits, ",", "")
			if digits == "" {
				ColCtdRaise() // int("") raises ValueError out of SessionScope
			}
			chars, ok := colCtdAtoiASCII(digits)
			if !ok || len(digits) > 18 {
				store.ColFail("counted_archive_detail_size")
			}
			for _, r := range results {
				if r.r.NameStr && r.r.Name == tool && r.r.hasSize && r.r.size == chars {
					cands = append(cands, r)
				}
			}
		case strings.HasPrefix(ev.Key, "ce:") && detail != "":
			for _, r := range results {
				if !r.r.NameStr || r.r.Name != "Bash" || !r.r.HasCmd || r.r.Cmd == "" {
					continue
				}
				sc, in := stored[r.r.Cmd]
				if !in {
					sc = ColCtdStoredCommand(r.r.Cmd)
					stored[r.r.Cmd] = sc
				}
				if sc == detail {
					cands = append(cands, r)
				}
			}
		default:
			continue
		}
		s.place(ev.Key, cands, evDT, used, false)
	}
	return s
}

func ColCtdSHA(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// place is SessionScope._place.
func (s *ColCtdScope) place(key string, cands []colCtdScoped, ev int64, used map[string]bool, exact bool) {
	type near struct {
		gap float64
		r   colCtdScoped
	}
	var ns []near
	for _, r := range cands {
		if exact {
			ns = append(ns, near{0, r})
			continue
		}
		g := math.Abs(float64(r.r.Us-ev) / 1e6)
		if used[strconv.Itoa(r.scope)+"|"+colCtdTidKey(r.r)] || g > 120 {
			continue
		}
		ns = append(ns, near{g, r})
	}
	if !exact {
		sort.SliceStable(ns, func(a, b int) bool { return ns[a].gap < ns[b].gap })
	}
	if len(ns) == 0 {
		return
	}
	best := ns[0]
	rivals := map[int]bool{}
	for _, n := range ns {
		if n.gap <= best.gap+2 {
			rivals[n.r.scope] = true
		}
	}
	if len(rivals) > 1 {
		return
	}
	if !exact {
		used[strconv.Itoa(best.r.scope)+"|"+colCtdTidKey(best.r.r)] = true
	}
	if best.r.scope < 0 {
		return
	}
	s.location[key] = best.r.scope
}

// turnsFor is SessionScope.turns_for(key, parent_turns, parent_compacts).
func (s *ColCtdScope) TurnsFor(key string, turns []ColCtdTurn, compacts []int64) ([]ColCtdTurn, []int64, string) {
	index, ok := s.location[key]
	if !ok {
		if s.failClosed || s.required[key] {
			return nil, nil, "subagent"
		}
		return turns, compacts, "parent"
	}
	d, ok := s.walks[index]
	if !ok {
		d = ColCtdWalk(s.files[index], true)
		s.walks[index] = d
	}
	return d.Turns, d.Compacts, "subagent"
}

// colCtdSameResolved is Path(a).resolve() == Path(b).resolve() on Windows.
func colCtdSameResolved(a, b string) bool {
	return strings.EqualFold(filepath.Clean(quality.ColResolve(a)), filepath.Clean(quality.ColResolve(b)))
}

// applyScope is counted_orphans.apply_scope(scope, direct, parent).
func (s *ColCtdScope) ApplyScope(direct map[string]string, parent string) {
	s.Unresolved = map[string]bool{}
	for key, p := range direct {
		par := colCtdParent(p)
		switch {
		case !colCtdSameResolved(par, parent):
			s.Unresolved[key] = true
		case quality.ColSamePath(p, par):
			delete(s.location, key)
		default:
			idx := -1
			for i, f := range s.files { // {resolve(): index}: the last equal path wins
				if colCtdSameResolved(f, p) {
					idx = i
				}
			}
			if idx >= 0 {
				s.location[key] = idx
			} else {
				s.Unresolved[key] = true
			}
		}
	}
}

// ---- group_events -------------------------------------------------------------------

// ColCtdEvent is one _counted_candidate_events row.
type ColCtdEvent struct {
	Key   string
	Uuid  any // None or str
	Ts    any
	Tok   any
	cost  any
	model any
}

// colCtdGroup is one by_sess entry; none marks the None key.
type colCtdGroup struct {
	uuid string
	none bool
	evs  []ColCtdEvent
}

type colCtdGroups struct {
	order []*colCtdGroup
	index map[string]*colCtdGroup
}

func (g *colCtdGroups) add(uuid any, ev ColCtdEvent) {
	k, none := "s:", false
	s := ""
	switch x := uuid.(type) {
	case nil:
		k, none = "n", true
	case string:
		k, s = "s:"+x, x
	default:
		store.ColFail("counted_uuid_type")
	}
	grp, ok := g.index[k]
	if !ok {
		grp = &colCtdGroup{uuid: s, none: none}
		g.index[k] = grp
		g.order = append(g.order, grp)
	}
	grp.evs = append(grp.evs, ev)
}

// colCtdGlobLevel is one pathlib glob level under each of dirs: the entries
// match accepts (case-insensitive on Windows; directories only when wantDir),
// in scandir order.
func colCtdGlobLevel(dirs []string, match func(string) bool, wantDir bool) []string {
	var out []string
	for _, d := range dirs {
		ents, err := quality.ColListDir(d)
		if err != nil {
			continue
		}
		for _, en := range ents {
			if !match(en.Name()) {
				continue
			}
			p := filepath.Join(d, en.Name())
			if wantDir && !quality.ColIsDir(p) {
				continue
			}
			out = append(out, p)
		}
	}
	return out
}

func colCtdAny(string) bool { return true }

// colCtdGroupEvents is counted_orphans.group_events(facade, conn, events, resolve).
func colCtdGroupEvents(e *store.ColEnv, db *platform.SqlDB, events []ColCtdEvent, resolve bool) (*colCtdGroups, map[string]string) {
	groups := &colCtdGroups{index: map[string]*colCtdGroup{}}
	direct := map[string]string{}
	if !resolve {
		for _, ev := range events {
			groups.add(ev.Uuid, ev)
		}
		return groups, direct
	}
	var orphan []ColCtdEvent
	for _, ev := range events {
		if !store.ColTruthy(ev.Uuid) {
			orphan = append(orphan, ev)
		}
	}
	ids := map[string]any{}
	for _, ev := range orphan {
		if !strings.HasPrefix(ev.Key, "ce:") && !strings.HasPrefix(ev.Key, "se:") {
			continue
		}
		table := "savings_events"
		if strings.HasPrefix(ev.Key, "ce:") {
			table = "compression_events"
		}
		id, err := strconv.ParseInt(ev.Key[3:], 10, 64)
		if err != nil {
			store.ColFail("counted_event_id_range")
		}
		row, err := db.QueryRow("SELECT session_id FROM "+table+" WHERE id=?", id)
		if err != nil {
			ColCtdRaise()
		}
		var sid any
		if row != nil {
			sid = row[0]
		}
		ids[ev.Key] = sid
	}
	base := filepath.Join(e.ClaudeDir, "projects")
	var agentKeys []string
	agentIndex := map[string][]string{}
	if len(orphan) > 0 && colCtdExists(base) {
		lvl1 := colCtdGlobLevel([]string{base}, colCtdAny, true)
		lvl2 := colCtdGlobLevel(lvl1, colCtdAny, true)
		subs := colCtdGlobLevel(lvl2, func(n string) bool { return strings.EqualFold(n, "subagents") }, true)
		agents := colCtdGlobLevel(subs, func(n string) bool {
			l := strings.ToLower(n)
			return strings.HasPrefix(l, "agent-") && strings.HasSuffix(l, ".jsonl")
		}, false)
		for _, p := range agents {
			par := colCtdParent(p)
			if ColIsFile(par) && ColCtdAllowedPath(par) {
				stem := platform.PathStem(p)
				k := ""
				if len(stem) > 6 {
					k = stem[6:]
				}
				if _, seen := agentIndex[k]; !seen {
					agentKeys = append(agentKeys, k)
				}
				agentIndex[k] = append(agentIndex[k], p)
			}
		}
	}
	var noid []ColCtdEvent
	for _, ev := range events {
		if store.ColTruthy(ev.Uuid) {
			groups.add(ev.Uuid, ev)
			continue
		}
		sid := ids[ev.Key]
		var hits []string
		if store.ColTruthy(sid) {
			if s, ok := sid.(string); ok {
				hits = agentIndex[s]
			}
		}
		switch {
		case len(hits) == 1:
			direct[ev.Key] = hits[0]
			groups.add(platform.PathStem(colCtdParent(hits[0])), ev)
		case !store.ColTruthy(sid):
			noid = append(noid, ev)
		default:
			groups.add(nil, ev)
		}
	}
	if len(noid) == 0 {
		return groups, direct
	}
	nkeys := make([]string, len(noid))
	for i, ev := range noid {
		nkeys[i] = ev.Key
	}
	info, err := colCtdEventInfo(db, nkeys)
	if err != nil {
		ColCtdRaise()
	}
	commands := map[string]string{}
	values := map[string]bool{}
	for k, d := range info {
		if strings.HasPrefix(k, "ce:") && store.ColTruthy(d.detail) {
			if s, ok := d.detail.(string); ok {
				commands[k] = s
				values[s] = true
			}
		}
	}
	type hit struct {
		us   int64
		path string
		tid  colCtdResult
	}
	hits := map[string][]hit{}
	paths := colCtdGlobLevel(colCtdGlobLevel([]string{base}, colCtdAny, true), ColGlobJSONL, false)
	for _, k := range agentKeys {
		paths = append(paths, agentIndex[k]...)
	}
	for _, p := range paths {
		if !ColCtdAllowedPath(colCtdParent(p)) {
			continue
		}
		for _, r := range ColCtdWalk(p, filepath.Base(filepath.Dir(p)) == "subagents").Results {
			if r.NameStr && r.Name == "Bash" && r.HasCmd && r.Cmd != "" {
				st := ColCtdStoredCommand(r.Cmd)
				if values[st] {
					hits[st] = append(hits[st], hit{r.Us, p, r})
				}
			}
		}
	}
	cands := map[string][]colCtdCand{}
	var candKeys []string
	for _, ev := range noid {
		when, ok := ColCtdEventUTC(ev.Ts)
		var list []colCtdCand
		if cmd, has := commands[ev.Key]; has {
			for _, h := range hits[cmd] {
				lag := float64(when-h.us) / 1e6
				if ok && lag >= -3.0 && lag <= 2.0 {
					tid := "None"
					if h.tid.hasTid {
						tid = h.tid.tid
					}
					list = append(list, colCtdCand{lag, h.path, tid, colCtdTidKey(h.tid)})
				}
			}
		}
		if _, seen := cands[ev.Key]; !seen {
			candKeys = append(candKeys, ev.Key)
		}
		cands[ev.Key] = list
	}
	assigned := colCtdAssign(candKeys, cands)
	for _, ev := range noid {
		if p, ok := assigned[ev.Key]; ok {
			direct[ev.Key] = p
			groups.add(platform.PathStem(colCtdParent(p)), ev)
		} else {
			groups.add(nil, ev)
		}
	}
	return groups, direct
}

func colCtdExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// colCtdCand is one (lag seconds, path, tool_use_id) candidate.
type colCtdCand struct {
	lag    float64
	path   string
	tidStr string // str(tid)
	tidKey string
}

// colCtdAssign is counted_orphans.assign(candidates).
func colCtdAssign(keys []string, candidates map[string][]colCtdCand) map[string]string {
	taken := map[string]bool{}
	placed := map[string]string{}
	pending := map[string][]colCtdCand{}
	for _, k := range keys {
		vals := candidates[k]
		if len(vals) == 0 {
			continue
		}
		s := append([]colCtdCand(nil), vals...)
		sort.SliceStable(s, func(a, b int) bool {
			if la, lb := math.Abs(s[a].lag), math.Abs(s[b].lag); la != lb {
				return la < lb
			}
			if s[a].path != s[b].path {
				return s[a].path < s[b].path
			}
			return s[a].tidStr < s[b].tidStr
		})
		pending[k] = s
	}
	tk := func(c colCtdCand) string { return c.path + "\x00" + c.tidKey }
	changed := true
	for changed && len(pending) > 0 {
		changed = false
		free := func(k string) int {
			n := 0
			for _, c := range pending[k] {
				if !taken[tk(c)] {
					n++
				}
			}
			return n
		}
		order := make([]string, 0, len(pending))
		for k := range pending {
			order = append(order, k)
		}
		counts := map[string]int{}
		for _, k := range order {
			counts[k] = free(k)
		}
		sort.Slice(order, func(a, b int) bool {
			if counts[order[a]] != counts[order[b]] {
				return counts[order[a]] < counts[order[b]]
			}
			return order[a] < order[b]
		})
		for _, k := range order {
			var fr []colCtdCand
			for _, c := range pending[k] {
				if !taken[tk(c)] {
					fr = append(fr, c)
				}
			}
			if len(fr) == 0 {
				delete(pending, k)
				changed = true
				continue
			}
			best := math.Abs(fr[0].lag)
			var rivals []colCtdCand
			paths := map[string]bool{}
			for _, c := range fr {
				if math.Abs(c.lag) <= best+1.0 {
					rivals = append(rivals, c)
					paths[c.path] = true
				}
			}
			if len(paths) != 1 {
				continue
			}
			taken[tk(rivals[0])] = true
			placed[k] = rivals[0].path
			delete(pending, k)
			changed = true
		}
	}
	return placed
}
