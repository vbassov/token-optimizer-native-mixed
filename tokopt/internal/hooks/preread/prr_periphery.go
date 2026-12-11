package preread

// prr_periphery.go: the ACTIVE branch of read_cache._first_read_compress
// (read_cache.py:1035-1049) for a first whole-file read whose (language, size
// band) cohort is in FIRST_READ_ACTIVE_COHORTS:
//
//   - _is_first_read_active_enabled() (v5_first_read_active, default on),
//     _demoted_cohorts() (the cohort_tripwire.json sidecar) and a non-empty
//     replacement text decide whether the cohort is served actively; otherwise
//     the shadow measurement runs (prr_shadow.go);
//   - first_read_revive.enabled(): only after an explicit re-promotion (a
//     target_skeleton_v1 stamp); its serve() archives the file and denies the
//     read with the target's outline (prr_revive.go), else the periphery runs;
//   - _serve_first_read_retarget -> _inject_periphery_skeletons: the target is
//     served in full and bounded structure maps of its one-hop imports go out
//     as additionalContext (structure_map.resolve_one_hop_relationships and
//     build_periphery_skeleton, _measure/periphery_exposure.build), followed by
//     the active_fr:<path> edit-rate markers (_arm_periphery_markers) and the
//     "map" rows of diagnostics/periphery_exposures.jsonl (record_exposures).
//
// Everything is decided in the plan (read-only); run writes in Python's order:
// the stdout line, the markers, the exposure rows. Whatever this port cannot
// reproduce exactly (a path Windows or pathlib may spell differently, a file
// that is not valid UTF-8, a summary that needs Python) hands the call off.

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
	"golang.org/x/text/cases"
)

const (
	prrPeripheryMaxRelations = 8    // PERIPHERY_MAX_RELATIONS
	prrPeripheryMaxFiles     = 5    // PERIPHERY_MAX_FILES
	prrPeripheryBudget       = 1200 // PERIPHERY_BUDGET_CHARS
	prrMaxAddlContext        = 2600 // MAX_ADDITIONAL_CONTEXT_CHARS
	prrStrictAddlContext     = 1000 // STRICT_ADDITIONAL_CONTEXT_CHARS
	prrTripwireSidecar       = "cohort_tripwire.json"
)

// _JS_TS_EXT_PROBE and _JS_TS_INDEX_PROBE
var (
	prrJSExtProbe   = []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".mts", ".cts"}
	prrJSIndexProbe = []string{"index.ts", "index.js", "index.mjs", "index.cjs", "index.mts", "index.cts"}
	prrJSSuffixes   = map[string]bool{".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true, ".cjs": true, ".mts": true, ".cts": true}
)

// prrPlanActive is the active-cohort test and serve of _first_read_compress.
// served=false: the cohort is not served actively and the shadow path runs.
// ok=false: hand off (the reason is noted).
func prrPlanActive(job *checkpoint.PrrJob, result *codesum.PrrSummary, filePath, language, band, content, toolUseID string) (served, ok bool) {
	active, ok := codemap.PtV5Flag("v5_first_read_active", "TOKEN_OPTIMIZER_FIRST_READ_ACTIVE", true)
	if !ok {
		codemap.PrrHandOff("flag")
		return false, false
	}
	if !active || result.Text == "" {
		return false, true
	}
	demoted, all, ok := prrDemotedCohorts(job.Snap)
	if !ok {
		codemap.PrrHandOff("first_read_tripwire")
		return false, false
	}
	if all || demoted[[2]string{language, band}] {
		return false, true
	}
	enabled, ok := prrReviveEnabled(job.Snap, language, band)
	if !ok {
		codemap.PrrHandOff("first_read_revive")
		return false, false
	}
	if enabled && !prrPlanRevive(job, result, filePath, language, band, content, toolUseID) { // prr_revive.go
		return false, false
	}
	p, ok := prrPlanPeriphery(job, filePath, language, band, content, toolUseID)
	if !ok {
		return false, false
	}
	job.Periphery = p // nil: nothing to inject
	return true, true
}

