package preread

// prr_bignoncode.go: big_noncode_read.try_big_noncode_read, the opt-in
// (v5_big_noncode_read / TOKEN_OPTIMIZER_BIG_NONCODE_READ, default off)
// structured preview of a whole first read of a 40 KiB..10 MiB non-code file
// (lockfiles, logs, CSV/TSV, JSONL, JSON data dumps, minified bundles and
// source maps, generated artifacts). Python archives the full (redacted)
// original BEFORE it builds the preview, so the archive is written even when
// the preview is then declined; the plan here builds the preview read-only and
// the run archives, then either serves the deny (second ledger upsert, the
// decision line, the savings and compression rows, stdout) or falls through to
// the first-read compress path the plan prepared as well.
//
// Hand-offs ("big_noncode_*"): text whose regex classes or case mapping may
// differ between Go and CPython, a repr() of non-ASCII text, a CSV with NUL
// characters (the csv module's NUL rule changed in 3.11), JSON this port cannot
// judge, a compaction reset in the same call, custom redaction patterns.

import (
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

const (
	bnMinBytes       = 40 * 1024
	bnJSONMinBytes   = 64 * 1024
	bnMaxBytes       = 10 * 1024 * 1024
	bnMinSavings     = 0.40
	bnMaxPreview     = 6000
	bnStrictPreview  = 2400
	bnMinLines       = 15
	bnFeature        = "big_read_preview"
	bnReplType       = "big_noncode_preview"
	bnCSVFieldLimit  = 128 * 1024
	bnHandOffUnicode = "big_noncode_unicode"
)

var (
	errBNExc    = errors.New("python exception") // caught by the builder's own try (or the caller's)
	errBNUnsure = errors.New("not sure")         // hand off
)

var bnLockNames = map[string]bool{
	"package-lock.json": true, "npm-shrinkwrap.json": true, "shrinkwrap.json": true, "pnpm-lock.yaml": true,
	"yarn.lock": true, "cargo.lock": true, "uv.lock": true, "poetry.lock": true, "composer.lock": true,
	"gemfile.lock": true, "go.sum": true, "flake.lock": true, "podfile.lock": true, "pipfile.lock": true,
	"bun.lock": true, "packages.lock.json": true, "mix.lock": true, "pubspec.lock": true, "paket.lock": true,
	"pdm.lock": true, "conda-lock.yml": true,
}

var bnMinifiedSuffixes = []string{".min.js", ".min.css", ".min.mjs", ".min.cjs", ".bundle.js", ".bundle.css",
	".chunk.js", ".chunk.css", ".js.map", ".css.map"}

var bnGeneratedSuffixes = map[string]bool{".snap": true, ".har": true, ".sarif": true, ".lcov": true}

var bnSourceSuffixes = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields(`.py .pyi .js .jsx .ts .tsx .mjs .cjs .mts .cts
		.go .rs .java .kt .kts .swift .c .cc .cpp .cxx .h .hh .hpp .cs .rb .php .sh .bash .zsh .fish
		.ps1 .sql .html .htm .css .scss .sass .less .vue .svelte .astro .ex .exs .erl .hs .lua
		.r .jl .dart .scala .clj .cljs .tf .hcl .proto .graphql .gql .zig .nim .ml .mli .fs .fsx
		.groovy .pl .pm .vb .asm .s .cmake .gradle .nix .dhall .prisma .sol
		.md .mdx .rst .txt .adoc .org .tex .yaml .yml .toml .ini .cfg .conf .properties .xml`) {
		m[s] = true
	}
	return m
}()

var bnConfigJSON = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields(`package.json tsconfig.json jsconfig.json settings.json settings.local.json
		config.json hooks.json plugin.json marketplace.json composer.json manifest.json launch.json tasks.json
		extensions.json vercel.json netlify.json firebase.json angular.json nx.json turbo.json lerna.json
		renovate.json devcontainer.json deno.json deno.jsonc biome.json biome.jsonc babel.config.json
		jest.config.json wrangler.json wrangler.jsonc mcp.json .mcp.json claude.json .claude.json
		.eslintrc.json .prettierrc.json project.json workspace.json appsettings.json`) {
		m[s] = true
	}
	return m
}()

var bnConfigDirs = map[string]bool{".claude": true, ".codex": true, ".cursor": true, ".vscode": true, ".github": true,
	".config": true, ".idea": true, ".husky": true, ".circleci": true}

type bnRegexps struct {
	rotated, level, important, timestamp, errorKey, cargoName, snapExport *regexp2.Regexp
}

var (
	bnReOnce sync.Once
	bnRe     *bnRegexps
)

func bnRegex() *bnRegexps {
	bnReOnce.Do(func() {
		var firstErr error
		c := func(p string, fl int) *regexp2.Regexp {
			re, err := pyx.ReCompile(p, fl)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			return re
		}
		r := &bnRegexps{
			rotated:    c(`\.log\.\d+(?:-\d+)*$`, pyx.ReI),
			level:      c(`\b(FATAL|CRITICAL|SEVERE|ALERT|EMERG|ERROR|ERR|WARN|WARNING|INFO|DEBUG|TRACE)\b`, 0),
			important:  c(`(?:\b(?:FATAL|CRITICAL|SEVERE|ALERT|EMERG|ERROR|WARN|WARNING|FAILED|PANIC)\b|Traceback \(most recent call last\):|(?:Exception|Error|Panic):\s|^\s+File "[^"]+", line \d+|^\s+at\s+\S+\s*\([^)]+:\d+|^Caused by:)`, pyx.ReI),
			timestamp:  c(`\b\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`, 0),
			errorKey:   c(`^(?:error|errors|err|warning|warnings|warn|failure|failures|diagnostics?)$`, pyx.ReI),
			cargoName:  c(`^\s*name\s*=\s*"([^"]+)"`, 0),
			snapExport: c("^exports\\[`([^`]+)`\\]", 0),
		}
		if firstErr == nil {
			bnRe = r
		}
	})
	return bnRe
}

// bnLower and bnUpper are str.lower() and str.upper() (hook_text.go).
func bnLower(s string) string { return pyx.HookLower(s) }
func bnUpper(s string) string { return pyx.HookUpper(s) }

// bnClassify is classify_big_noncode_file ("" = never intercepted);
// ok=false: hand off.
func bnClassify(filePath string) (string, bool) {
	name := bnLower(codesum.PrrBaseName(filePath))
	if pyx.HookTextUnsure(name) || bnRegex() == nil {
		return "", false
	}
	ext := ""
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		ext = name[i:]
	}
	if strings.HasPrefix(name, ".env") {
		return "", true
	}
	if bnLockNames[name] {
		return "lockfile", true
	}
	for _, suf := range bnMinifiedSuffixes {
		if strings.HasSuffix(name, suf) {
			return "minified", true
		}
	}
	if ext == ".map" {
		return "minified", true
	}
	if ext == ".log" || pyx.ReSearch(bnRegex().rotated, name) != nil {
		return "log", true
	}
	if bnSourceSuffixes[ext] {
		return "", true
	}
	switch ext {
	case ".csv", ".tsv":
		return "csv", true
	case ".jsonl", ".ndjson":
		return "jsonl", true
	}
	if bnGeneratedSuffixes[ext] || name == "lcov.info" {
		return "generated", true
	}
	if ext == ".json" {
		if bnConfigJSON[name] || strings.HasPrefix(name, "tsconfig.") || strings.HasPrefix(name, "appsettings.") ||
			strings.HasSuffix(name, ".config.json") {
			return "", true
		}
		parts := strings.FieldsFunc(filePath, func(r rune) bool { return r == '\\' || r == '/' })
		if len(parts) > 0 {
			parts = parts[:len(parts)-1]
		}
		for _, p := range parts {
			if bnConfigDirs[bnLower(p)] {
				return "", true
			}
		}
		return "json_data", true
	}
	return "", true
}

