package main

// cm_reread.go: codemap_reread.py: the outline served for an unchanged full
// re-read that the structure-map path declined. Any failure returns nothing, so
// the Read proceeds as if there were no code map (Python fails open the same way).

import (
	"os"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codesum"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	cmMinFileTokens   = 1500
	cmMaxOutlineRatio = 0.33
	cmServedType      = "codemap_outline"
)

func cmDeclinedReason(r string) bool {
	switch r {
	case "structure_over_cap", "low_confidence", "fallback_digest", "low_signal_structure", "hook_context_cap", "generated_like":
		return true
	}
	return false
}

// cmSpan is codemap_reread._span / codemap._span (the same text for both).
func cmSpan(line, end int64) string {
	if end != 0 && end > line {
		return strconv.FormatInt(line, 10) + "-" + strconv.FormatInt(end, 10)
	}
	return strconv.FormatInt(line, 10)
}

// cmBuildOutline is build_outline(file_path, max_chars); "" is None.
func cmBuildOutline(filePath string, maxChars int) (out string) {
	defer func() {
		if r := recover(); r != nil {
			codesum.SmNoteUnmatched(filePath, "outline_panic")
			out = ""
		}
	}()
	p := platform.ResolveLoose(filePath)
	root, err := cmFindProjectRoot(p)
	if err != nil {
		return ""
	}
	idx, err := cmOpen(root, "")
	if err != nil {
		return ""
	}
	defer idx.close()
	if ok, err := idx.refreshFile(p); err != nil || !ok {
		return ""
	}
	rel, ok := cmRel(idx.root, p)
	if !ok {
		return ""
	}
	row, err := idx.fileRow(rel)
	if err != nil || row == nil || cmInt(row[6]) == 0 {
		return ""
	}
	all, err := idx.outline(rel)
	if err != nil {
		return ""
	}
	var rows []cmOutlineRow
	for _, r := range all {
		if r.kind != "variable" {
			rows = append(rows, r)
		}
	}
	var full []string
	size := 0
	for _, r := range rows {
		s := strings.Repeat("  ", strings.Count(r.qual, ".")) + cmSpan(r.line, r.end) + "  " + r.sig
		full = append(full, s)
		size += pyx.RuneLen(s) + 1
	}
	if size <= maxChars {
		return strings.Join(full, "\n")
	}
	// Compact form: top-level definitions with signatures, methods by name@line.
	methods := map[string][]string{}
	for _, r := range rows {
		if r.kind == "method" && strings.Contains(r.qual, ".") {
			owner := r.qual[:strings.LastIndex(r.qual, ".")]
			methods[owner] = append(methods[owner], r.name+"@"+strconv.FormatInt(r.line, 10))
		}
	}
	var compact []string
	for _, r := range rows {
		if strings.Contains(r.qual, ".") {
			continue
		}
		text := cmSpan(r.line, r.end) + "  " + r.sig
		if ms, has := methods[r.qual]; has {
			text += "  [" + strconv.Itoa(len(ms)) + " methods: " + strings.Join(ms[:min(6, len(ms))], ", ")
			if len(ms) > 6 {
				text += ", ..."
			}
			text += "]"
		}
		compact = append(compact, text)
	}
	var kept []string
	size = 0
	for _, text := range compact {
		n := pyx.RuneLen(text)
		if size+n+1 > maxChars {
			if n > 120 && size+125 <= maxChars {
				kept = append(kept, codesum.PrrRuneHead(text, 110)+" ...]")
			}
			kept = append(kept, "  ...")
			break
		}
		kept = append(kept, text)
		size += n + 1
	}
	return strings.Join(kept, "\n")
}

// cmServed is what try_outline returns to deny with.
type cmServed struct {
	reason, context string
	outlineTokens   int64
}

// cmTryOutline is try_outline(...). On success the entry is marked so the next
// Read of this file version gets the full file.
func cmTryOutline(filePath string, e *prrEntry, offset, limit, tokensEst int64, reasonCode, mode string, st os.FileInfo, maxContextChars int) *cmServed {
	if mode != "soft_block" || offset != 0 || limit != 0 {
		return nil
	}
	if !cmDeclinedReason(reasonCode) || tokensEst < cmMinFileTokens {
		return nil
	}
	name := codesum.PrrBaseName(filePath)
	suffix, _ := codesum.PrrSuffix(name)
	suffix = strings.ToLower(suffix)
	seen := false
	for _, r := range e.ranges {
		if r[0] == 0 && r[1] == 0 {
			seen = true
		}
	}
	if !(suffix == ".py" || isJSSuffix(suffix)) || !seen {
		return nil
	}
	marker := "codemap:" + strconv.FormatInt(st.ModTime().UnixNano(), 10)
	if e.fingerprint == marker {
		return nil // outline already served for this version: give the full file
	}
	if !cmRereadOutlineEnabled() {
		return nil
	}
	name = redact.RdSafePath(name) // shown: redacted (the suffix test above used the raw name)
	header := "[Token Optimizer] " + name + " is unchanged since your full Read earlier in this session " +
		"(no compaction since), so its outline is shown instead of a second full copy. " +
		"Read with offset/limit for exact lines, Edit it directly, or Read it again for the full file."
	body := cmBuildOutline(filePath, max(200, maxContextChars-pyx.RuneLen(header)-40))
	if body == "" {
		return nil
	}
	context := header + "\n" + body
	tokens := pyx.PtEstimateTokens(context)
	if float64(tokens) > float64(tokensEst)*cmMaxOutlineRatio || pyx.RuneLen(context) > maxContextChars {
		return nil
	}
	e.fingerprint, e.replType = marker, cmServedType
	return &cmServed{reason: name + " is unchanged and already in context; using its code map outline.", context: context, outlineTokens: tokens}
}
