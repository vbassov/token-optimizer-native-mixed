//go:build windows

package maint

// mt_attention_windows.go: `tokopt attention-score [FILE] [--json]` and
// `tokopt attention-optimize [FILE] [--dry-run] [--apply]` (cli.py branches of
// the same names; audit.py attention_score / attention_optimize with
// _parse_sections, _analyze_attention_sections, _find_critical_rules,
// _classify_zone, _score_attention; measure._CRITICAL_PATTERN,
// _LOW_ZONE_START/_END and dashboard._hint).
//
// The file is read with errors="replace" (invalid bytes become U+FFFD, and
// --apply writes them back as U+FFFD, as Python does). --apply keeps Python's
// file effects: a shutil.copy2 backup <file>.<YYYYmmdd-HHMMSS>.bak, then the
// reordered text written in text mode (CRLF on Windows) to a
// mkstemp(suffix=".tmp") file in the same directory and os.replace'd over the
// original. A failed backup hands off (nothing written).

import (
	"path/filepath"
	"sort"
	"strings"
	"time"

	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	mtLowZoneStart = 0.30
	mtLowZoneEnd   = 0.70
)

type mtSection struct {
	title   string
	content string
	chars   int64
	lines   []string

	posStart, posEnd float64
	zone             string
	rules            []string
	density          float64
	tokens           int64
}

// mtParseSections is _parse_sections(path) (nil for []).
func mtParseSections(path string) []*mtSection {
	text, err := mtReadText(path)
	if err != nil {
		return nil
	}
	rs := []rune(text)
	ms := mtFindAll(mtRe(`^(#{1,2})\s+(.+)`, pyx.ReM), text)
	if len(ms) == 0 {
		return []*mtSection{{title: MtPathName(path), content: text, chars: int64(len(rs)), lines: pyx.SplitLines(text)}}
	}
	var out []*mtSection
	if first := ms[0].Index; first > 0 {
		pre := string(rs[:first])
		if pyx.StripSpace(pre) != "" {
			out = append(out, &mtSection{title: "(preamble)", content: pre, chars: int64(first), lines: pyx.SplitLines(pre)})
		}
	}
	for i, m := range ms {
		end := len(rs)
		if i+1 < len(ms) {
			end = ms[i+1].Index
		}
		content := string(rs[m.Index:end])
		out = append(out, &mtSection{
			title:   pyx.StripSpace(m.GroupByNumber(2).String()),
			content: content,
			chars:   int64(end - m.Index),
			lines:   pyx.SplitLines(content),
		})
	}
	return out
}

// mtCriticalRules is _find_critical_rules(lines).
func mtCriticalRules(lines []string) []string {
	re := mtRe(`\b(NEVER|ALWAYS|MUST|NON-NEGOTIABLE|IMPORTANT|CRITICAL)\b`, pyx.ReI)
	var out []string
	for _, ln := range lines {
		if !mtSearch(re, ln) {
			continue
		}
		s := pyx.StripSpace(strings.TrimLeft(pyx.StripSpace(ln), "-*> "))
		if s != "" && pyx.RuneLen(s) > 5 {
			out = append(out, s)
		}
	}
	return out
}

// mtZone is _classify_zone(start, end).
func mtZone(start, end float64) string {
	mid := (start + end) / 2
	if mid < mtLowZoneStart || mid > mtLowZoneEnd {
		return "HIGH"
	}
	return "LOW"
}

// mtAttentionScore is _score_attention: zones and critical counts in order.
func mtAttentionScore(zones []string, counts []int64) int64 {
	var total, low int64
	for i, z := range zones {
		total += counts[i]
		if z == "LOW" {
			low += counts[i]
		}
	}
	if total == 0 {
		return 100
	}
	ratio := float64(low) / float64(total)
	return max(0, pyx.TruncInt(100-(ratio*100*0.8)))
}

// mtAnalyze is _analyze_attention_sections(sections): the total chars.
func mtAnalyze(sections []*mtSection) int64 {
	var total int64
	for _, s := range sections {
		total += s.chars
	}
	var cum int64
	for _, s := range sections {
		if total > 0 {
			s.posStart = float64(cum) / float64(total)
		}
		cum += s.chars
		if total > 0 {
			s.posEnd = float64(cum) / float64(total)
		}
		s.zone = mtZone(s.posStart, s.posEnd)
		s.rules = mtCriticalRules(s.lines)
		s.tokens = mtTokens(s.chars)
		var nonBlank int64
		for _, ln := range s.lines {
			if pyx.StripSpace(ln) != "" {
				nonBlank++
			}
		}
		s.density = float64(len(s.rules)) / float64(max(nonBlank, 1))
	}
	return total
}

func mtPct(f float64) int64 { return pyx.TruncInt(f * 100) }

func mtPosStr(start, end float64) string {
	return MtItoa(mtPct(start)) + "-" + MtItoa(mtPct(end)) + "%"
}