// ---- Python value helpers ----------------------------------------------------

// bnRepr is repr(v) of a parsed JSON value (ASCII strings only).
func bnRepr(v any) (string, error) {
	if s, isStr := v.(string); isStr {
		if !pyx.PtASCII(s) {
			return "", errBNUnsure
		}
		return pyx.ReprStr(s), nil
	}
	return bnStr(v)
}

// bnStr is str(v) of a parsed JSON value.
func bnStr(v any) (string, error) {
	switch x := v.(type) {
	case nil, bool, string, json.Number:
		s, _ := pyx.StrScalar(x)
		return s, nil
	case float64:
		return pyx.FloatStr(x), nil
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			r, err := bnRepr(e)
			if err != nil {
				return "", err
			}
			parts[i] = r
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	case pyx.JsonObj:
		parts := make([]string, len(x))
		for i, kv := range x {
			k, err := bnRepr(kv.K)
			if err != nil {
				return "", err
			}
			r, err := bnRepr(kv.V)
			if err != nil {
				return "", err
			}
			parts[i] = k + ": " + r
		}
		return "{" + strings.Join(parts, ", ") + "}", nil
	}
	return "", errBNUnsure
}

// bnTypeLabel is _json_type_label.
func bnTypeLabel(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case bool:
		return "bool"
	case json.Number:
		if pyx.NumberIsInt(x) {
			return "int"
		}
		return "float"
	case float64:
		return "float"
	case string:
		return "str"
	case []any:
		return "list[" + codemap.PrrThousands(int64(len(x))) + "]"
	case pyx.JsonObj:
		return "dict[" + codemap.PrrThousands(int64(len(x))) + "]"
	}
	return "object"
}

// bnGet is d.get(key, def) on a value that must be a dict (AttributeError otherwise).
func bnGet(v any, key string, def any) (any, error) {
	d, ok := v.(pyx.JsonObj)
	if !ok {
		return nil, errBNExc
	}
	if x, has := pyx.JsonObjGet(d, key); has {
		return x, nil
	}
	return def, nil
}

// bnOrDict is `v or {}`.
func bnOrDict(v any) any {
	if pyx.TruthyAny(v) {
		return v
	}
	return pyx.JsonObj{}
}

// bnIter is iter(v): list items, str characters, dict keys; TypeError otherwise.
func bnIter(v any) ([]any, error) {
	switch x := v.(type) {
	case []any:
		return x, nil
	case string:
		var out []any
		for _, r := range x {
			out = append(out, string(r))
		}
		return out, nil
	case pyx.JsonObj:
		out := make([]any, len(x))
		for i, kv := range x {
			out[i] = kv.K
		}
		return out, nil
	}
	return nil, errBNExc
}

// bnCounter is a collections.Counter of str keys (insertion order kept).
type bnCounter struct {
	keys   []string
	counts map[string]int64
}

func newBNCounter() *bnCounter { return &bnCounter{counts: map[string]int64{}} }

func (c *bnCounter) add(k string) {
	if _, seen := c.counts[k]; !seen {
		c.keys = append(c.keys, k)
	}
	c.counts[k]++
}

// mostCommon is most_common(n) (n < 0: all): count descending, ties in insertion order.
func (c *bnCounter) mostCommon(n int) []string {
	ks := append([]string(nil), c.keys...)
	sort.SliceStable(ks, func(i, j int) bool { return c.counts[ks[i]] > c.counts[ks[j]] })
	if n >= 0 && len(ks) > n {
		ks = ks[:n]
	}
	return ks
}

func bnSortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ---- shared formatting ---------------------------------------------------------

func bnClip(line string, maxLen int) string {
	n := pyx.RuneLen(line)
	if n <= maxLen {
		return line
	}
	return pyx.RuneHead(line, maxLen-18) + "... (" + codemap.PrrThousands(int64(n)) + " chars)"
}

// bnIsErrorLine is _is_error_line.
func bnIsErrorLine(line string, strict bool) bool {
	if posttool.PtIsErrorOrFailureLine(posttool.PtVisRegex(), line, strict, true) {
		return true
	}
	if strict {
		return false
	}
	return pyx.ReSearch(bnRegex().important, line) != nil
}

// bnHeadTail is _format_head_tail.
func bnHeadTail(lines []string, headN, tailN, lineCap int, place string, strictErrors, skipMiddle bool) []string {
	total := len(lines)
	var out []string
	if total <= headN+tailN {
		for i, ln := range lines {
			out = append(out, "L"+strconv.Itoa(i+1)+": "+bnClip(ln, lineCap))
		}
		return out
	}
	shown := func(ln string) string {
		if bnIsErrorLine(ln, false) {
			return ln
		}
		return bnClip(ln, lineCap)
	}
	out = append(out, "Head (lines 1-"+strconv.Itoa(headN)+"):")
	for i := 0; i < headN; i++ {
		out = append(out, "  L"+strconv.Itoa(i+1)+": "+shown(lines[i]))
	}
	midStart, midEnd := headN+1, total-tailN
	var kept []int
	if !skipMiddle {
		for i := headN; i < total-tailN; i++ {
			if bnIsErrorLine(lines[i], strictErrors) {
				kept = append(kept, i)
			}
		}
	}
	omitted := (total - headN - tailN) - len(kept)
	placeNote := ""
	if place != "" {
		placeNote = " in " + place
	}
	if len(kept) > 0 {
		out = append(out, "  Preserved error/failure lines ("+strconv.Itoa(len(kept))+" verbatim):")
		for _, i := range kept {
			out = append(out, "  L"+strconv.Itoa(i+1)+": "+lines[i])
		}
	}
	if omitted > 0 {
		out = append(out, "  ... ("+codemap.PrrThousands(int64(omitted))+" lines omitted"+placeNote+", lines "+
			strconv.Itoa(midStart)+"-"+strconv.Itoa(midEnd)+") ...")
	}
	out = append(out, "Tail (lines "+strconv.Itoa(total-tailN+1)+"-"+strconv.Itoa(total)+"):")
	for i := total - tailN; i < total; i++ {
		out = append(out, "  L"+strconv.Itoa(i+1)+": "+shown(lines[i]))
	}
	return out
}

// bnLoads is json.loads with the port's hand-off: (nil, errBNExc) for a
// decode error, errBNUnsure when the port cannot judge.
func bnLoads(s string) (any, error) {
	v, err := pyx.JsonLoads(s)
	if err == pyx.ErrPyJSONUnsure {
		return nil, errBNUnsure
	}
	if err != nil {
		return nil, errBNExc
	}
	return v, nil
}

// ---- the builders ----------------------------------------------------------------

// bnInput is a builder's arguments. Kind checks use the real name (name,
// lname: Path(file_path).name, lowered); only emitted text is redacted
// (shownName: safe_path of the name, shownLName: lowered).
type bnInput struct {
	content, filePath, name, lname string
	shownName, shownLName          string
	lines                          []string
}

