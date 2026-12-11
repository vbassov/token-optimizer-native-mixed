//go:build windows

package main

// uc_drift_windows.go: `tokopt drift [--json]`, audit.drift_check: today's
// startup overhead against the newest auto-snapshot.

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func runDrift(args []string) int { return avRun(args, ucDrift) }

func ucDrift(x *avCtx, args []string) int {
	c := x.c
	asJSON := containsStr(args, "--json")
	dir := filepath.Join(c.snap, "auto-snapshots")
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
			ptQFail("snapshot stat")
		}
		snaps = append(snaps, snap{filepath.Join(dir, e.Name()), st.ModTime()})
	}
	if len(snaps) == 0 {
		if asJSON {
			c.Print(jsonDumps(jsonObj{{"error", "No snapshots found. Run 'quick' first to create a baseline."}}, true, false))
		} else {
			c.Print(mcHint(c, "\n  No snapshots found. Run 'python3 measure.py quick' first to create a baseline."))
		}
		return 0
	}
	sort.SliceStable(snaps, func(i, j int) bool { return snaps[i].mod.Before(snaps[j].mod) })
	file := ptQReadJSON(snaps[len(snaps)-1].path, false)
	if file.state == jsonFileBadUTF8 {
		ptQFail("snapshot that does not decode")
	}
	if file.state != jsonFileOK {
		c.Print("[Error] Could not read baseline snapshot.")
		return 0
	}
	base, isObj := file.v.(jsonObj)
	if !isObj {
		ptQFail("snapshot that is not an object")
	}

	comps := x.components()
	totals := ssStructTotals(comps)
	window, _ := c.env.detectContextWindow()
	part := func(name, key string) int64 {
		d, _ := ptQGet(comps, name, nil).(jsonObj)
		return avInt(d, key)
	}
	overhead := avInt(totals, "estimated_total")
	skills, skillTok := part("skills", "count"), part("skills", "tokens")
	mcp, mcpTok := part("mcp_tools", "count"), part("mcp_tools", "tokens")
	var claudeMD int64
	for _, kv := range comps {
		if d, _ := kv.v.(jsonObj); strings.HasPrefix(kv.k, "claude_md") && ptQTruthy(ptQGet(d, "exists", nil)) {
			claudeMD += avInt(d, "tokens")
		}
	}

	bOverhead, bSkills, bSkillTok := avInt(base, "total_overhead"), avInt(base, "skill_count"), avInt(base, "skill_tokens")
	bMD, bMCP, bMCPTok := avInt(base, "claude_md_tokens"), avInt(base, "mcp_server_count"), avInt(base, "mcp_tokens")
	delta := overhead - bOverhead
	pct := 0.0
	if bOverhead > 0 {
		pct = float64(delta) / float64(bOverhead) * 100
	}
	stamp, isStr := ptQGet(base, "timestamp", "").(string)
	if !isStr {
		ptQFail("snapshot timestamp that is not a string")
	}
	peak := window / 2
	peakDelta := max(0, peak-overhead) - max(0, peak-bOverhead)

	if asJSON {
		var jsonPct any = int64(0) // round(0, 1) of the int stays an int
		if bOverhead > 0 {
			jsonPct = pyRoundN(pyFl(pct), 1).value()
		}
		part := func(before, after, tokens int64) jsonObj {
			return jsonObj{{"before", before}, {"after", after}, {"delta_tokens", tokens}}
		}
		c.Print(jsonDumpsIndent(jsonObj{
			{"baseline_date", stamp}, {"baseline_overhead", bOverhead}, {"current_overhead", overhead},
			{"delta_tokens", delta}, {"delta_pct", jsonPct},
			{"skills", part(bSkills, skills, skillTok-bSkillTok)},
			{"claude_md", part(bMD, claudeMD, claudeMD-bMD)},
			{"mcp", part(bMCP, mcp, mcpTok-bMCPTok)},
			{"peak_zone_impact", peakDelta},
		}, true))
		return 0
	}

	signed := func(n int64) string {
		if n < 0 {
			return dbDetectComma(n)
		}
		return "+" + dbDetectComma(n)
	}
	signedF := func(f float64, prec int) string {
		s := dbDetectFixed(f, prec)
		if !strings.HasPrefix(s, "-") {
			s = "+" + s
		}
		return s
	}
	c.Print("\nDRIFT REPORT (vs " + ucSnapDate(stamp, time.Now()) + ")")
	c.Print(strings.Repeat("=", 45))
	c.Print("  Total overhead:     " + dbDetectComma(bOverhead) + " -> " + dbDetectComma(overhead) +
		"  (" + signed(delta) + " tokens, " + signedF(pct, 1) + "%)")
	if skills != bSkills || skillTok != bSkillTok {
		c.Print("    Skills:           " + dbPlanItoa(bSkills) + " -> " + dbPlanItoa(skills) + "  (" +
			signed(skillTok-bSkillTok) + " tokens)")
	}
	if claudeMD != bMD {
		mdPct := 0.0
		if bMD > 0 {
			mdPct = float64(claudeMD-bMD) / float64(bMD) * 100
		}
		c.Print("    CLAUDE.md:        " + dbDetectComma(bMD) + " -> " + dbDetectComma(claudeMD) + "  (" +
			signed(claudeMD-bMD) + " tokens, " + signedF(mdPct, 0) + "%)")
	}
	if mcp != bMCP || mcpTok != bMCPTok {
		c.Print("    MCP servers:      " + dbPlanItoa(bMCP) + " -> " + dbPlanItoa(mcp) + "  (" +
			signed(mcpTok-bMCPTok) + " tokens)")
	}
	if delta > 500 || delta < -500 {
		word, size := "grew", max(peakDelta, -peakDelta)
		if delta > 0 {
			word = "shrunk"
		}
		c.Print("\n  Impact: Peak quality zone " + word + " by ~" + dbDetectComma(size) + " tokens.")
		if lost := size / 5000; delta > 0 && lost > 0 {
			plural := "s"
			if lost == 1 {
				plural = ""
			}
			c.Print("          You'll hit degradation ~" + dbPlanItoa(lost) + " message" + plural + " sooner per session.")
		}
	} else {
		c.Print("\n  No significant drift. Your setup is stable.")
	}
	c.Print("\n  Run /token-optimizer to fix.")
	c.Print("")
	avAutoSnapshot(x, comps, totals, window)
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