// prrDemotedCohorts is read_cache._demoted_cohorts(): the demoted (lang, band)
// pairs, or all=true for a sidecar that exists but is corrupt (fail-closed).
// A missing sidecar (or one os.open cannot open, such as a directory) demotes
// nothing. ok=false: the port cannot judge the file.
func prrDemotedCohorts(snap string) (demoted map[[2]string]bool, all, ok bool) {
	path := filepath.Join(snap, prrTripwireSidecar)
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, true
		}
		return nil, false, false
	}
	if st.IsDir() {
		return nil, false, true // os.open(dir, O_RDONLY) raises PermissionError on Windows
	}
	if !st.Mode().IsRegular() {
		return nil, false, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, false
	}
	if len(raw) == 0 {
		return nil, false, true // data = {}: valid, nothing demoted
	}
	if !utf8.Valid(raw) || strings.HasPrefix(string(raw), "\xef\xbb\xbf") {
		return nil, true, true // UnicodeDecodeError, or json.loads' "Unexpected UTF-8 BOM"
	}
	v, err := pyx.JsonLoads(string(raw))
	if err != nil {
		if err == pyx.ErrPyJSONUnsure {
			return nil, false, false
		}
		return nil, true, true
	}
	d, isDict := v.(pyx.JsonObj)
	if !isDict {
		return nil, true, true
	}
	demoted = map[[2]string]bool{}
	if dem, has := pyx.JsonObjGet(d, "demoted"); has {
		l, isList := dem.([]any)
		if !isList {
			return nil, true, true
		}
		for _, p := range l {
			pair, isPair := p.([]any)
			if !isPair || len(pair) != 2 {
				return nil, true, true
			}
			a, okA := pair[0].(string)
			b, okB := pair[1].(string)
			if !okA || !okB {
				return nil, true, true
			}
			demoted[[2]string{a, b}] = true
		}
	}
	if rates, has := pyx.JsonObjGet(d, "edit_rates"); has {
		if _, isDict := rates.(pyx.JsonObj); !isDict {
			return nil, true, true
		}
	}
	return demoted, false, true
}

// prrPlanPeriphery is _serve_first_read_retarget / _inject_periphery_skeletons
// up to its writes. nil with ok=true: the block is dropped (no relations, no
// map, over the context cap) and nothing is written.
func prrPlanPeriphery(job *checkpoint.PrrJob, filePath, language, band, content, toolUseID string) (*checkpoint.PrrPeriphery, bool) {
	related, ok := prrOneHop(filePath, language, content)
	if !ok {
		return nil, false
	}
	if len(related) == 0 {
		return nil, true
	}
	block, shown, ok := prrPeripheryBlock(related)
	if !ok {
		return nil, false
	}
	block, ok = redact.RdRedacted(block) // the outbound backstop; a refusal skips the block
	if !ok || block == "" {
		return nil, true
	}
	text := "[Token Optimizer] Periphery skeletons for " + redact.RdSafePath(codesum.PrrBaseName(filePath)) +
		" (one-hop relations: " + strconv.Itoa(len(related)) + "). The file you opened is served " +
		"in full; these are bounded maps of related files." + "\n\n" + block
	limit := prrMaxAddlContext
	if prrHookContextSaved() {
		limit = prrStrictAddlContext
	}
	if pyx.RuneLen(text) > limit {
		return nil, true // never withhold the target: the periphery block is dropped
	}
	if !prrNeedRedaction(job) { // _emit_pretool_response loads the custom redaction state
		return nil, false
	}
	p := &checkpoint.PrrPeriphery{Shown: shown, Language: language, Band: band, ToolUseID: toolUseID}
	p.StdoutJSON = pyx.JsonDumps(pyx.JsonObj{{K: "hookSpecificOutput", V: pyx.JsonObj{{K: "hookEventName", V: "PreToolUse"}, {K: "additionalContext", V: text}}}}, true, false)
	for _, s := range shown {
		safe, ok := redact.RedactCredentials(s, false)
		if !ok {
			codemap.PrrHandOff(redact.RdRefusalTag())
			return nil, false
		}
		p.Keys = append(p.Keys, "active_fr:"+safe)
	}
	return p, true
}

// run writes what _inject_periphery_skeletons writes after its checks.
func prrPeripheryRun(p *checkpoint.PrrPeriphery, j *checkpoint.PrrJob, db *platform.SqlDB, stdout io.Writer) {
	_, _ = io.WriteString(stdout, p.StdoutJSON+"\n")
	writeMarkers(p, db)
	prrRecordExposures(j.Snap, j.Sid, p.ToolUseID, p.Shown, p.Language, p.Band)
}