func bnPreviewLockfile(in *bnInput) (string, int, error) {
	var summary, pkgNames []string
	name := in.lname
	switch {
	case strings.HasSuffix(name, ".json"):
		err := func() error {
			data, err := bnLoads(in.content)
			if err != nil {
				return err
			}
			d, isDict := data.(pyx.JsonObj)
			if !isDict {
				return nil
			}
			lfVer, hasVer := pyx.JsonObjGet(d, "lockfileVersion")
			rootName, hasName := pyx.JsonObjGet(d, "name")
			if !hasName {
				rootName = ""
			}
			packages, _ := pyx.JsonObjGet(d, "packages")
			deps, _ := pyx.JsonObjGet(d, "dependencies")
			nodes, _ := pyx.JsonObjGet(d, "nodes")
			count := int64(-1)
			if p, ok := packages.(pyx.JsonObj); ok {
				count = int64(len(p))
				if _, has := pyx.JsonObjGet(p, ""); has {
					count--
				}
				count = max(0, count)
				for _, kv := range p {
					if kv.K != "" {
						parts := strings.Split(kv.K, "node_modules/")
						pkgNames = append(pkgNames, parts[len(parts)-1])
					}
				}
			} else if dd, ok := deps.(pyx.JsonObj); ok {
				count = int64(len(dd))
				for _, kv := range dd {
					pkgNames = append(pkgNames, kv.K)
				}
			} else if nd, ok := nodes.(pyx.JsonObj); ok {
				count = int64(len(nd))
				for _, kv := range nd {
					pkgNames = append(pkgNames, kv.K)
				}
			}
			meta := []string{"format=" + in.shownLName}
			if pyx.TruthyAny(rootName) {
				s, err := bnStr(rootName)
				if err != nil {
					return err
				}
				meta = append(meta, "project="+s)
			}
			if hasVer && lfVer != nil {
				s, err := bnStr(lfVer)
				if err != nil {
					return err
				}
				meta = append(meta, "lockfileVersion="+s)
			}
			if count >= 0 {
				meta = append(meta, "packages="+codemap.PrrThousands(count))
			}
			summary = append(summary, "Shape: "+strings.Join(meta, ", "))
			return nil
		}()
		if err == errBNUnsure {
			return "", 0, err
		}
		if err != nil {
			pkgNames = nil // the except: names gathered before the failure are kept in Python
		}
	case name == "cargo.lock" || name == "uv.lock" || name == "poetry.lock":
		inPkg := false
		for _, ln := range in.lines {
			if pyx.StripSpace(ln) == "[[package]]" {
				inPkg = true
			} else if inPkg {
				if m := pyx.ReMatch(bnRegex().cargoName, ln); m != nil {
					g, _ := codesum.SmGroupN(m, 1)
					pkgNames = append(pkgNames, g)
					inPkg = false
				}
			}
		}
		summary = append(summary, "Shape: format="+name+", packages="+codemap.PrrThousands(int64(len(pkgNames))))
	case name == "go.sum":
		mods := map[string]bool{}
		for _, ln := range in.lines {
			if pyx.StripSpace(ln) != "" {
				mods[strings.FieldsFunc(ln, pyx.IsPySpace)[0]] = true
			}
		}
		pkgNames = bnSortedSet(mods)
		summary = append(summary, "Shape: format=go.sum, entries="+codemap.PrrThousands(int64(len(in.lines)))+
			", unique_modules="+codemap.PrrThousands(int64(len(mods))))
	case name == "yarn.lock":
		for _, ln := range in.lines {
			if ln == "" || pyx.IsPySpace([]rune(ln)[0]) || strings.HasPrefix(ln, "#") || !strings.HasSuffix(ln, ":") {
				continue
			}
			pkgNames = append(pkgNames, strings.Trim(strings.TrimRight(ln, ":"), `"`))
		}
		summary = append(summary, "Shape: format=yarn.lock, entries="+codemap.PrrThousands(int64(len(pkgNames))))
	case name == "pnpm-lock.yaml":
		inPkgs := false
		for _, ln := range in.lines {
			if strings.HasPrefix(ln, "packages:") {
				inPkgs = true
				continue
			}
			if inPkgs {
				if ln != "" && !pyx.IsPySpace([]rune(ln)[0]) {
					break
				}
				if strings.HasPrefix(ln, "  ") && !strings.HasPrefix(ln, "   ") && strings.HasSuffix(codesum.PrrPyRstrip(ln), ":") {
					pkgNames = append(pkgNames, strings.Trim(strings.TrimRight(pyx.StripSpace(ln), ":"), `'"`))
				}
			}
		}
		summary = append(summary, "Shape: format=pnpm-lock.yaml, packages="+codemap.PrrThousands(int64(len(pkgNames))))
	default:
		summary = append(summary, "Shape: format="+in.shownLName+", lines="+codemap.PrrThousands(int64(len(in.lines))))
	}
	if len(pkgNames) > 0 {
		sample := pkgNames
		more := ""
		if len(sample) > 15 {
			more = " (+" + codemap.PrrThousands(int64(len(pkgNames)-15)) + " more)"
			sample = sample[:15]
		}
		summary = append(summary, "Sample packages: "+strings.Join(sample, ", ")+more)
	}
	summary = append(summary, bnHeadTail(in.lines, 10, 6, 220, in.shownName, true, false)...)
	return strings.Join(summary, "\n"), 11, nil
}

func bnPreviewLog(in *bnInput) (string, int, error) {
	re := bnRegex()
	levels := newBNCounter()
	groups := map[string][]int{}
	var order []string
	firstTS, lastTS := "", ""
	haveFirst := false
	for i, ln := range in.lines {
		idx := i + 1
		if m := pyx.ReSearch(re.level, ln); m != nil {
			lvl, _ := codesum.SmGroupN(m, 1)
			switch lvl {
			case "WARNING":
				lvl = "WARN"
			case "ERR":
				lvl = "ERROR"
			}
			levels.add(lvl)
		}
		if !haveFirst {
			if m := pyx.ReSearch(re.timestamp, ln); m != nil {
				firstTS, haveFirst = m.String(), true
			}
		}
		if bnIsErrorLine(ln, false) {
			if _, seen := groups[ln]; !seen {
				order = append(order, ln)
			}
			groups[ln] = append(groups[ln], idx)
		}
	}
	for i := len(in.lines) - 1; i >= 0; i-- {
		if m := pyx.ReSearch(re.timestamp, in.lines[i]); m != nil {
			lastTS = m.String()
			break
		}
	}
	shape := []string{"lines=" + codemap.PrrThousands(int64(len(in.lines)))}
	if firstTS != "" && lastTS != "" && firstTS != lastTS {
		shape = append(shape, "time_range="+firstTS+" .. "+lastTS)
	} else if firstTS != "" {
		shape = append(shape, "time="+firstTS)
	}
	if len(levels.keys) > 0 {
		var parts []string
		for _, k := range levels.mostCommon(-1) {
			parts = append(parts, k+"="+codemap.PrrThousands(levels.counts[k]))
		}
		shape = append(shape, "levels=("+strings.Join(parts, ", ")+")")
	}
	out := []string{"Shape: " + strings.Join(shape, "; ")}
	total := 0
	for _, v := range groups {
		total += len(v)
	}
	if len(order) > 0 {
		out = append(out, "Errors/warnings/stack frames ("+codemap.PrrThousands(int64(total))+" total, "+codemap.PrrThousands(int64(len(order)))+" unique):")
		for _, text := range order {
			lns := groups[text]
			switch {
			case len(lns) == 1:
				out = append(out, "  L"+strconv.Itoa(lns[0])+": "+text)
			case len(lns) <= 4:
				refs := make([]string, len(lns))
				for i, n := range lns {
					refs[i] = "L" + strconv.Itoa(n)
				}
				out = append(out, "  "+strings.Join(refs, ",")+" (x"+strconv.Itoa(len(lns))+"): "+text)
			default:
				out = append(out, "  L"+strconv.Itoa(lns[0])+"..L"+strconv.Itoa(lns[len(lns)-1])+" (x"+strconv.Itoa(len(lns))+"): "+text)
			}
		}
	} else {
		out = append(out, "Errors/warnings: 0 detected.")
	}
	out = append(out, bnHeadTail(in.lines, 8, 12, 220, in.shownName, false, true)...)
	return strings.Join(out, "\n"), 9, nil
}

