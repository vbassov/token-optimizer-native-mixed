package checkpoint

// ss_compact_pointer.go: _sub_compact_restore_new_session, i.e. the
// once-per-session mark, then measure.compact_restore(session_id,
// new_session_only=True) (continuity.py 1796-1917) on a plain startup: the
// statusline resumable flag and the billed cross-session pointer. Mirrored:
//
//	_checkpoint_work_paths            ssWorkPaths
//	_opening_context_text             ssOpeningContext
//	checkpoint_relevance_score        SsScorer.score (+ _checkpoint_sidecar_doc_tokens,
//	                                  _checkpoint_path_tf, _path_topic_words,
//	                                  _sanitize_sidecar_text, _resume_intent)
//	_write_resumable_flag / _clear_resumable_flag  ssWriteFlag / ssClearFlag
//	_checkpoint_descriptor            SsDescriptor (type gates, then UpsDescriptor)
//
// The pointer text is decided before the flag is written.

import (
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The env-tunable relevance knobs at their defaults (variables: pull-checkpoint
// and the compact-restore pointer read the environment's values into them,
// McPullKnobs in mc_pull_windows.go).
var (
	SsRelevanceThreshold  = 0.25 // measure.CHECKPOINT_RELEVANCE_THRESHOLD
	ssRelevanceIDFCap     = 3.0  // _RELEVANCE_IDF_CAP
	ssRelevancePathTFW    = 0.5  // _RELEVANCE_PATH_TF_WEIGHT
	ssRelevancePathTFCap  = 8    // _RELEVANCE_PATH_TF_CAP
	ssRelevanceBonusFloor = 0.5  // _RELEVANCE_RESUME_BONUS_PRECISION_FLOOR
)

const (
	ssRelevanceResumeBonus = 0.15 // _RELEVANCE_RESUME_INTENT_BONUS
	ssRelevanceRecencyMin  = 180  // _RELEVANCE_RECENCY_WINDOW_MIN
	ssRelevanceRecency     = 0.05 // _RELEVANCE_RECENCY_BONUS
	ssRelevanceCwdBonus    = 0.10 // _RELEVANCE_CWD_BONUS
	ssPointerMaxAge        = 86400 * time.Second
)

var ssScaffoldWords = UpsSet("retainer", "deliverables", "deliverable", "clients", "client",
	"reports", "report", "references", "reference", "scripts", "script",
	"config", "configs", "src", "lib", "libs",
	"app", "apps", "data", "notes", "note", "file", "files", "docs", "doc",
	"projects", "project", "sessions", "session", "build", "builds",
	"html", "htm", "json", "yaml", "toml", "xml", "csv", "jpeg", "text",
	"brief", "draft", "readme", "index", "summary", "main", "tests", "test",
	"utils", "util", "dist", "temp", "tmp", "cache")

var (
	ssSidecarTagRe       = pyx.LazyRe(`<[A-Za-z/][^<>]*>`)
	ssSidecarSentinels   = []string{"task-notification", "system:", "scheduled task", "[token optimizer]"}
	ssPointerFilenameRe  = pyx.LazyPy(`^([0-9a-fA-F-]{8,36})-\d{8}-\d{6}-`, 0)
	ssOpeningGenericBase = []string{"Users", "home", ".claude", "projects", "src", "tests", "test", "scripts",
		"memory", "assets", "skills", "commands", "docs", "node_modules", "dist", "lib"}
)

func ssNewSessionStep(c *settings.SsCtx) {
	sidV := c.In["session_id"]
	MarkRan(c, "compact-restore-new-session", sidV)
	if src, has := c.In["source"]; has {
		if s, isStr := src.(string); !isStr || s != "startup" {
			return
		}
	}
	if IsCompactStart(c) {
		return
	}
	if !restoreBudget(c) {
		return
	}
	c.Out.WriteString(SsNewSessionPointer(c, SsSIDArg(sidV)))
}

// SsNewSessionPointer is compact_restore(sid, new_session_only=True): the
// text it prints (its stderr warning goes to c.Warn).
func SsNewSessionPointer(c *settings.SsCtx, sid string) string {
	e := c.Env
	cps := SsCheckpoints(e)
	if len(cps) == 0 {
		return ""
	}
	sidSafe := ""
	if sid != "" {
		sidSafe = pyx.SanitizeSessionID(sid)
	}
	if e.Cwd == "" {
		pyx.Fail("current directory unknown (Path.cwd() raises)")
	}
	cur := e.Cwd
	now := quality.LocalNaive(e, e.Now)
	var cands []quality.PtQCheckpoint
	for _, cp := range cps {
		if sidSafe != "" && sidSafe == quality.PtQCheckpointSession(cp.Filename) {
			continue
		}
		if now.Sub(cp.Created) > ssPointerMaxAge {
			continue
		}
		cands = append(cands, cp)
	}
	if len(cands) == 0 {
		ssClearFlag(e, sidSafe)
		return ""
	}
	home, ok := platform.UserHome()
	if !ok {
		pyx.Fail("home dir this port cannot resolve")
	}
	chosen := -1
	if cur != home {
		prefix := cur + string(os.PathSeparator)
	outer:
		for i, cp := range cands {
			for _, p := range ssWorkPaths(e, cp.Path) {
				if strings.HasPrefix(p, prefix) {
					chosen = i
					break outer
				}
			}
		}
	}
	best, bestScore := -1, 0.0
	if chosen < 0 {
		// The knobs measure.py reads at import (_float_env / _int_env, then
		// _clamp), with the warning an invalid value prints (mc_pull_windows.go).
		McPullKnobs(e)
		opening := ssOpeningContext(cur)
		sc := &SsScorer{E: e, Pool: cands, Docs: map[string]map[string]bool{}}
		for i, cp := range cands {
			if s := sc.Score(opening, cp, cur); s > bestScore {
				best, bestScore = i, s
			}
		}
	}
	target := 0
	relevant := false
	switch {
	case chosen >= 0:
		target, relevant = chosen, true
	case best >= 0:
		target, relevant = best, bestScore >= SsRelevanceThreshold
	}

	latest := -1
	if chosen >= 0 {
		latest = chosen
	} else if best >= 0 && bestScore >= SsRelevanceThreshold {
		latest = best
	}
	text, warn := "", ""
	if latest >= 0 {
		cp := cands[latest]
		about := ""
		if desc := SsDescriptor(e, cp.Path); desc != "" {
			about = " (prior work on " + desc + ")"
		}
		short := ""
		if m := pyx.ReMatch(ssPointerFilenameRe(), cp.Filename); m != nil {
			g, _ := pyx.ModelGroup(m, 1)
			short = pyx.RuneHead(g, 8)
		}
		switch {
		case short != "" && (sidSafe == "" || !strings.HasPrefix(sidSafe, short)):
			text = "[Token Optimizer] Cross-session checkpoint (" + short + ")" + about + ": " + cp.Path +
				". Not your session's work, load only if resuming that session.\n"
		case short == "":
			warn = "[Token Optimizer] WARNING: checkpoint filename " + pyx.UpsRepr(cp.Filename) + " did not match the expected " +
				"<uuid>-<date>-<time> format; cross-session label cannot name the source session.\n"
			text = "[Token Optimizer] Cross-session checkpoint" + about + ": " + cp.Path +
				". Not your session's work, load only if resuming that session.\n"
		default:
			text = "[Token Optimizer] Checkpoint available" + about + ": " + cp.Path + ". Load if relevant.\n"
		}
	}
	ssWriteFlag(e, sidSafe, cands[target].Path, relevant)
	if warn != "" {
		c.Warn(warn)
	}
	return text
}

// ---- sidecar paths ----------------------------------------------------------------------

// SsPathOf is `mf.get("path") if isinstance(mf, dict) else mf`.
func SsPathOf(item any) any {
	if o, isObj := item.(pyx.Dict); isObj {
		return pyx.DictGetOr(o, "path", nil)
	}
	return item
}

// ssWorkPaths is _checkpoint_work_paths(path) as the cwd-prefix test reads it:
// only str entries can start with "<cwd>\" (str() of a number, bool or
// container cannot), so the others are left out. A field Python cannot
// iterate raises inside the try: [].
func ssWorkPaths(e *platform.Env, path string) []string {
	sc := quality.ReadCheckpointSidecarSlim(e, path)
	mods, ok1 := ssIter(pyx.DictGetOr(sc, "modified_files", nil))
	reads, ok2 := ssIter(pyx.DictGetOr(sc, "recent_reads", nil))
	if !ok1 || !ok2 {
		return nil
	}
	var out []string
	for _, mf := range mods {
		if s, isStr := SsPathOf(mf).(string); isStr && s != "" {
			out = append(out, s)
		}
	}
	for _, p := range reads {
		if s, isStr := p.(string); isStr && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// SsDescriptor is _checkpoint_descriptor(path): the shapes where Python's
// try/except returns "" are answered here, unusual path lists hand off, the
// rest is UpsDescriptor.
func SsDescriptor(e *platform.Env, path string) string {
	sc := quality.ReadCheckpointSidecarSlim(e, path)
	if g := pyx.DictGetOr(sc, "git", nil); pyx.PtQTruthy(g) {
		gObj, isObj := g.(pyx.Dict)
		if !isObj {
			return "" // (sc.get("git") or {}).get: AttributeError
		}
		if b := pyx.DictGetOr(gObj, "branch", nil); pyx.PtQTruthy(b) {
			if _, isStr := b.(string); !isStr {
				return "" // .strip() of a non-str
			}
		}
	}
	if t := pyx.DictGetOr(sc, "topic", nil); pyx.PtQTruthy(t) {
		if _, isStr := t.(string); !isStr {
			return ""
		}
	}
	for _, key := range []string{"modified_files", "recent_reads"} {
		v := pyx.DictGetOr(sc, key, nil)
		if !pyx.PtQTruthy(v) {
			continue
		}
		list, isList := v.([]any)
		if !isList {
			pyx.Fail("descriptor work paths that are not a list")
		}
		for _, item := range list {
			p := item
			if key == "modified_files" {
				p = SsPathOf(item)
			}
			if pyx.PtQTruthy(p) {
				if _, isStr := p.(string); !isStr {
					pyx.Fail("descriptor work path that is not a str")
				}
			}
		}
	}
	return UpsDescriptor(e, path)
}

// ---- opening context -----------------------------------------------------------------------

// ssOpeningContext is _opening_context_text(Path.cwd()).
func ssOpeningContext(cwd string) string {
	name := quality.PtQPathName(cwd)
	if name == "" {
		return ""
	}
	home, ok := platform.UserHome()
	if !ok {
		pyx.Fail("home dir this port cannot resolve")
	}
	generic := UpsSet(ssOpeningGenericBase...)
	generic[quality.PtQPathName(home)] = true
	generic[strings.TrimLeft(settings.UpsEncodeProjectDir(settings.SsStructUnvirtualize(cwd)), "-")] = true
	if generic[name] || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return ""
	}
	return strings.NewReplacer("-", " ", "_", " ").Replace(name)
}

// ---- the relevance scorer ---------------------------------------------------------------------

// SsScorer is checkpoint_relevance_score over one candidate pool, with the
// per-path doc tokens computed once (Python recomputes them; same result).
type SsScorer struct {
	E    *platform.Env
	Pool []quality.PtQCheckpoint
	Docs map[string]map[string]bool
}

// ssPathSep is one character of _PATH_WORD_SPLIT_RE ([\\/\-_.:\s]).
func ssPathSep(r rune) bool {
	return strings.ContainsRune(`\/-_.:`, r) || pyx.IsPySpace(r)
}

// ssIsDigit is str.isdigit() for the words the scorer tests.
func ssIsDigit(w string) bool {
	if w == "" {
		return false
	}
	allASCIIDigits := true
	for _, r := range w {
		if r < 0x80 {
			if r < '0' || r > '9' {
				return false
			}
			continue
		}
		allASCIIDigits = false
		if unicode.IsNumber(r) {
			pyx.Fail("str.isdigit() of a non-ASCII number character")
		}
	}
	return allASCIIDigits
}

// ssPathWords is _path_topic_words(p).
func ssPathWords(p any) []string {
	var out []string
	for _, w := range strings.FieldsFunc(UpsLower(pyx.UpsScalarText(p)), ssPathSep) {
		if upsTopicTokenKept(w) && !ssIsDigit(w) {
			out = append(out, w)
		}
	}
	return out
}

// ssSanitizeSidecar is _sanitize_sidecar_text(v) (limit 400).
func ssSanitizeSidecar(v any) string {
	text := ssSidecarTagRe().ReplaceAllString(pyx.UpsScalarText(v), " ")
	for _, s := range ssSidecarSentinels {
		text = strings.ReplaceAll(text, s, " ")
	}
	return UpsSafeRecovered(text, 400)
}

// doc is _checkpoint_sidecar_doc_tokens(path); a field Python cannot
// iterate raises and the scorer's except makes it the empty set.
func (s *SsScorer) doc(path string) map[string]bool {
	if d, ok := s.Docs[path]; ok {
		return d
	}
	d := ssDocTokens(s.E, path)
	s.Docs[path] = d
	return d
}

func ssDocTokens(e *platform.Env, path string) map[string]bool {
	sc := quality.ReadCheckpointSidecarSlim(e, path)
	parts := []string{ssSanitizeSidecar(pyx.DictGetOr(sc, "active_task", nil)), ssSanitizeSidecar(pyx.DictGetOr(sc, "topic", nil)),
		ssSanitizeSidecar(pyx.DictGetOr(sc, "active_plan", nil))}
	decs, ok := ssIter(pyx.DictGetOr(sc, "decisions", nil))
	if !ok {
		return map[string]bool{}
	}
	for _, d := range decs {
		parts = append(parts, ssSanitizeSidecar(d))
	}
	var kept []string
	for _, p := range parts {
		if p != "" {
			kept = append(kept, p)
		}
	}
	doc := strings.Join(kept, "\n")
	tokens := map[string]bool{}
	if pyx.StripSpace(doc) != "" {
		tokens = UpsTopicTokens(doc, nil)
	}
	mods, ok := ssIter(pyx.DictGetOr(sc, "modified_files", nil))
	if !ok {
		return map[string]bool{}
	}
	for _, mf := range mods {
		if p := SsPathOf(mf); pyx.PtQTruthy(p) {
			for _, w := range ssPathWords(p) {
				tokens[w] = true
			}
		}
	}
	reads, ok := ssIter(pyx.DictGetOr(sc, "recent_reads", nil))
	if !ok {
		return map[string]bool{}
	}
	for _, r := range reads {
		if pyx.PtQTruthy(r) {
			for _, w := range ssPathWords(r) {
				tokens[w] = true
			}
		}
	}
	return tokens
}

// ssPathTF is _checkpoint_path_tf(path) ({} when Python's loop raises).
func ssPathTF(e *platform.Env, path string) map[string]int {
	sc := quality.ReadCheckpointSidecarSlim(e, path)
	tf := map[string]int{}
	count := func(p any) {
		seen := map[string]bool{}
		for _, w := range ssPathWords(p) {
			if !seen[w] {
				seen[w] = true
				tf[w]++
			}
		}
	}
	mods, ok := ssIter(pyx.DictGetOr(sc, "modified_files", nil))
	if !ok {
		return map[string]int{}
	}
	for _, mf := range mods {
		if p := SsPathOf(mf); pyx.PtQTruthy(p) {
			count(p)
		}
	}
	reads, ok := ssIter(pyx.DictGetOr(sc, "recent_reads", nil))
	if !ok {
		return map[string]int{}
	}
	for _, r := range reads {
		if pyx.PtQTruthy(r) {
			count(r)
		}
	}
	return tf
}

// ssResumeIntent is _resume_intent(text).
func ssResumeIntent(text string) bool {
	intent, pt, _ := UpsResumeRegexps()
	// No case guard: the patterns' only non-ASCII letters (ú ã á) have plain
	// two-way case pairs.
	if pyx.HookTextUnsure(text) {
		pyx.Fail("opening text that is not UTF-8")
	}
	for _, cue := range []string{"继续", "이어서", "계속", "続ける"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return pyx.ReSearch(intent, text) != nil || pyx.ReSearch(pt, text) != nil
}

// ssPySum is sum() of floats as CPython 3.12+ computes it (Neumaier
// compensation), over the terms in sorted-token order: Python iterates a set
// in hash order, which compensation makes all but order-free.
func ssPySum(xs []float64) float64 {
	f, c := 0.0, 0.0
	for _, x := range xs {
		t := f + x
		if math.Abs(f) >= math.Abs(x) {
			c += (f - t) + x
		} else {
			c += (x - t) + f
		}
		f = t
	}
	if c != 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
		f += c
	}
	return f
}

func ssSortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// score is checkpoint_relevance_score(text, cp.path, pool=candidates, cwd=cwd).
func (s *SsScorer) Score(text string, cp quality.PtQCheckpoint, cwd string) float64 {
	st, err := os.Stat(cp.Path)
	if err != nil || !st.Mode().IsRegular() {
		return 0
	}
	doc := s.doc(cp.Path)
	prompt := map[string]bool{}
	for t := range UpsTopicTokens(text, UpsResumeTopicStopwords) {
		if !strings.ContainsAny(t, `\/-_.:`) {
			prompt[t] = true
			continue
		}
		for _, w := range strings.FieldsFunc(t, ssPathSep) {
			if !UpsResumeTopicStopwords[w] && upsTopicTokenKept(w) && !ssIsDigit(w) && !ssScaffoldWords[w] {
				prompt[w] = true
			}
		}
	}

	content, precision := 0.0, 0.0
	if len(prompt) > 0 && len(doc) > 0 {
		df := map[string]int{}
		for _, p := range s.Pool {
			for t := range s.doc(p.Path) {
				df[t]++
			}
		}
		n := len(s.Pool)
		idf := func(t string) float64 {
			return math.Min(math.Log(float64(n+1)/float64(df[t]+1))+1.0, ssRelevanceIDFCap)
		}
		hits := map[string]bool{}
		for t := range prompt {
			if doc[t] && !ssScaffoldWords[t] {
				hits[t] = true
			}
		}
		tf := ssPathTF(s.E, cp.Path)
		pw := func(t string) float64 {
			v := tf[t]
			if v <= 0 {
				return 1.0
			}
			return 1.0 + ssRelevancePathTFW*float64(min(v, ssRelevancePathTFCap))
		}
		var mp, pwt, md, dw []float64
		for _, t := range ssSortedKeys(hits) {
			mp = append(mp, idf(t))
			md = append(md, idf(t)*pw(t))
		}
		for _, t := range ssSortedKeys(prompt) {
			pwt = append(pwt, idf(t))
		}
		for _, t := range ssSortedKeys(doc) {
			dw = append(dw, idf(t)*pw(t))
		}
		matchedPlain := ssPySum(mp)
		promptWeight := ssPySum(pwt)
		if promptWeight == 0 {
			promptWeight = 1.0
		}
		matchedDoc := ssPySum(md)
		docWeight := ssPySum(dw)
		if docWeight == 0 {
			docWeight = 1.0
		}
		precision = matchedPlain / promptWeight
		recall := matchedDoc / docWeight
		if precision+recall > 0 {
			content = 2 * precision * recall / (precision + recall)
		}
	}
	score := content
	if content > 0 {
		if ssResumeIntent(text) {
			score += ssRelevanceResumeBonus * (ssRelevanceBonusFloor + (1.0-ssRelevanceBonusFloor)*precision)
		}
		ageMin := (quality.PtQEpoch(s.E.Now) - quality.PtQEpoch(st.ModTime())) / 60
		if 0 <= ageMin && ageMin < ssRelevanceRecencyMin {
			score += ssRelevanceRecency
		}
	}
	if cwd != "" && UpsInProject(quality.ReadCheckpointSidecarSlim(s.E, cp.Path), cwd) {
		score += ssRelevanceCwdBonus
	}
	return math.Min(score, 1.0)
}

// ---- the resumable flag ------------------------------------------------------------------------

// ssFlagPath is _resumable_flag_path(sid) ("" for None).
func ssFlagPath(e *platform.Env, sid string) string {
	if sid == "" {
		return ""
	}
	safe := ssSafeFlagName(sid)
	if safe == "" {
		return ""
	}
	return filepath.Join(e.CacheDir, "resumable-"+safe+".json")
}

// ssWriteFlag is _write_resumable_flag(sid, path, relevant) (best effort).
func ssWriteFlag(e *platform.Env, sid, cpPath string, relevant bool) {
	p := ssFlagPath(e, sid)
	if p == "" {
		return
	}
	if err := store.MkdirLeafMode(e.CacheDir, 0o777); err != nil {
		return
	}
	payload := pyx.Dumps(pyx.Dict{{K: "checkpoint", V: cpPath}, {K: "ts", V: int64(quality.PtQEpoch(time.Now()) * 1000)}, {K: "relevant", V: relevant}}, true, false)
	_ = platform.WriteStringAtomic(p, payload, 0o666)
}

// ssClearFlag is _clear_resumable_flag(sid): unlink(missing_ok=True), errors
// ignored (a directory is never removed: unlink refuses it).
func ssClearFlag(e *platform.Env, sid string) {
	p := ssFlagPath(e, sid)
	if p == "" {
		return
	}
	if li, err := os.Lstat(p); err != nil || li.IsDir() {
		return
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
}