// mtAttentionTarget is the file both commands read: str(Path(arg).expanduser()),
// CLAUDE_DIR/CLAUDE.md by default. ok=false: the "[Error]" was printed.
func mtAttentionTarget(e *platform.Env, args []string, line func(string)) ([]*mtSection, string, bool) {
	arg, has := mtFirstPositional(args)
	if !has {
		arg = filepath.Join(e.ClaudeDir, "CLAUDE.md")
	}
	fp := mtExpandUser(arg)
	if !settings.SsStructExists(fp) {
		line("[Error] File not found: " + fp)
		return nil, fp, false
	}
	sections := mtParseSections(fp)
	if len(sections) == 0 {
		line("[Error] No content found in: " + fp)
		return nil, fp, false
	}
	return sections, fp, true
}

func mtSectionCounts(sections []*mtSection) ([]string, []int64) {
	zones := make([]string, len(sections))
	counts := make([]int64, len(sections))
	for i, s := range sections {
		zones[i], counts[i] = s.zone, int64(len(s.rules))
	}
	return zones, counts
}

// ---- attention-score ------------------------------------------------------------------

func RunAttentionScore(args []string) int {
	asJSON := settings.ContainsStr(args, "--json")
	return cmdmisc.McRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		sections, fp, ok := mtAttentionTarget(e, args, line)
		if !ok {
			return 1
		}
		total := mtAnalyze(sections)
		score := mtAttentionScore(mtSectionCounts(sections))
		var lowCritical int64
		warnings := []any{}
		var warned []*mtSection
		for _, s := range sections {
			if s.zone == "LOW" {
				lowCritical += int64(len(s.rules))
				if len(s.rules) > 0 {
					warned = append(warned, s)
					warnings = append(warnings, pyx.JsonObj{
						{K: "section", V: s.title},
						{K: "position", V: mtPosStr(s.posStart, s.posEnd)},
						{K: "critical_count", V: int64(len(s.rules))},
						{K: "critical_rules", V: MtStrList(s.rules)},
					})
				}
			}
		}
		totalTokens := mtTokens(total)
		if asJSON {
			detail := []any{}
			for _, s := range sections {
				detail = append(detail, pyx.JsonObj{
					{K: "title", V: s.title},
					{K: "position", V: mtPosStr(s.posStart, s.posEnd)},
					{K: "zone", V: s.zone},
					{K: "critical_count", V: int64(len(s.rules))},
					{K: "tokens", V: s.tokens},
					{K: "critical_rules", V: MtStrList(s.rules)},
				})
			}
			line(quality.JsonDumpsIndent(pyx.JsonObj{
				{K: "file", V: fp},
				{K: "sections", V: int64(len(sections))},
				{K: "total_tokens", V: totalTokens},
				{K: "score", V: score},
				{K: "critical_in_low_zone", V: lowCritical},
				{K: "sections_detail", V: detail},
				{K: "warnings", V: warnings},
			}, true))
			return 0
		}
		display := strings.ReplaceAll(fp, mtHome(), "~")
		line("\n  Attention Score: " + MtPathName(fp))
		line("  " + strings.Repeat("=", 50))
		line("  File: " + display)
		line("  Sections: " + MtItoa(int64(len(sections))) + " | Tokens: ~" + MtComma(totalTokens))
		line("  Critical rules in LOW attention zone: " + MtItoa(lowCritical))
		line("")
		line("  Section Analysis:")
		line("    " + cmdmisc.McPadRight("Position", 10) + " " + cmdmisc.McPadRight("Zone", 6) + "  " + cmdmisc.McPadRight("Section", 32) + " " +
			cmdmisc.McPadRight("Critical", 10) + " " + MtPadL("Tokens", 6))
		line("    " + cmdmisc.McPadRight("--------", 10) + " " + cmdmisc.McPadRight("------", 6) + "  " +
			cmdmisc.McPadRight("----------------------------", 32) + " " + cmdmisc.McPadRight("--------", 10) + " " + MtPadL("------", 6))
		for _, s := range sections {
			flag := ""
			if s.zone == "LOW" && len(s.rules) > 0 {
				flag = "  !!!"
			}
			line("    " + cmdmisc.McPadRight(mtPosStr(s.posStart, s.posEnd), 10) + " " + cmdmisc.McPadRight(s.zone, 6) + "  " +
				cmdmisc.McPadRight(pyx.RuneHead(s.title, 30), 32) + " " + cmdmisc.McPadRight(MtItoa(int64(len(s.rules))), 10) +
				MtPadL(flag, 5) + " " + MtPadL(MtItoa(s.tokens), 6))
		}
		if len(warned) > 0 {
			line("")
			line("  ATTENTION WARNINGS:")
			for _, s := range warned {
				n := int64(len(s.rules))
				line("  - \"" + s.title + "\" has " + MtItoa(n) + " critical rule" + mtPlural(n) + " in LOW zone (" +
					mtPosStr(s.posStart, s.posEnd) + ")")
				for _, r := range s.rules[:min(5, len(s.rules))] {
					if pyx.RuneLen(r) > 80 {
						r = pyx.RuneHead(r, 80) + "..."
					}
					line("    -> " + r)
				}
				line("    -> Move to first 30% or last 30% of file")
			}
		}
		line("\n  Overall score: " + MtItoa(score) + "/100 (" + MtItoa(lowCritical) + " critical rule" +
			mtPlural(lowCritical) + " at risk)")
		line("")
		return 0
	})
}