// bnCSVReader is csv.reader(io.StringIO(content), delimiter=delim) with the
// excel dialect (quotechar '"', doublequote, strict=False, no escapechar).
type bnCSVReader struct {
	lines []string // StringIO lines, each with its "\n"
	li    int
	delim rune
}

const (
	csvStartRecord = iota
	csvStartField
	csvInField
	csvInQuoted
	csvQuoteInQuoted
	csvEatCRNL
)

// next returns the next row; done=true at the end of the input; errBNExc for csv.Error.
func (r *bnCSVReader) next() (fields []string, done bool, err error) {
	state := csvStartRecord
	var field []rune
	fields = []string{}
	save := func() { fields = append(fields, string(field)); field = field[:0] }
	add := func(c rune) error {
		if len(field) >= bnCSVFieldLimit {
			return errBNExc // field larger than field limit
		}
		field = append(field, c)
		return nil
	}
	const eol = rune(-1)
	process := func(c rune) error {
		switch state {
		case csvStartRecord:
			if c == eol {
				return nil
			}
			if c == '\n' || c == '\r' {
				state = csvEatCRNL
				return nil
			}
			state = csvStartField
			fallthrough
		case csvStartField:
			switch {
			case c == '\n' || c == '\r' || c == eol:
				save()
				if c == eol {
					state = csvStartRecord
				} else {
					state = csvEatCRNL
				}
			case c == '"':
				state = csvInQuoted
			case c == r.delim:
				save()
			default:
				if err := add(c); err != nil {
					return err
				}
				state = csvInField
			}
		case csvInField:
			switch {
			case c == '\n' || c == '\r' || c == eol:
				save()
				if c == eol {
					state = csvStartRecord
				} else {
					state = csvEatCRNL
				}
			case c == r.delim:
				save()
				state = csvStartField
			default:
				return add(c)
			}
		case csvInQuoted:
			switch {
			case c == eol:
			case c == '"':
				state = csvQuoteInQuoted
			default:
				return add(c)
			}
		case csvQuoteInQuoted:
			switch {
			case c == '"':
				if err := add(c); err != nil {
					return err
				}
				state = csvInQuoted
			case c == r.delim:
				save()
				state = csvStartField
			case c == '\n' || c == '\r' || c == eol:
				save()
				if c == eol {
					state = csvStartRecord
				} else {
					state = csvEatCRNL
				}
			default:
				if err := add(c); err != nil {
					return err
				}
				state = csvInField
			}
		case csvEatCRNL:
			switch {
			case c == '\n' || c == '\r':
			case c == eol:
				state = csvStartRecord
			default:
				return errBNExc // new-line character seen in unquoted field
			}
		}
		return nil
	}
	for {
		if r.li >= len(r.lines) {
			if len(field) != 0 || state == csvInQuoted {
				save()
				return fields, false, nil
			}
			return nil, true, nil
		}
		line := r.lines[r.li]
		r.li++
		for _, c := range line {
			if err := process(c); err != nil {
				return nil, false, err
			}
		}
		if err := process(eol); err != nil {
			return nil, false, err
		}
		if state == csvStartRecord {
			return fields, false, nil
		}
	}
}