// writeMarkers stores one active_fr marker per shown file, all in one
// transaction: a key whose write fails is skipped, the others still land.
// When the transaction cannot start (the store stays locked past its busy
// timeout), SQLite rolls it back on an error, or the commit fails, each key
// is tried on its own, as the per-key commits did before.
func writeMarkers(p *checkpoint.PrrPeriphery, db *platform.SqlDB) {
	put := func(key string) error {
		value := pyx.JsonDumps(pyx.JsonObj{{K: "ts", V: platform.PtNow()}, {K: "lang", V: p.Language}, {K: "band", V: p.Band}, {K: "resolved", V: int64(0)}}, true, false)
		_, err := db.Exec("INSERT OR REPLACE INTO session_meta (key, value) VALUES (?, ?)", key, value)
		return err
	}
	if len(p.Keys) > 1 && !db.InTransaction() && db.Begin("BEGIN IMMEDIATE") == nil {
		whole := true
		for _, key := range p.Keys {
			if put(key) != nil && !db.InTransaction() {
				whole = false
				break
			}
		}
		if whole && db.Commit() == nil {
			return
		}
		_ = db.Rollback()
	}
	for _, key := range p.Keys {
		if put(key) != nil {
			_ = db.Rollback()
			continue
		}
		if err := db.Commit(); err != nil {
			_ = db.Rollback()
		}
	}
}

// prrRecordExposures is periphery_exposure.record_exposures (arm "map"): one
// row per distinct shown path, all appended in one write.
func prrRecordExposures(snap, sessionID, toolUseID string, shown []string, language, band string) {
	if sessionID == "" || toolUseID == "" {
		return
	}
	str := func(s string) string { return pyx.JsonDumps(s, true, false) }
	compact := func(items ...string) string {
		parts := make([]string, len(items))
		for i, it := range items {
			parts[i] = str(it)
		}
		return "[" + strings.Join(parts, ",") + "]"
	}
	seen := map[string]bool{}
	var b strings.Builder
	for _, path := range shown {
		id := prrHexSHA(compact(sessionID, toolUseID, path, "map"))
		if seen[id] {
			continue
		}
		seen[id] = true
		b.WriteString(`{"exposure_id":` + str(id) +
			`,"session_id":` + str(prrHexSHA(sessionID)) +
			`,"tool_use_id":` + str(prrHexSHA(toolUseID)) +
			`,"path_id":` + str(prrHexSHA(compact(sessionID, path))) +
			`,"language":` + str(language) + `,"band":` + str(band) +
			`,"timestamp":` + pyx.Repr(platform.PtNow()) + `,"arm":"map","read_confirmed":false}` + prrNewline())
	}
	if b.Len() == 0 {
		return
	}
	dir := filepath.Join(snap, "diagnostics")
	if err := store.MkdirLeafMode(dir, 0o700); err != nil {
		return
	}
	_ = platform.PtAppendLog(filepath.Join(dir, "periphery_exposures.jsonl"), []byte(b.String()), 0o600, platform.PtLogCapPeriphery)
}

// ---- structure_map.resolve_one_hop_relationships --------------------------------------

// prrOneHop is resolve_one_hop_relationships(file_path, language, content=...):
// at most PERIPHERY_MAX_RELATIONS periphery candidates, each spelled as
// str(candidate). ok=false: hand off.
func prrOneHop(filePath, language, content string) ([]string, bool) {
	var raw []string
	var ok bool
	switch strings.ToLower(language) {
	case "python":
		raw, ok = prrPythonOneHop(filePath, content)
	case "javascript", "typescript":
		raw, ok = prrJSOneHop(filePath, content)
	default:
		return nil, true
	}
	if !ok {
		return nil, false
	}
	targetReal := filePath // already Path.resolve()d by handle_read
	seen := map[string]bool{}
	var out []string
	for _, cand := range raw {
		clean := filepath.Clean(cand)
		real, exists := platform.ResolveExisting(clean)
		if !exists {
			// A path that cannot be opened is never a periphery file, and its
			// non-strict resolve() cannot equal an existing file's.
			if st, err := os.Stat(clean); err == nil && !st.IsDir() {
				codemap.PrrHandOff("periphery_resolve")
				return nil, false
			}
			continue
		}
		if seen[real] {
			continue
		}
		seen[real] = true
		eligible, ok := prrPeripheryEligible(cand, clean, real, targetReal)
		if !ok {
			return nil, false
		}
		if eligible {
			out = append(out, cand)
		}
		if len(out) >= prrPeripheryMaxRelations {
			break
		}
	}
	return out, true
}