// ---- attention-optimize ---------------------------------------------------------------

func RunAttentionOptimize(args []string) int {
	apply := settings.ContainsStr(args, "--apply")
	return cmdmisc.McRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		scored, fp, ok := mtAttentionTarget(e, args, line)
		if !ok {
			return 1
		}
		mtAnalyze(scored)
		before := mtAttentionScore(mtSectionCounts(scored))

		var preamble, rest []*mtSection
		for _, s := range scored {
			if s.title == "(preamble)" {
				preamble = append(preamble, s)
			} else {
				rest = append(rest, s)
			}
		}
		sort.SliceStable(rest, func(i, j int) bool { return rest[i].density > rest[j].density })
		reordered := append(append([]*mtSection(nil), preamble...), rest...) // n <= 2: zone1 only; else the cuts keep this order

		var newTotal float64
		for _, s := range reordered {
			newTotal += float64(s.tokens) * mtCharsPerToken
		}
		pos := func(x float64) float64 {
			if newTotal > 0 {
				return x / newTotal
			}
			return 0
		}
		zones := make([]string, len(reordered))
		counts := make([]int64, len(reordered))
		starts := make([]float64, len(reordered))
		ends := make([]float64, len(reordered))
		var cum float64
		for i, s := range reordered {
			starts[i] = pos(cum)
			cum += float64(s.tokens) * mtCharsPerToken
			ends[i] = pos(cum)
			zones[i], counts[i] = mtZone(starts[i], ends[i]), int64(len(s.rules))
		}
		after := mtAttentionScore(zones, counts)

		var moves []string
		for i, s := range reordered {
			old := 0
			for k, o := range scored {
				if o.title == s.title {
					old = k
					break
				}
			}
			o := scored[old]
			oldPct := mtPosStr(o.posStart, o.posEnd)
			if old == i {
				moves = append(moves, "KEEP: \""+s.title+"\" stays at "+oldPct)
				continue
			}
			reason := ""
			if n := int64(len(s.rules)); n > 0 && o.zone == "LOW" && mtZone(starts[i], ends[i]) == "HIGH" {
				reason = " <- has " + MtItoa(n) + " critical rule" + mtPlural(n)
			}
			moves = append(moves, "MOVE: \""+s.title+"\" ("+oldPct+" -> "+mtPosStr(starts[i], ends[i])+")"+reason)
		}
		display := strings.ReplaceAll(fp, mtHome(), "~")

		if !apply {
			hint := MtMeasureHint("  To apply: python3 measure.py attention-optimize " + display + " --apply")
			line("\n  Attention Optimizer (DRY RUN)")
			line("  " + strings.Repeat("=", 50))
			line("  File: " + display)
			line("")
			line("  Proposed reordering:")
			for _, m := range moves {
				line("    " + m)
			}
			line("")
			line("  Before: " + MtItoa(before) + "/100 attention score")
			line("  After:  " + MtItoa(after) + "/100 attention score (estimated)")
			line("")
			line(hint)
			line("")
			return 0
		}

		var content strings.Builder
		for _, s := range reordered {
			content.WriteString(s.content)
			if !strings.HasSuffix(content.String(), "\n") {
				content.WriteString("\n")
			}
		}
		backup := fp + "." + platform.MtEnvLocalNaive(e, time.Now()).Format("20060102-150405") + ".bak"
		// The first write: past it nothing hands off.
		mtBackup(fp, backup)
		tmp, err := mtTempCreate(MtPathParent(fp), ".tmp")
		if err == nil {
			if err = tmp.text(content.String()); err == nil {
				err = tmp.replace(fp)
			} else {
				tmp.discard()
			}
		}
		if err != nil {
			line("[Error] Could not write file: " + mtErrText(err))
			return 1
		}
		line("\n  Attention Optimizer (APPLIED)")
		line("  " + strings.Repeat("=", 50))
		line("  File: " + display)
		line("  Backup: " + backup)
		line("")
		line("  Reordering applied:")
		for _, m := range moves {
			line("    " + m)
		}
		line("")
		line("  Before: " + MtItoa(before) + "/100 attention score")
		line("  After:  " + MtItoa(after) + "/100 attention score")
		line("")
		return 0
	})
}