func bnStringIOLines(s string) []string {
	var out []string
	for s != "" {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

func bnPreviewCSV(in *bnInput) (string, int, error) {
	if strings.ContainsRune(in.content, 0) {
		codemap.PrrHandOff("big_noncode_csv_nul")
		return "", 0, errBNUnsure
	}
	delim, label := ',', "CSV (comma)"
	if strings.HasSuffix(in.lname, ".tsv") {
		delim, label = '\t', "TSV (tab)"
	}
	var header, sample []string
	rows := 0
	rd := &bnCSVReader{lines: bnStringIOLines(in.content), delim: delim}
	err := func() error {
		h, done, err := rd.next()
		if err != nil {
			return err
		}
		if done {
			h = []string{}
		}
		header = h
		sample = make([]string, len(header))
		for {
			row, done, err := rd.next()
			if err != nil {
				return err
			}
			if done {
				return nil
			}
			rows++
			if rows <= 20 {
				for i, val := range row {
					if i >= len(sample) {
						break
					}
					if sample[i] == "" && pyx.StripSpace(val) != "" {
						sample[i] = pyx.RuneHead(pyx.StripSpace(val), 40)
					}
				}
			}
		}
	}()
	if err != nil {
		rows = max(0, len(in.lines)-1)
	}
	out := []string{"Shape: " + label + ", rows=" + codemap.PrrThousands(int64(rows)) + ", columns=" + strconv.Itoa(len(header))}
	if len(header) > 0 {
		var cols []string
		for i, col := range header {
			if i >= 15 {
				break
			}
			ex := ""
			if i < len(sample) {
				ex = sample[i]
			}
			if ex != "" {
				r, err := bnRepr(ex)
				if err != nil {
					return "", 0, err
				}
				cols = append(cols, col+" (e.g. "+r+")")
			} else {
				cols = append(cols, col)
			}
		}
		more := ""
		if len(header) > 15 {
			more = " (+" + strconv.Itoa(len(header)-15) + " more)"
		}
		out = append(out, "Columns: "+strings.Join(cols, ", ")+more)
	}
	out = append(out, bnHeadTail(in.lines, 8, 5, 220, in.shownName, false, false)...)
	return strings.Join(out, "\n"), 9, nil
}

// bnErrKeyMatch is _ERROR_KEY_RE.match(k) for a decoded key.
func bnErrKeyMatch(k string) (bool, error) {
	if pyx.HookTextUnsure(k) {
		codemap.PrrHandOff(bnHandOffUnicode)
		return false, errBNUnsure
	}
	return pyx.ReMatch(bnRegex().errorKey, k) != nil, nil
}

func bnPreviewJSONL(in *bnInput) (string, int, error) {
	total := len(in.lines)
	valid := 0
	type numLine struct {
		n    int
		text string
	}
	var nonJSON, errRecs []numLine
	keyCounts := newBNCounter()
	keyTypes := map[string]map[string]bool{}
	for i, ln := range in.lines {
		idx := i + 1
		s := pyx.StripSpace(ln)
		if s == "" {
			continue
		}
		obj, err := bnLoads(s)
		if err == errBNUnsure {
			return "", 0, err
		}
		if err != nil {
			nonJSON = append(nonJSON, numLine{idx, bnClip(s, 180)})
			continue
		}
		d, isDict := obj.(pyx.JsonObj)
		if !isDict {
			continue
		}
		valid++
		if valid <= 500 || idx > total-20 {
			for _, kv := range d {
				keyCounts.add(kv.K)
				if keyTypes[kv.K] == nil {
					keyTypes[kv.K] = map[string]bool{}
				}
				keyTypes[kv.K][bnTypeLabel(kv.V)] = true
			}
		}
		hasErr := false
		for _, kv := range d {
			m, err := bnErrKeyMatch(kv.K)
			if err != nil {
				return "", 0, err
			}
			if m && pyx.TruthyAny(kv.V) {
				hasErr = true
				break
			}
			if lk := bnLower(kv.K); lk == "level" || lk == "severity" {
				if v, isStr := kv.V.(string); isStr {
					switch bnUpper(v) {
					case "ERROR", "FATAL", "CRITICAL", "WARN", "WARNING":
						hasErr = true
					}
					if hasErr {
						break
					}
				}
			}
		}
		if hasErr || bnIsErrorLine(s, false) {
			errRecs = append(errRecs, numLine{idx, s})
		}
	}
	out := []string{"Shape: JSONL, lines=" + codemap.PrrThousands(int64(total)) + ", json_objects=" + codemap.PrrThousands(int64(valid)) +
		", non_json_lines=" + strconv.Itoa(len(nonJSON))}
	if len(keyCounts.keys) > 0 {
		var parts []string
		for _, k := range keyCounts.mostCommon(15) {
			types := bnSortedSet(keyTypes[k])
			if len(types) > 3 {
				types = types[:3]
			}
			parts = append(parts, k+" ("+strings.Join(types, "/")+")")
		}
		more := ""
		if len(keyCounts.keys) > 15 {
			more = " (+" + strconv.Itoa(len(keyCounts.keys)-15) + " more)"
		}
		out = append(out, "Schema keys: "+strings.Join(parts, ", ")+more)
	}
	if len(errRecs) > 0 {
		out = append(out, "Error/warning records ("+codemap.PrrThousands(int64(len(errRecs)))+"):")
		for _, r := range errRecs {
			out = append(out, "  L"+strconv.Itoa(r.n)+": "+r.text)
		}
	}
	if len(nonJSON) > 0 {
		out = append(out, "Non-JSON lines ("+codemap.PrrThousands(int64(len(nonJSON)))+"):")
		for i, r := range nonJSON {
			if i >= 20 {
				break
			}
			out = append(out, "  L"+strconv.Itoa(r.n)+": "+r.text)
		}
	}
	out = append(out, bnHeadTail(in.lines, 5, 3, 240, in.shownName, false, true)...)
	return strings.Join(out, "\n"), 6, nil
}

func bnPreviewJSONData(in *bnInput) (string, int, error) {
	var out []string
	data, err := bnLoads(in.content)
	if err == errBNUnsure {
		return "", 0, err
	}
	if err != nil {
		out = append(out, "Shape: JSON (unparsed), lines="+codemap.PrrThousands(int64(len(in.lines)))+", bytes="+codemap.PrrThousands(int64(len(in.content))))
		out = append(out, bnHeadTail(in.lines, 10, 6, 220, "", false, false)...)
		return strings.Join(out, "\n"), 11, nil
	}
	switch x := data.(type) {
	case []any:
		out = append(out, "Shape: JSON array, items="+codemap.PrrThousands(int64(len(x)))+", lines="+codemap.PrrThousands(int64(len(in.lines))))
		first := x
		if len(first) > 200 {
			first = first[:200]
		}
		itemTypes := newBNCounter()
		for _, it := range first {
			itemTypes.add(strings.SplitN(bnTypeLabel(it), "[", 2)[0])
		}
		var parts []string
		for _, k := range itemTypes.mostCommon(5) {
			parts = append(parts, k+"="+strconv.FormatInt(itemTypes.counts[k], 10))
		}
		out = append(out, "Item types: "+strings.Join(parts, ", "))
		keys := newBNCounter()
		ktypes := map[string]map[string]bool{}
		for _, it := range first {
			d, ok := it.(pyx.JsonObj)
			if !ok {
				continue
			}
			for _, kv := range d {
				keys.add(kv.K)
				if ktypes[kv.K] == nil {
					ktypes[kv.K] = map[string]bool{}
				}
				ktypes[kv.K][strings.SplitN(bnTypeLabel(kv.V), "[", 2)[0]] = true
			}
		}
		if len(keys.keys) > 0 {
			var schema []string
			for _, k := range keys.mostCommon(15) {
				ts := bnSortedSet(ktypes[k])
				if len(ts) > 2 {
					ts = ts[:2]
				}
				schema = append(schema, k+" ("+strings.Join(ts, "/")+")")
			}
			more := ""
			if len(keys.keys) > 15 {
				more = " (+" + strconv.Itoa(len(keys.keys)-15) + " more)"
			}
			out = append(out, "Item schema: "+strings.Join(schema, ", ")+more)
		}
		if len(x) > 0 {
			out = append(out, "First items:")
			for i := 0; i < len(x) && i < 3; i++ {
				out = append(out, "  ["+strconv.Itoa(i)+"]: "+bnClip(pyx.JsonDumps(x[i], false, false), 240))
			}
			if len(x) > 5 {
				out = append(out, "  ... ("+codemap.PrrThousands(int64(len(x)-5))+" items omitted in middle) ...")
				out = append(out, "Last items:")
				for i := len(x) - 2; i < len(x); i++ {
					out = append(out, "  ["+strconv.Itoa(i)+"]: "+bnClip(pyx.JsonDumps(x[i], false, false), 240))
				}
			}
		}
	case pyx.JsonObj:
		out = append(out, "Shape: JSON object, top_level_keys="+codemap.PrrThousands(int64(len(x)))+", lines="+codemap.PrrThousands(int64(len(in.lines))))
		var ks []string
		for i, kv := range x {
			if i >= 20 {
				break
			}
			ks = append(ks, kv.K+": "+bnTypeLabel(kv.V))
		}
		more := ""
		if len(x) > 20 {
			more = " (+" + codemap.PrrThousands(int64(len(x)-20)) + " more)"
		}
		out = append(out, "Top-level keys: "+strings.Join(ks, ", ")+more)
		for _, kv := range x {
			m, err := bnErrKeyMatch(kv.K)
			if err != nil {
				return "", 0, err
			}
			if m && pyx.TruthyAny(kv.V) {
				r, err := bnRepr(kv.K)
				if err != nil {
					return "", 0, err
				}
				out = append(out, "Field "+r+": "+bnClip(pyx.JsonDumps(kv.V, false, false), 600))
			}
		}
		if len(in.lines) > 3 {
			out = append(out, bnHeadTail(in.lines, 10, 6, 220, "", false, false)...)
		} else {
			out = append(out, "Head chars: "+pyx.RuneHead(in.content, 300))
			out = append(out, "Tail chars: "+pyx.RuneTail(in.content, 200))
		}
	default:
		out = append(out, "Shape: JSON "+bnTypeLabel(data)+", lines="+codemap.PrrThousands(int64(len(in.lines))))
		out = append(out, bnHeadTail(in.lines, 10, 6, 220, "", false, false)...)
	}
	return strings.Join(out, "\n"), 11, nil
}

// bnPyLen is len(v) for a JSON value (TypeError for numbers and bools).
func bnPyLen(v any) (int, error) {
	switch x := v.(type) {
	case []any:
		return len(x), nil
	case string:
		return pyx.RuneLen(x), nil
	case pyx.JsonObj:
		return len(x), nil
	}
	return 0, errBNExc
}

func bnPreviewMinified(in *bnInput) (string, int, error) {
	name := in.lname
	maxLen := 0
	for _, ln := range in.lines {
		maxLen = max(maxLen, pyx.RuneLen(ln))
	}
	var out []string
	if strings.HasSuffix(name, ".map") {
		done, err := func() (bool, error) {
			data, err := bnLoads(in.content)
			if err != nil {
				return false, err
			}
			d, isDict := data.(pyx.JsonObj)
			if !isDict {
				return false, nil
			}
			or := func(k string) any {
				v, _ := pyx.JsonObjGet(d, k)
				if !pyx.TruthyAny(v) {
					return []any{}
				}
				return v
			}
			sources, names := or("sources"), or("names")
			version, err := bnGet(d, "version", "?")
			if err != nil {
				return false, err
			}
			file, err := bnGet(d, "file", "?")
			if err != nil {
				return false, err
			}
			vs, err := bnStr(version)
			if err != nil {
				return false, err
			}
			fs, err := bnStr(file)
			if err != nil {
				return false, err
			}
			ns, err := bnPyLen(sources)
			if err != nil {
				return false, err
			}
			nn, err := bnPyLen(names)
			if err != nil {
				return false, err
			}
			out = append(out, "Shape: SourceMap v"+vs+", file="+fs+", sources="+codemap.PrrThousands(int64(ns))+", names="+codemap.PrrThousands(int64(nn)))
			if pyx.TruthyAny(sources) {
				var items []any
				switch x := sources.(type) {
				case []any:
					items = x
				case string:
					items, _ = bnIter(x)
				default:
					return false, errBNExc // a dict cannot be sliced
				}
				if len(items) > 15 {
					items = items[:15]
				}
				strs := make([]string, len(items))
				for i, it := range items {
					s, err := bnStr(it)
					if err != nil {
						return false, err
					}
					strs[i] = s
				}
				more := ""
				if ns > 15 {
					more = " (+" + codemap.PrrThousands(int64(ns-15)) + " more)"
				}
				out = append(out, "Sources in "+redact.RdShownPlace(in.filePath)+": "+strings.Join(strs, ", ")+more)
			}
			return true, nil
		}()
		if err == errBNUnsure {
			return "", 0, err
		}
		if err == nil && done {
			return strings.Join(out, "\n"), 1, nil
		}
	}
	kind := "minified JS/bundle"
	extra := ""
	if strings.HasSuffix(name, ".css") {
		kind = "minified CSS"
		extra = ", css_blocks~=" + codemap.PrrThousands(int64(strings.Count(in.content, "{")))
	}
	out = append(out, "Shape: "+kind+", lines="+codemap.PrrThousands(int64(len(in.lines)))+", max_line_chars="+codemap.PrrThousands(int64(maxLen))+extra)
	head, err := bnRepr(pyx.RuneHead(in.content, 300))
	if err != nil {
		return "", 0, err
	}
	out = append(out, "Head (first 300 chars): "+head)
	if n := pyx.RuneLen(in.content); n > 500 {
		tail, err := bnRepr(pyx.RuneTail(in.content, 200))
		if err != nil {
			return "", 0, err
		}
		out = append(out, "... ("+codemap.PrrThousands(int64(n-500))+" chars omitted in line 1, middle) ...")
		out = append(out, "Tail (last 200 chars): "+tail)
	}
	return strings.Join(out, "\n"), 1, nil
}

// bnPyInt is int(v) for a JSON value.
func bnPyInt(v any) (int64, error) {
	switch x := v.(type) {
	case bool:
		if x {
			return 1, nil
		}
		return 0, nil
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(pyx.IntRepr(x), 10, 64)
			if err != nil {
				return 0, errBNUnsure
			}
			return n, nil
		}
		f := pyx.FloatOf(x)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, errBNExc
		}
		if math.Abs(f) >= 9e18 {
			return 0, errBNUnsure
		}
		return int64(f), nil
	case float64:
		return 0, errBNExc // NaN / Infinity
	case string:
		n, valid, sure := pyx.IntStr(x)
		if !sure {
			return 0, errBNUnsure
		}
		if !valid {
			return 0, errBNExc
		}
		return n, nil
	}
	return 0, errBNExc
}