// prrPeripheryEligible is _is_periphery_eligible(path, target).
func prrPeripheryEligible(cand, clean, real, targetReal string) (bool, bool) {
	st, err := os.Stat(clean)
	if err != nil {
		return false, true // is_file() is False
	}
	// os.stat calls an unknown reparse point (a cloud placeholder) a regular file.
	if st.Mode()&os.ModeType&^os.ModeIrregular != 0 {
		return false, true
	}
	if strings.EqualFold(real, targetReal) { // PureWindowsPath compares lower()ed strings
		return false, true
	}
	supported, ok := codesum.PrrStructureSupported(cand)
	if !ok {
		codemap.PrrHandOff("structure_support")
		return false, false
	}
	if !supported {
		return false, true
	}
	return st.Size() <= codesum.PrrMaxASTBytes, true
}

// prrPathJoin is str(base / part) for one plain component.
func prrPathJoin(base, part string) string {
	if strings.HasSuffix(base, `\`) || strings.HasSuffix(base, "/") {
		return base + part
	}
	return base + string(filepath.Separator) + part
}

// prrNameSuffix is PurePath.suffix of a final component.
func prrNameSuffix(name string) string {
	i := strings.LastIndex(name, ".")
	if i > 0 && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// prrWithSuffix is PurePath.with_suffix(ext); ok=false for an empty name
// (ValueError: resolve_one_hop_relationships then returns []).
func prrWithSuffix(p, ext string) (string, bool) {
	i := strings.LastIndexAny(p, `\/`)
	dir, name := p[:i+1], p[i+1:]
	if name == "" || (len(name) == 2 && name[1] == ':') {
		return "", false
	}
	if old := prrNameSuffix(name); old != "" {
		name = name[:len(name)-len(old)]
	}
	return dir + name + ext, true
}

// prrPlainComponent: a component pathlib keeps as written and Windows opens
// as written (no drive or stream colon, no control character, no trailing dot
// or space that Win32 path normalization would strip).
func prrPlainComponent(part string) bool {
	if part == ".." {
		return true
	}
	if strings.ContainsAny(part, `:`) || strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
		return false
	}
	for _, r := range part {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// prrPythonOneHop is _resolve_python_one_hop(target, content).
func prrPythonOneHop(filePath, content string) ([]string, bool) {
	tree, err := codesum.SmParsePython(content)
	if err != nil {
		return nil, true // SyntaxError, ValueError, RecursionError, MemoryError
	}
	roots, ok := prrPythonSearchRoots(filePath)
	if !ok {
		return nil, false
	}
	var out []string
	add := func(module, base string) bool {
		cands, ok := prrModuleCandidates(module, base)
		if !ok {
			return false
		}
		out = append(out, cands...)
		return true
	}
	for _, node := range tree.List("body") {
		switch node.Kind {
		case "Import":
			for _, alias := range node.List("names") {
				for _, root := range roots {
					if !add(alias.Str("name"), root) {
						return nil, false
					}
				}
			}
		case "ImportFrom":
			module := node.Str("module")
			if level := node.Integer("level"); level > 0 {
				base := filepath.Dir(filePath)
				for i := int64(0); i < level-1; i++ {
					base = filepath.Dir(base)
				}
				if module != "" {
					if !add(module, base) {
						return nil, false
					}
				} else {
					for _, alias := range node.List("names") {
						if !add(alias.Str("name"), base) {
							return nil, false
						}
					}
				}
			} else if module != "" {
				for _, root := range roots {
					if !add(module, root) {
						return nil, false
					}
				}
			}
		}
	}
	return out, true
}

// prrModuleCandidates is _module_to_file_candidates(module_dotted, base).
func prrModuleCandidates(module, base string) ([]string, bool) {
	var parts []string
	for _, p := range strings.Split(module, ".") {
		if p != "" {
			parts = append(parts, p)
		}
	}
	if len(parts) == 0 {
		return nil, true
	}
	b := base
	for _, p := range parts {
		if !pyx.PtASCII(p) || !prrPlainComponent(p) {
			codemap.PrrHandOff("periphery_module") // a name the parser may have normalized, or Windows may respell
			return nil, false
		}
		b = prrPathJoin(b, p)
	}
	withPy, ok := prrWithSuffix(b, ".py")
	if !ok {
		codemap.PrrHandOff("periphery_module")
		return nil, false
	}
	return []string{withPy, prrPathJoin(b, "__init__.py")}, true
}

// prrPythonSearchRoots is _python_search_roots(target): the target's
// directory, the current directory and every `src` ancestor, deduplicated by
// their resolved spelling (the first one stays).
func prrPythonSearchRoots(filePath string) ([]string, bool) {
	cwd, err := os.Getwd()
	if err != nil {
		codemap.PrrHandOff("periphery_cwd")
		return nil, false
	}
	roots := []string{filepath.Dir(filePath), cwd}
	for p := filepath.Dir(filePath); ; {
		if filepath.Base(p) == "src" && p != filepath.VolumeName(p)+`\` {
			roots = append(roots, p)
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range roots {
		real, ok := platform.ResolveExisting(filepath.Clean(r))
		if !ok {
			codemap.PrrHandOff("periphery_cwd")
			return nil, false
		}
		if !seen[real] {
			seen[real] = true
			out = append(out, r)
		}
	}
	return out, true
}

// prrJSOneHop is _resolve_js_ts_one_hop(target, content).
func prrJSOneHop(filePath, content string) ([]string, bool) {
	re := codesum.SmJS()
	rawLines := pyx.SplitLines(content)
	cleanLines := pyx.SplitLines(codesum.SmStripJS(content))
	var specs []string
	for i := 0; i < len(rawLines) && i < len(cleanLines); i++ {
		cs := pyx.StripSpace(cleanLines[i])
		if cs == "" || pyx.ReMatch(re.Imp, cs) == nil {
			continue
		}
		for _, rx := range []*regexp2.Regexp{re.FromSpec, re.SideEffectSpec} {
			for _, m := range pyx.ReFindAll(rx, rawLines[i]) {
				spec, _ := codesum.SmGroupN(m, 1)
				if strings.HasPrefix(spec, ".") {
					specs = append(specs, spec)
				}
			}
		}
	}
	base := filepath.Dir(filePath)
	var out []string
	for _, spec := range specs {
		cands, ok := prrJSSpecCandidates(spec, base)
		if !ok {
			return nil, false
		}
		out = append(out, cands...)
	}
	return out, true
}

// prrJSSpecCandidates is _resolve_js_ts_spec(spec, base_dir).
func prrJSSpecCandidates(spec, base string) ([]string, bool) {
	target := base
	for _, part := range strings.FieldsFunc(spec, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == "." {
			continue // pathlib drops "." components
		}
		if !prrPlainComponent(part) {
			codemap.PrrHandOff("periphery_spec")
			return nil, false
		}
		target = prrPathJoin(target, part)
	}
	suffix := prrNameSuffix(codesum.PrrBaseName(target))
	if !pyx.PtASCII(suffix) {
		codemap.PrrHandOff("periphery_spec")
		return nil, false
	}
	if prrJSSuffixes[strings.ToLower(suffix)] {
		return []string{target}, true
	}
	var out []string
	for _, ext := range prrJSExtProbe {
		c, ok := prrWithSuffix(target, ext)
		if !ok {
			codemap.PrrHandOff("periphery_spec") // with_suffix's ValueError empties the whole result
			return nil, false
		}
		out = append(out, c)
	}
	for _, idx := range prrJSIndexProbe {
		out = append(out, prrPathJoin(target, idx))
	}
	return out, true
}

// ---- build_periphery_skeleton ----------------------------------------------------------

// prrPeripheryBlock is build_periphery_skeleton(related, shown_paths=shown):
// periphery_exposure.build(paths, PERIPHERY_MAX_FILES, PERIPHERY_BUDGET_CHARS,
// summarize_code_file, shown). The user did not open these files: each is
// redacted whole before any line is picked (a short line, or a custom rule
// spanning omitted lines, is still caught); a file that cannot be read or
// redacted, or no longer fits the read's redaction budget, is skipped.
func prrPeripheryBlock(related []string) (string, []string, bool) {
	var parts, shown []string
	total := 0
	budget := prrNewRelatedBudget()
	for _, raw := range related {
		if len(parts) >= prrPeripheryMaxFiles || total >= prrPeripheryBudget {
			break
		}
		s, ok := prrSummarizeFile(raw, budget)
		if !ok {
			return "", nil, false
		}
		if s == nil || s.Text == "" {
			continue
		}
		chunk := "# periphery: " + redact.RdSafePath(codesum.PrrBaseName(raw)) + " (" + s.ReplacementType + ")\n" + s.Text
		n := pyx.RuneLen(chunk)
		if total+n > prrPeripheryBudget {
			break
		}
		parts = append(parts, chunk)
		total += n
		shown = append(shown, raw)
	}
	return strings.Join(parts, "\n\n"), shown, true
}

// prrMaxRelatedBytes is periphery_exposure.MAX_RELATED_BYTES: redacting takes
// about a millisecond per KB and the Read hook waits for it, so this is what
// ONE read may redact: all its related files and their maps together.
const prrMaxRelatedBytes = 400 * 1024

// prrRelatedBudget is build's `left`, shared by every related file of one read.
type prrRelatedBudget struct{ left int64 }

func prrNewRelatedBudget() *prrRelatedBudget {
	return &prrRelatedBudget{left: prrMaxRelatedBytes}
}

// spend is build's spend(size): false, with nothing taken, when size does not
// fit what is left.
func (b *prrRelatedBudget) spend(size int64) bool {
	if size > b.left {
		return false
	}
	b.left -= size
	return true
}

// prrSummarizeFile is the body of build's loop for one path: a file larger
// than what the budget has left is skipped unread; otherwise at most left+1
// bytes are read (it may have grown since), and a read that no longer fits is
// skipped too. The bytes are decoded with errors="replace" and universal
// newlines, redacted whole (redact_for_cut(raw_text)), then
// summarize_code_file(path, content=safe): its size as the UTF-8 length of
// that text and its tokens estimated from it. When the redaction changed the
// text and broke the summary, _raw_map_if_clean may keep the map of the raw
// source. nil with ok=true: the file is skipped (unreadable, over the budget,
// or no redactor). ok=false: hand off.
func prrSummarizeFile(raw string, budget *prrRelatedBudget) (*codesum.PrrSummary, bool) {
	f, err := os.Open(filepath.Clean(raw))
	if err != nil {
		return nil, true
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.Size() > budget.left {
		return nil, true
	}
	b, err := io.ReadAll(io.LimitReader(f, budget.left+1))
	if err != nil || !budget.spend(int64(len(b))) {
		return nil, true
	}
	rawText := strings.ReplaceAll(strings.ReplaceAll(pyx.CmDecodeUTF8Replace(b), "\r\n", "\n"), "\r", "\n")
	safe, ok := redact.RdRedactForCut(rawText, redact.RdNoCut, redact.RdCutMargin, nil)
	if !ok {
		return nil, true
	}
	s, ok := prrSummarizeText(raw, safe)
	if !ok {
		return nil, false
	}
	if safe != rawText && !s.Eligible {
		return prrRawMapIfClean(raw, rawText, safe, s, budget)
	}
	return s, true
}

// prrSummarizeText is summarize_code_file(path, content=text).
func prrSummarizeText(raw, text string) (*codesum.PrrSummary, bool) {
	s, ok := codesum.PrrSummarize(raw, text, 0, 0, pyx.PtEstimateTokens(text), int64(len(text)))
	if !ok {
		codemap.PrrHandOff("periphery_structure")
		return nil, false
	}
	return s, true
}

// prrRawMapWindow is periphery_exposure._WINDOW.
const prrRawMapWindow = 6

// prrRawMapIfClean is periphery_exposure._raw_map_if_clean: a placeholder can
// break the parse of redacted source. The map of the raw source is kept only
// when it is a parsed map that holds, in any letter case, no 6-character piece
// and no word of what the redactor changed on a line (two values on one line
// make one span, names between them included), and the redactor finds nothing
// to change in it; otherwise the redacted digest (fallback) stands. The check
// of the map spends from the read's budget (nil: no budget). Pieces and
// windows count code points, as in Python.
func prrRawMapIfClean(raw, rawText, safe string, fallback *codesum.PrrSummary, budget *prrRelatedBudget) (*codesum.PrrSummary, bool) {
	removed, ok := prrRemovedSpans(rawText, safe)
	if !ok {
		return fallback, true
	}
	result, ok := prrSummarizeText(raw, rawText)
	if !ok {
		return nil, false
	}
	if !result.Eligible || !prrRawMapShowsNone(removed, result.Text, budget) {
		return fallback, true
	}
	return result, true
}

// prrRemovedSpans is the span the redactor changed on each line of rawText
// (the part between the common prefix and suffix with the line of safe).
// ok=false: the line counts differ.
func prrRemovedSpans(rawText, safe string) ([]string, bool) {
	rawLines, safeLines := pyx.SplitLines(rawText), pyx.SplitLines(safe)
	if len(rawLines) != len(safeLines) {
		return nil, false
	}
	var removed []string
	for i := range rawLines {
		if rawLines[i] == safeLines[i] {
			continue
		}
		a, b := []rune(rawLines[i]), []rune(safeLines[i])
		n := min(len(a), len(b))
		start := 0
		for start < n && a[start] == b[start] {
			start++
		}
		end := 0
		for end < n-start && a[len(a)-1-end] == b[len(b)-1-end] {
			end++
		}
		removed = append(removed, string(a[start:len(a)-end]))
	}
	return removed, true
}

var (
	// periphery_exposure._PLACEHOLDER
	prrPlaceholderRe = pyx.LazyPy(`\[CREDENTIAL REDACTED: [^\]]{1,256}\]`, 0)
	prrWordRe        = pyx.LazyPy(`\w{3,}`, 0)
	prrPunctWordRe   = pyx.LazyPy("[^\\s'\"`,;()\\[\\]{}=:]{3,}", 0)
)

