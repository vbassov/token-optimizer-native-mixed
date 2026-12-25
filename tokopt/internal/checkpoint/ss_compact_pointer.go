package checkpoint

// ss_compact_pointer.go: what a new session is told about earlier ones, and
// the relevance scorer of `pull-checkpoint`.
//
// A new session prints no pointer: its first prompt decides whether earlier
// work is wanted. The start only writes the resumable flag the status line
// shows, and only for a checkpoint of the same project (UpsInProject).
// `continue-last` is the request made by hand and names that checkpoint.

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
// reads the environment's values into them, McPullKnobs in mc_pull_windows.go).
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
	ssSidecarTagRe      = pyx.LazyRe(`<[A-Za-z/][^<>]*>`)
	ssSidecarSentinels  = []string{"task-notification", "system:", "scheduled task", "[token optimizer]"}
	ssPointerFilenameRe = pyx.LazyPy(`^([0-9a-fA-F-]{8,36})-\d{8}-\d{6}-`, 0)
)

// ssNewSessionStep runs on a plain startup. Nobody asked for earlier work yet,
// so it prints nothing: it only tells the status line whether this project has
// a checkpoint to resume.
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
	SsFlagResumable(c, SsSIDArg(sidV))
}

// SsFlagResumable writes the session's resumable flag, or clears it when the
// project has no recent checkpoint of another session.
func SsFlagResumable(c *settings.SsCtx, sid string) {
	e, sidSafe := c.Env, ""
	if sid != "" {
		sidSafe = pyx.SanitizeSessionID(sid)
	}
	if cp, ok := ssProjectCheckpoint(e, sidSafe); ok {
		ssWriteFlag(e, sidSafe, cp.Path, true)
	} else {
		ssClearFlag(e, sidSafe)
	}
}

// SsProjectPointer is the `continue-last` answer: the line that names the
// project's newest checkpoint ("" when the last 24 hours have none).
func SsProjectPointer(c *settings.SsCtx) string {
	cp, ok := ssProjectCheckpoint(c.Env, "")
	if !ok {
		return ""
	}
	label, about := "", ""
	if m := pyx.ReMatch(ssPointerFilenameRe(), cp.Filename); m != nil {
		g, _ := pyx.ModelGroup(m, 1)
		label = " (" + pyx.RuneHead(g, 8) + ")"
	}
	if desc := SsDescriptor(c.Env, cp.Path); desc != "" {
		about = " (prior work on " + desc + ")"
	}
	return "[Token Optimizer] Cross-session checkpoint" + label + about + ": " + cp.Path +
		". Not your session's work, load only if resuming that session.\n"
}

// ssProjectCheckpoint is the newest checkpoint of the current directory's
// project that another session (not own) saved in the last 24 hours.
func ssProjectCheckpoint(e *platform.Env, own string) (quality.PtQCheckpoint, bool) {
	if e.Cwd == "" {
		return quality.PtQCheckpoint{}, false
	}
	now := quality.LocalNaive(e, e.Now)
	for _, cp := range SsCheckpoints(e) { // newest first
		if own != "" && own == quality.PtQCheckpointSession(cp.Filename) || now.Sub(cp.Created) > ssPointerMaxAge {
			continue
		}
		if UpsInProject(quality.ReadCheckpointSidecarSlim(e, cp.Path), e.Cwd) {
			return cp, true
		}
	}
	return quality.PtQCheckpoint{}, false
}

// ---- sidecar paths ----------------------------------------------------------------------

// SsPathOf is `mf.get("path") if isinstance(mf, dict) else mf`.
func SsPathOf(item any) any {
	if o, isObj := item.(pyx.Dict); isObj {
		return pyx.DictGetOr(o, "path", nil)
	}
	return item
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
	intent, romance, _ := UpsResumeRegexps()
	// No case guard: the patterns' only non-ASCII letters (ú ã á ó é í) have plain
	// two-way case pairs.
	if pyx.HookTextUnsure(text) {
		pyx.Fail("opening text that is not UTF-8")
	}
	for _, cue := range []string{"继续", "이어서", "계속", "続ける"} {
		if strings.Contains(text, cue) {
			return true
		}
	}
	return pyx.ReSearch(intent, text) != nil || pyx.ReSearch(romance, text) != nil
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