func bnPreviewHAR(in *bnInput) ([]string, error) {
	data, err := bnLoads(in.content)
	if err != nil {
		return nil, err
	}
	logV, err := bnGet(data, "log", nil)
	if err != nil {
		return nil, err
	}
	entriesV, err := bnGet(bnOrDict(logV), "entries", nil)
	if err != nil {
		return nil, err
	}
	if !pyx.TruthyAny(entriesV) {
		entriesV = []any{}
	}
	entries, err := bnIter(entriesV)
	if err != nil {
		return nil, err
	}
	statuses := map[int64]int{}
	var errs []string
	for _, e := range entries {
		resp, err := bnGet(e, "response", nil)
		if err != nil {
			return nil, err
		}
		stV, err := bnGet(bnOrDict(resp), "status", nil)
		if err != nil {
			return nil, err
		}
		var st int64
		if pyx.TruthyAny(stV) {
			if st, err = bnPyInt(stV); err != nil {
				return nil, err
			}
		}
		statuses[st]++
		if st >= 400 {
			req, err := bnGet(e, "request", nil)
			if err != nil {
				return nil, err
			}
			url, err := bnGet(bnOrDict(req), "url", "")
			if err != nil {
				return nil, err
			}
			us, err := bnStr(url)
			if err != nil {
				return nil, err
			}
			errs = append(errs, "  HTTP "+strconv.FormatInt(st, 10)+": "+bnClip(us, 160))
		}
	}
	keys := make([]int64, 0, len(statuses))
	for k := range statuses {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = strconv.FormatInt(k, 10) + "=" + strconv.Itoa(statuses[k])
	}
	out := []string{"Shape: HAR archive, entries=" + codemap.PrrThousands(int64(len(entries))) + ", statuses=(" + strings.Join(parts, ", ") + ")"}
	if len(errs) > 0 {
		out = append(out, "HTTP 4xx/5xx entries ("+strconv.Itoa(len(errs))+"):")
		if len(errs) > 30 {
			errs = errs[:30]
		}
		out = append(out, errs...)
	}
	return out, nil
}

// bnPreviewSARIF appends to *out as Python does (a failure keeps what was appended).
func bnPreviewSARIF(in *bnInput, out *[]string) error {
	data, err := bnLoads(in.content)
	if err != nil {
		return err
	}
	runsV, err := bnGet(data, "runs", nil)
	if err != nil {
		return err
	}
	if !pyx.TruthyAny(runsV) {
		runsV = []any{}
	}
	runs, err := bnIter(runsV)
	if err != nil {
		return err
	}
	var results []any
	for _, run := range runs {
		rv, err := bnGet(run, "results", nil)
		if err != nil {
			return err
		}
		if !pyx.TruthyAny(rv) {
			rv = []any{}
		}
		items, err := bnIter(rv)
		if err != nil {
			return err
		}
		results = append(results, items...)
	}
	levels := newBNCounter()
	for _, r := range results {
		lv, err := bnGet(r, "level", "warning")
		if err != nil {
			return err
		}
		s, err := bnStr(lv)
		if err != nil {
			return err
		}
		levels.add(s)
	}
	var lp []string
	for _, k := range levels.keys {
		r, err := bnRepr(k)
		if err != nil {
			return err
		}
		lp = append(lp, r+": "+strconv.FormatInt(levels.counts[k], 10))
	}
	*out = append(*out, "Shape: SARIF report, runs="+strconv.Itoa(len(runs))+", results="+codemap.PrrThousands(int64(len(results)))+
		", levels={"+strings.Join(lp, ", ")+"}")
	for _, r := range results {
		lv, _ := bnGet(r, "level", "warning")
		ls, _ := bnStr(lv)
		lvl := bnLower(ls)
		if lvl != "error" && lvl != "warning" {
			continue
		}
		ruleV, err := bnGet(r, "ruleId", "?")
		if err != nil {
			return err
		}
		rule, err := bnStr(ruleV)
		if err != nil {
			return err
		}
		msgV, err := bnGet(r, "message", nil)
		if err != nil {
			return err
		}
		textV, err := bnGet(bnOrDict(msgV), "text", nil)
		if err != nil {
			return err
		}
		if !pyx.TruthyAny(textV) {
			textV = ""
		}
		text, isStr := textV.(string)
		if !isStr {
			return errBNExc // .strip() of a non-str
		}
		msg := pyx.StripSpace(text)
		loc := ""
		locsV, err := bnGet(r, "locations", nil)
		if err != nil {
			return err
		}
		if pyx.TruthyAny(locsV) {
			var first any
			switch x := locsV.(type) {
			case []any:
				first = x[0]
			case string:
				first = string([]rune(x)[0])
			default:
				return errBNExc // KeyError / TypeError
			}
			plV, err := bnGet(first, "physicalLocation", nil)
			if err != nil {
				return err
			}
			pl := bnOrDict(plV)
			alV, err := bnGet(pl, "artifactLocation", nil)
			if err != nil {
				return err
			}
			uri, err := bnGet(bnOrDict(alV), "uri", "")
			if err != nil {
				return err
			}
			rgV, err := bnGet(pl, "region", nil)
			if err != nil {
				return err
			}
			line, err := bnGet(bnOrDict(rgV), "startLine", "")
			if err != nil {
				return err
			}
			if pyx.TruthyAny(uri) {
				us, err := bnStr(uri)
				if err != nil {
					return err
				}
				if pyx.TruthyAny(line) {
					ls, err := bnStr(line)
					if err != nil {
						return err
					}
					loc = " (" + us + ":" + ls + ")"
				} else {
					loc = " (" + us + ")"
				}
			}
		}
		*out = append(*out, "  ["+strings.ToUpper(lvl)+"] "+rule+loc+": "+bnClip(msg, 180))
	}
	return nil
}