// prrRawMapShowsNone is the check of _raw_map_if_clean after the parse:
// _nothing_to_hide(map, spend), then no word (\w{3,}, or a run of 3+
// characters that are not space, quote or ,;()[]{}=:) and no 6-character
// window of any casefolded removed span in the casefolded map. Text with
// Unicode this port may fold or classify unlike CPython is refused: the
// redacted digest is always safe to show.
func prrRawMapShowsNone(removed []string, mapText string, budget *prrRelatedBudget) bool {
	if !prrNothingToHide(mapText, budget) {
		return false
	}
	if pyx.HookTextUnsure(mapText) {
		return false
	}
	text := cases.Fold().String(mapText)
	for _, r := range removed {
		if pyx.HookTextUnsure(r) {
			return false
		}
		piece := cases.Fold().String(r)
		words := append(posttool.PtMatchStrs(prrWordRe(), piece, 0), posttool.PtMatchStrs(prrPunctWordRe(), piece, 0)...)
		for _, w := range words {
			if strings.Contains(text, w) {
				return false
			}
		}
		rs := []rune(piece)
		for i := 0; i < max(1, len(rs)-prrRawMapWindow+1); i++ {
			if strings.Contains(text, string(rs[i:min(i+prrRawMapWindow, len(rs))])) {
				return false
			}
		}
	}
	return true
}

// prrNothingToHide is periphery_exposure._nothing_to_hide(text, spend): the
// redactor changes nothing in text but the label of a placeholder already
// there. A placeholder that itself changes holds a secret and does not pass,
// nor does a text (with its placeholders) larger than what the budget has left.
func prrNothingToHide(text string, budget *prrRelatedBudget) bool {
	re := prrPlaceholderRe()
	var held []string
	seen := map[string]bool{}
	size := int64(len(text))
	for _, p := range posttool.PtMatchStrs(re, text, 0) {
		if !seen[p] {
			seen[p] = true
			held = append(held, p)
			size += int64(len(p))
		}
	}
	if budget != nil && !budget.spend(size) {
		return false
	}
	safe, ok := redact.RdRedactForCut(text, redact.RdNoCut, redact.RdCutMargin, nil)
	if !ok {
		return false
	}
	for _, p := range held {
		if s, ok := redact.RdRedactForCut(p, redact.RdNoCut, redact.RdCutMargin, nil); !ok || s != p {
			return false
		}
	}
	if safe == text {
		return true
	}
	blank := func(s string) string {
		return pyx.ReSub(re, s, func(*regexp2.Match) string { return "[]" }, 0)
	}
	return blank(safe) == blank(text)
}
