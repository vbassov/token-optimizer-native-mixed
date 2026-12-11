package codesum

// sm_common.go: structure_map.py's shared pieces (the result record, the
// fallback digest result, the size caps, the list helpers and the confidence
// scoring helpers) used by the Python outline (sm_python.go) and the JS/TS
// outline (sm_js.go).

import (
	"sort"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"
)

// smMaxReplacementChars is MAX_REPLACEMENT_CHARS.
var smMaxReplacementChars = map[string]int{"signatures": 800, "top_level": 1200, "skeleton": 2400, "digest": 900}

const (
	smMaxSignatureItems            = 12
	smMaxTopLevelImports           = 10
	smMaxTopLevelSymbols           = 12
	smMaxSkeletonClasses           = 4
	smMaxSkeletonMethodsPerClass   = 4
	smMaxSkeletonTopLevelFunctions = 8
	smMaxSkeletonTopLevelImports   = 8
	smMaxSkeletonTopLevelAssigns   = 8
	smMaxDecorators                = 2
	smMaxBases                     = 3
	smMaxDocstringChars            = 120

	smMaxJSImports          = 3
	smMaxJSSignatureItems   = 6
	smMaxJSTopLevelSymbols  = 8
	smMaxJSSkeletonFuncs    = 5
	smMaxJSSkeletonSymbols  = 4
	smMinTokensForStructure = prrMinTokensForStructure
)

// smResult is StructureMapResult.
type smResult struct {
	filePath      string
	language      string
	replType      string
	text          string
	tokens        int64
	confidence    float64
	fingerprint   string
	eligible      bool
	reason        string
	generatedLike bool
	parseOK       bool
	lineCount     int
	fileTokens    int64
	fileSize      int64
}

// summary is the part of the result the Read hook logs.
func (r *smResult) summary() *PrrSummary {
	return &PrrSummary{
		ReplacementType: r.replType,
		Text:            r.text,
		Tokens:          r.tokens,
		FileTokens:      r.fileTokens,
		Fingerprint:     r.fingerprint,
		Confidence:      r.confidence,
		Eligible:        r.eligible,
		Reason:          r.reason,
	}
}

// smFnSum is _FunctionSummary.
type smFnSum struct {
	Name      string
	Signature string
	Lineno    int
	decos     []string
	isAsync   bool
}

// smClassSum is _ClassSummary.
type smClassSum struct {
	Name      string
	Signature string
	Lineno    int
	decos     []string
	Methods   []smFnSum
}

// smSymSum is _JsTsSymbolSummary.
type smSymSum struct {
	Kind      string
	Name      string
	Signature string
	Lineno    int
	exported  bool
}

// smLineCount is source.count("\n") + (1 if source else 0).
func smLineCount(source string) int {
	n := strings.Count(source, "\n")
	if source != "" {
		n++
	}
	return n
}

// SmLanguage is detect_structure_language for the suffixes this port knows.
func SmLanguage(path string) string {
	suffix, ok := PrrSuffix(path)
	if !ok {
		return "unknown"
	}
	switch suffix {
	case ".py":
		return "python"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript"
	case ".md":
		return "markdown"
	case ".json":
		return "json"
	case ".yaml", ".yml":
		return "yaml"
	case ".toml":
		return "toml"
	}
	return "unknown"
}

// smFallback is _build_fallback_result.
func smFallback(path, language, source, reason string, confidence float64, parseOK, generated bool, fileTokens, size int64) *smResult {
	fb := prrFallback(path, source, reason, confidence, size)
	return &smResult{
		filePath: path, language: language, replType: "digest", text: fb.Text, tokens: fb.Tokens,
		confidence: fb.Confidence, fingerprint: fb.Fingerprint, eligible: false, reason: reason,
		generatedLike: generated, parseOK: parseOK, lineCount: smLineCount(source), fileTokens: fileTokens, fileSize: size,
	}
}

// smShorten is _shorten_list.
func smShorten[T any](items []T, limit int) []T {
	if len(items) <= limit {
		return items
	}
	return items[:limit]
}

// smRankSort is _rank_sort: a stable sort by descending centrality, ties by
// source line; no ranking leaves the order alone.
func smRankSort[T any](items []T, ranking map[string]float64, key func(T) (string, int)) []T {
	out := append([]T(nil), items...)
	if len(ranking) == 0 {
		return out
	}
	sort.SliceStable(out, func(i, j int) bool {
		ni, li := key(out[i])
		nj, lj := key(out[j])
		ri, rj := -ranking[ni], -ranking[nj]
		if ri != rj {
			return ri < rj
		}
		return li < lj
	})
	return out
}

// smStripSignaturePrefix is _strip_signature_prefix.
func smStripSignaturePrefix(sig string) string {
	if strings.HasPrefix(sig, "async def ") {
		return "async " + sig[len("async def "):]
	}
	if strings.HasPrefix(sig, "def ") {
		return sig[len("def "):]
	}
	return sig
}

// smDigestLines is _render_digest_lines.
func smDigestLines(path string, lineCount int) []string {
	name := PrrBaseName(path)
	if name == "" {
		name = path
	}
	return []string{"digest fallback for " + redact.RdSafePath(name), "lines: " + strconv.Itoa(lineCount)}
}

// smShrinkOrder is the preference order of _shrink_or_fallback.
func smShrinkOrder(preferred string) []string {
	switch preferred {
	case "skeleton":
		return []string{"skeleton", "top_level", "signatures", "digest"}
	case "top_level":
		return []string{"top_level", "signatures", "digest"}
	case "signatures":
		return []string{"signatures", "top_level", "digest"}
	}
	return []string{"digest"}
}