func bnPreviewGenerated(in *bnInput) (string, int, error) {
	name := in.lname
	ext := ""
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		ext = name[i:]
	}
	var out []string
	switch ext {
	case ".snap":
		var exports []string
		for _, ln := range in.lines {
			if m := pyx.ReMatch(bnRegex().snapExport, ln); m != nil {
				g, _ := codesum.SmGroupN(m, 1)
				exports = append(exports, g)
			}
		}
		out = append(out, "Shape: snapshot file, lines="+codemap.PrrThousands(int64(len(in.lines)))+", snapshots="+codemap.PrrThousands(int64(len(exports))))
		if len(exports) > 0 {
			sample, more := exports, ""
			if len(sample) > 12 {
				sample = sample[:12]
				more = " (+" + codemap.PrrThousands(int64(len(exports)-12)) + " more)"
			}
			out = append(out, "Snapshots: "+strings.Join(sample, ", ")+more)
		}
	case ".har":
		lines, err := bnPreviewHAR(in)
		if err == errBNUnsure {
			return "", 0, err
		}
		if err != nil {
			out = append(out, "Shape: HAR file, lines="+codemap.PrrThousands(int64(len(in.lines))))
		} else {
			out = append(out, lines...)
		}
	case ".sarif":
		if err := bnPreviewSARIF(in, &out); err != nil {
			if err == errBNUnsure {
				return "", 0, err
			}
			out = append(out, "Shape: SARIF file, lines="+codemap.PrrThousands(int64(len(in.lines))))
		}
	default:
		out = append(out, "Shape: generated file ("+in.shownLName+"), lines="+codemap.PrrThousands(int64(len(in.lines))))
	}
	out = append(out, bnHeadTail(in.lines, 8, 6, 220, in.shownName, false, false)...)
	return strings.Join(out, "\n"), 9, nil
}

// ---- build_big_noncode_preview -------------------------------------------------------

// bnBuildPreview is build_big_noncode_preview(file_path, content, kind=kind,
// archive_key=key, max_chars=maxChars): nil when the preview is declined.
func bnBuildPreview(filePath, content, kind, key string, maxChars int) (*checkpoint.BnResult, error) {
	rawBytes := len(content)
	if rawBytes < bnMinBytes || rawBytes > bnMaxBytes {
		return nil, nil
	}
	if kind == "json_data" && rawBytes < bnJSONMinBytes {
		return nil, nil
	}
	lines := pyx.SplitLines(content)
	if kind != "minified" && kind != "json_data" && len(lines) < bnMinLines {
		return nil, nil
	}
	if pyx.HookTextUnsure(content) {
		codemap.PrrHandOff(bnHandOffUnicode)
		return nil, errBNUnsure
	}
	if bnRegex() == nil || posttool.PtVisRegex() == nil || posttool.PtEmitGateRegex() == nil {
		codemap.PrrHandOff("big_noncode_regex")
		return nil, errBNUnsure
	}
	// The builder is handed the real file_path: its kind checks read the real
	// name, and only the text it emits is redacted (upstream 4263a8eb).
	bname := codesum.PrrBaseName(filePath)
	name := redact.RdSafePath(bname)
	lname, shownLName := bnLower(bname), bnLower(name)
	in := &bnInput{content: content, filePath: filePath, name: bname, lname: lname, shownName: name, shownLName: shownLName, lines: lines}
	var body string
	var next int
	var err error
	switch kind {
	case "lockfile":
		body, next, err = bnPreviewLockfile(in)
	case "log":
		body, next, err = bnPreviewLog(in)
	case "csv":
		body, next, err = bnPreviewCSV(in)
	case "jsonl":
		body, next, err = bnPreviewJSONL(in)
	case "json_data":
		body, next, err = bnPreviewJSONData(in)
	case "minified":
		body, next, err = bnPreviewMinified(in)
	case "generated":
		body, next, err = bnPreviewGenerated(in)
	default:
		return nil, nil
	}
	if err != nil {
		if err == errBNUnsure {
			codemap.PrrHandOff("big_noncode_builder")
			return nil, err
		}
		return nil, nil // an uncaught builder exception: try_big_noncode_read returns False
	}
	orig := pyx.PtEstimateTokens(content)
	if orig <= 0 {
		return nil, nil
	}
	sizeKB := strconv.FormatFloat(float64(rawBytes)/1024.0, 'f', 1, 64)
	header := "[Token Optimizer] Structured preview of " + name + " (" + sizeKB + " KB, " + codemap.PrrThousands(int64(len(lines))) +
		" lines, ~" + codemap.PrrThousands(orig) + " tokens, kind=" + kind + ")."
	hint := redact.RdReadHint(filePath, next)
	preview := header + "\n" + body + "\n\n" + hint
	if missing := posttool.PtFindMissingCritical(posttool.PtVisRegex(), content, preview, false, false); len(missing) > 0 {
		crit := make([]string, len(missing))
		for i, m := range missing {
			crit[i] = "  L" + strconv.Itoa(m.N) + ": " + m.Line
		}
		preview = header + "\n" + body + "\nPreserved critical lines (" + strconv.Itoa(len(missing)) + "):\n" +
			strings.Join(crit, "\n") + "\n\n" + hint
	}
	expand, ok := posttool.PtExpandCommand(key)
	if !ok {
		codemap.PrrHandOff("big_noncode_expand")
		return nil, errBNUnsure
	}
	preview = posttool.PtBuildArchivePointer(preview, pyx.RuneLen(content), expand)
	if pyx.RuneLen(preview) > maxChars {
		return nil, nil
	}
	if pyx.HookTextUnsure(preview) {
		codemap.PrrHandOff(bnHandOffUnicode)
		return nil, errBNUnsure
	}
	if preview == content {
		return nil, nil
	}
	if ok, _ := posttool.PtClassifyOutput(posttool.PtEmitGateRegex(), content, preview, bnFeature, "Read", "", nil, true); !ok {
		return nil, nil
	}
	reason := name + " is a large non-code " + kind + " (" + sizeKB + " KB, ~" + codemap.PrrThousands(orig) + " tokens); " +
		"served structured preview. Call Read with offset/limit, use expand, or re-Read for full file."
	previewTokens := pyx.PtEstimateTokens(reason) + pyx.PtEstimateTokens(preview)
	if 1.0-float64(previewTokens)/float64(orig) < bnMinSavings {
		return nil, nil
	}
	return &checkpoint.BnResult{Reason: reason, Context: preview, OrigTokens: orig, PreviewTokens: previewTokens}, nil
}

// ---- the plan and the run ---------------------------------------------------------------

