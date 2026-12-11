//go:build windows

package cmdmisc

// uc_drift_windows.go: `tokopt drift [--json]`, audit.drift_check: today's
// startup overhead against the newest auto-snapshot.

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func RunDrift(args []string) int { return AvRun(args, ucDrift) }

func ucDrift(x *analytics.AvCtx, args []string) int {
	c := x.C
	asJSON := settings.ContainsStr(args, "--json")
	dir := filepath.Join(c.Snap, "auto-snapshots")
	type snap struct {
		path string
		mod  time.Time
	}
	var snaps []snap
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		name := strings.ToLower(e.Name()) // glob is case-insensitive on Windows
		if !strings.HasPrefix(name, "snap_") || !strings.HasSuffix(name, ".json") {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, e.Name()))
		if err != nil {
			pyx.PtQFail("snapshot stat")
		}
		snaps = append(snaps, snap{filepath.Join(dir, e.Name()), st.ModTime()})
	}
	if len(snaps) == 0 {
		if asJSON {
			c.Print(pyx.JsonDumps(pyx.JsonObj{{K: "error", V: "No snapshots found. Run 'quick' first to create a baseline."}}, true, false))
		} else {
			c.Print(settings.McHint(c, "\n  No snapshots found. Run 'python3 measure.py quick' first to create a baseline."))
		}
		return 0
	}
	sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].mod.Before(snaps[j].mod) })
	file := platform.PtQReadJSON(snaps[len(snaps)-1].path, false)
	if file.State == platform.JsonFileBadUTF8 {
		pyx.PtQFail("snapshot that does not decode")
	}
	if file.State != platform.JsonFileOK {
		c.Print("[Error] Could not read baseline snapshot.")
		return 0
	}
	base, isObj := file.V.(pyx.JsonObj)
	if !isObj {
		pyx.PtQFail("snapshot that is not an object")
	}

	comps := x.Components()
	totals := settings.SsStructTotals(comps)
	window, _ := quality.DetectContextWindow(c.Env)
	part := func(name, key string) int64 {
		d, _ := pyx.PtQGet(comps, name, nil).(pyx.JsonObj)
		return AvInt(d, key)
	}
	overhead := AvInt(totals, "estimated_total")
	skills, skillTok := part("skills", "count"), part("skills", "tokens")
	mcp, mcpTok := part("mcp_tools", "count"), part("mcp_tools", "tokens")
	var claudeMD int64
	for _, kv := range comps {
		if d, _ := kv.V.(pyx.JsonObj); strings.HasPrefix(kv.K, "claude_md") && pyx.PtQTruthy(pyx.PtQGet(d, "exists", nil)) {
			claudeMD += AvInt(d, "tokens")
		}
	}

	bOverhead, bSkills, bSkillTok := AvInt(base, "total_overhead"), AvInt(base, "skill_count"), AvInt(base, "skill_tokens")
	bMD, bMCP, bMCPTok := AvInt(base, "claude_md_tokens"), AvInt(base, "mcp_server_count"), AvInt(base, "mcp_tokens")
	delta := overhead - bOverhead
	pct := 0.0
	if bOverhead > 0 {
		pct = float64(delta) / float64(bOverhead) * 100
	}
	stamp, isStr := pyx.PtQGet(base, "timestamp", "").(string)
	if !isStr {
		pyx.PtQFail("snapshot timestamp that is not a string")
	}
	peak := window / 2
	peakDelta := max(0, peak-overhead) - max(0, peak-bOverhead)

	if asJSON {
		var jsonPct any = int64(0) // round(0, 1) of the int stays an int
		if bOverhead > 0 {
			jsonPct = pyx.RoundN(pyx.Fl(pct), 1).Value()
		}
		part := func(before, after, tokens int64) pyx.JsonObj {
			return pyx.JsonObj{{K: "before", V: before}, {K: "after", V: after}, {K: "delta_tokens", V: tokens}}
		}
		c.Print(quality.JsonDumpsIndent(pyx.JsonObj{
			{K: "baseline_date", V: stamp}, {K: "baseline_overhead", V: bOverhead}, {K: "current_overhead", V: overhead},
			{K: "delta_tokens", V: delta}, {K: "delta_pct", V: jsonPct},
			{K: "skills", V: part(bSkills, skills, skillTok-bSkillTok)},
			{K: "claude_md", V: part(bMD, claudeMD, claudeMD-bMD)},
			{K: "mcp", V: part(bMCP, mcp, mcpTok-bMCPTok)},
			{K: "peak_zone_impact", V: peakDelta},
		}, true))
		return 0
	}

	signed := func(n int64) string {
		if n < 0 {
			return ledger.DbDetectComma(n)
		}
		return "+" + ledger.DbDetectComma(n)
	}
	signedF := func(f float64, prec int) string {
		s := analytics.DbDetectFixed(f, prec)
		if !strings.HasPrefix(s, "-") {
			s = "+" + s
		}
		return s
	}
	c.Print("\nDRIFT REPORT (vs " + ucSnapDate(stamp, time.Now()) + ")")
	c.Print(strings.Repeat("=", 45))
	c.Print("  Total overhead:     " + ledger.DbDetectComma(bOverhead) + " -> " + ledger.DbDetectComma(overhead) +
		"  (" + signed(delta) + " tokens, " + signedF(pct, 1) + "%)")
	if skills != bSkills || skillTok != bSkillTok {
		c.Print("    Skills:           " + analytics.DbPlanItoa(bSkills) + " -> " + analytics.DbPlanItoa(skills) + "  (" +
			signed(skillTok-bSkillTok) + " tokens)")
	}
	if claudeMD != bMD {
		mdPct := 0.0
		if bMD > 0 {
			mdPct = float64(claudeMD-bMD) / float64(bMD) * 100
		}
		c.Print("    CLAUDE.md:        " + ledger.DbDetectComma(bMD) + " -> " + ledger.DbDetectComma(claudeMD) + "  (" +
			signed(claudeMD-bMD) + " tokens, " + signedF(mdPct, 0) + "%)")
	}
	if mcp != bMCP || mcpTok != bMCPTok {
		c.Print("    MCP servers:      " + analytics.DbPlanItoa(bMCP) + " -> " + analytics.DbPlanItoa(mcp) + "  (" +
			signed(mcpTok-bMCPTok) + " tokens)")
	}
	if delta > 500 || delta < -500 {
		word, size := "grew", max(peakDelta, -peakDelta)
		if delta > 0 {
			word = "shrunk"
		}
		c.Print("\n  Impact: Peak quality zone " + word + " by ~" + ledger.DbDetectComma(size) + " tokens.")
		if lost := size / 5000; delta > 0 && lost > 0 {
			plural := "s"
			if lost == 1 {
				plural = ""
			}
			c.Print("          You'll hit degradation ~" + analytics.DbPlanItoa(lost) + " message" + plural + " sooner per session.")
		}
	} else {
		c.Print("\n  No significant drift. Your setup is stable.")
	}
	c.Print("\n  Run /token-optimizer to fix.")
	c.Print("")
	AvAutoSnapshot(x, comps, totals, window)
	return 0
}

// ucSnapDate is the "<day>, N days ago" label of a naive ISO timestamp; any
// other value shows its first ten characters.
func ucSnapDate(stamp string, now time.Time) string {
	day := stamp
	if r := []rune(stamp); len(r) > 10 {
		day = string(r[:10])
	}
	at, err := time.Parse("2006-01-02T15:04:05.999999999", stamp)
	if err != nil {
		if day == "" {
			return "unknown"
		}
		return day
	}
	// Wall clock against wall clock, as naive datetimes subtract.
	wall := time.Date(now.Year(), now.Month(), now.Day(), now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), time.UTC)
	elapsed := wall.Sub(at)
	days := int(elapsed / (24 * time.Hour))
	if elapsed < 0 && elapsed%(24*time.Hour) != 0 {
		days--
	}
	plural := "s"
	if days == 1 {
		plural = ""
	}
	return day + ", " + strconv.Itoa(days) + " day" + plural + " ago"
}