// prrWasFileEdited is SessionStore.was_file_edited(path) on the store as the
// plan sees it (a missing store has no edits).
func prrWasFileEdited(snap, sid, filePath string) (bool, bool) {
	db, exists := platform.SqlConnectRO(store.NewPtStore(snap, sid).DbPath, 50*time.Millisecond)
	if !exists {
		return false, true
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT value FROM session_meta WHERE key = ?", "checkpoint_edit:"+prrHexSHA(filePath))
	if err != nil {
		if prrNoTable(err) {
			return false, true
		}
		return false, false
	}
	return row != nil && row[0] == any("1"), true
}

// prrPlanBig plans try_big_noncode_read for a whole first read whose mode
// and size passed the caller's gates. false = hand off.
func prrPlanBig(job *checkpoint.PrrJob, e *checkpoint.PrrEntry, mode string, saveCtx bool, filePath string, offset, limit, size int64,
	cachedContent, deltaContent *string) bool {
	kind, ok := bnClassify(filePath)
	if !ok {
		codemap.PrrHandOff(bnHandOffUnicode)
		return false
	}
	if kind == "" || (kind == "json_data" && size < bnJSONMinBytes) {
		return true
	}
	// A reset planned in this call keeps the checkpoint_edit rows, so reading the
	// store before it gives was_file_edited's answer.
	edited, ok := prrWasFileEdited(job.Snap, job.Sid, filePath)
	if !ok {
		codemap.PrrHandOff("big_noncode_store")
		return false
	}
	if edited {
		return true
	}
	// cached_content if cached_content is not None else read_text(errors="replace")
	var content string
	switch {
	case cachedContent != nil && *cachedContent != "":
		content = *cachedContent
	case deltaContent != nil:
		content = *deltaContent
	default:
		fc, _, ok := posttool.PtTextRead(filePath)
		if !ok {
			codemap.PrrHandOff("big_noncode_read")
			return false
		}
		content = fc
	}
	if !prrNeedRedaction(job) || !quality.PtCompressionLogSure() {
		codemap.PrrHandOff("big_noncode_redact")
		return false
	}
	safe, ok1 := redact.RedactCredentials(content, false)
	safePath, ok2 := redact.RedactCredentials(filePath, false)
	if !ok1 || !ok2 {
		codemap.PrrHandOff("big_noncode_redact")
		return false
	}
	key := prrHexSHA(job.Sid + "|" + filePath + "|" + strconv.FormatInt(e.MtimeNS, 10))[:16]
	maxChars := bnMaxPreview
	if saveCtx {
		maxChars = bnStrictPreview
	}
	res, err := bnBuildPreview(filePath, content, kind, key, maxChars)
	if err != nil {
		return false
	}
	name := redact.RdSafePath(codesum.PrrBaseName(filePath)) // the savings detail and the compression row
	b := &checkpoint.PrrBig{Kind: kind, Key: key, SafeContent: safe, SafePath: safePath, Name: name, OrigChars: pyx.RuneLen(content), Size: size, Res: res}
	if res != nil {
		net := max(0, res.OrigTokens-res.PreviewTokens)
		sv, ok := codemap.PrrPlanSavings(bnFeature, net, job.Sid, name+":"+kind+":archive="+key)
		if !ok {
			return false
		}
		b.Savings = sv
		b.Decision = quality.JsonObjSet(prrDecisionExtra(mode, kind, true, bnReplType, offset, limit, bnReplType, res.OrigTokens,
			res.PreviewTokens, net, key, 1, saveCtx, nil), "actual_substitution", true)
		b.StdoutJSON = prrDenyJSON(res.Reason, res.Context)
	}
	job.Big = b
	return true
}

// prrArchiveRead is archive_result.archive_original(content, sid, key, "Read",
// file_path=..., language=...) followed by archive_entry_exists; safe is the
// redacted content, origChars len(content).
func prrArchiveRead(snap, sid, key, safe string, origChars int, safePath, language string) bool {
	dir := filepath.Join(snap, "tool-archive", sid)
	if st, err := os.Lstat(dir); err == nil && (st.Mode()&os.ModeSymlink != 0 || !st.IsDir()) {
		return false
	}
	if store.MkdirLeafMode(dir, 0o700) != nil || os.Chmod(dir, 0o700) != nil {
		return false
	}
	lock := posttool.PtArchiveSessionLease(filepath.Join(snap, "tool-archive"), sid, 0.075, false)
	if !lock.Acquire() {
		return false
	}
	meta := pyx.JsonObj{{K: "tool_name", V: "Read"}, {K: "tool_use_id", V: key}, {K: "args_hash", V: nil}, {K: "file_path", V: safePath}, {K: "language", V: language},
		{K: "chars", V: pyx.RuneLen(safe)}, {K: "original_chars", V: origChars}, {K: "tokens_est", V: int64(float64(pyx.RuneLen(safe)) / posttool.PtCodeCharsPerTok)},
		{K: "truncated", V: false}, {K: "timestamp", V: redact.RdPyISOUTC(time.Now())}, {K: "archived_from", V: "compress_with_preservation"}}
	written := func() bool {
		defer lock.Release()
		marker := filepath.Join(dir, ".active")
		if err := posttool.PtTouch(marker); err == nil {
			_ = os.Chmod(marker, 0o600)
		}
		entry := filepath.Join(dir, key+".json")
		if posttool.PtUnsafeEntry(entry) {
			return false
		}
		if platform.WriteStringAtomic(entry, pyx.JsonDumps(append(append(pyx.JsonObj(nil), meta...), pyx.JsonKV{K: "response", V: safe}), true, false), 0o600) != nil {
			return false
		}
		_ = os.Chmod(entry, 0o600)
		manifest := filepath.Join(dir, "manifest.jsonl")
		if posttool.PtUnsafeEntry(manifest) {
			return false
		}
		f, err := os.OpenFile(manifest, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
		if err != nil {
			return false
		}
		_, werr := f.WriteString(pyx.JsonDumps(meta, true, false) + posttool.PtTextNewline())
		if cerr := f.Close(); werr != nil || cerr != nil {
			return false
		}
		_ = os.Chmod(manifest, 0o600)
		return true
	}()
	if !written {
		return false
	}
	st, err := os.Lstat(filepath.Join(dir, key+".json"))
	return err == nil && st.Mode().IsRegular()
}

// run archives the original and, when the preview is planned, serves it in
// Python's order. true = the read was answered (the caller stops).
func run(b *checkpoint.PrrBig, j *checkpoint.PrrJob, db *platform.SqlDB, stdout io.Writer) bool {
	if !prrArchiveRead(j.Snap, j.Sid, b.Key, b.SafeContent, b.OrigChars, b.SafePath, b.Kind) || b.Res == nil {
		return false
	}
	e := *j.Entry
	e.Ranges = [][2]int64{{-1, -1}}
	e.ReplType = bnReplType
	e.TokensEst = b.Res.OrigTokens
	prrUpsertEntry(db, j.FilePath, &e, j.Epoch)
	prrLogDecision(j.Snap, "block", j.FilePath, bnReplType, j.SessionID, b.Decision)
	codemap.Write(b.Savings, j.Snap)
	posttool.PtLogCompressionEvent(j.Snap, checkpoint.PtCompressionEvent{Feature: bnFeature, SessionID: j.Sid, CommandPattern: "Read:" + b.Kind + ":" + b.Name,
		Tier: "measured", Verified: true, QualityPreserved: true,
		Detail:         "kind=" + b.Kind + " size_bytes=" + strconv.FormatInt(b.Size, 10) + " archive=" + b.Key,
		OriginalTokens: b.Res.OrigTokens, CompressedTokens: b.Res.PreviewTokens})
	_, _ = io.WriteString(stdout, b.StdoutJSON+"\n")
	return true
}
