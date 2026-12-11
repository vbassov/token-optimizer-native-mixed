//go:build windows

package dashboard

// dm_conversation_windows.go: `tokopt conversation <session-id> --json`, the
// daemon's per-turn breakdown (cli.py "conversation" with
// quality_archive._find_session_jsonl_by_id and sessions.parse_session_turns).
// The turns themselves are turns.go, priced with the collect context. Without
// --json it prints the text table; without an id it takes the newest session.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/maint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// dmCurrentSession is _find_current_session_jsonl(): the most recently written
// transcript of any project ("" when there is none).
func dmCurrentSession(claudeDir string) string {
	projects := filepath.Join(claudeDir, "projects")
	best, newest := "", time.Time{}
	for _, project := range analytics.DmSortedNames(projects) {
		entries, err := os.ReadDir(filepath.Join(projects, project))
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".jsonl") {
				continue
			}
			if info, err := entry.Info(); err == nil && (best == "" || info.ModTime().After(newest)) {
				best, newest = filepath.Join(projects, project, entry.Name()), info.ModTime()
			}
		}
	}
	return best
}

// dmTurnsTable is the text form of the command (without --json).
func dmTurnsTable(turns []any, tierLabel string) string {
	var b strings.Builder
	row := func(cols ...any) {
		fmt.Fprintf(&b, "  %3s  %8s  %8s  %8s  %8s  %8s  %s\n", cols...)
	}
	fmt.Fprintf(&b, "\n  Per-Turn Token Breakdown (%d API calls)\n  Pricing: %s\n", len(turns), tierLabel)
	row("#", "Input", "Output", "Cache R", "Cache W", "Cost", "Model")
	row("---", "--------", "--------", "--------", "--------", "--------", "----------")
	total := 0.0
	for _, v := range turns {
		t, _ := v.(pyx.JsonObj)
		num := func(key string) float64 {
			x, _ := pyx.JsonObjGet(t, key)
			f, _ := quality.PtQFloatOrZero(x)
			return f
		}
		count := func(key string) string { return ledger.DbDetectComma(int64(num(key))) }
		cost, costText := num("cost_usd"), "$0"
		if cost > 0 {
			costText = "$" + analytics.DbDetectFixed(cost, 4)
		}
		total += cost
		name, _ := pyx.JsonObjGet(t, "model")
		model := quality.PtQNormalizeModelName(name)
		if model == "" {
			s, _ := name.(string)
			model = pyx.RuneHead(s, 12)
		}
		used, _ := pyx.JsonObjGet(t, "tools_used")
		if list, _ := used.([]any); len(list) > 0 {
			var tools []string
			for _, x := range list[:min(3, len(list))] {
				s, _ := x.(string)
				tools = append(tools, s)
			}
			model += "  [" + strings.Join(tools, ", ") + "]"
		}
		row(strconv.FormatInt(int64(num("turn_index")), 10), count("input_tokens"), count("output_tokens"),
			count("cache_read"), count("cache_creation"), costText, model)
	}
	fmt.Fprintf(&b, "\n  Total cost: $%s\n\n", analytics.DbDetectFixed(total, 4))
	return b.String()
}

func RunConversation(args []string) (code int) {
	sid := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			sid = a
			break
		}
	}
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case store.ColHandoff, pyx.PtQUnsure:
				code = keepwarm.DmExitHandoff
			default:
				panic(r)
			}
		}
	}()
	e, ok := keepwarm.NewColEnvLive(time.Now())
	if !ok {
		return keepwarm.DmExitHandoff
	}
	out := platform.PtTextStdout(os.Stdout)
	var path, missing string
	if sid == "" {
		path, missing = dmCurrentSession(e.ClaudeDir), "[Error] No session ID provided and no active session found."
	} else {
		path, missing = maint.DmFindSession(e.ClaudeDir, sid), "[Error] Session '"+sid+"' not found."
	}
	if path == "" {
		_, _ = io.WriteString(out, missing+"\n")
		return 1
	}
	turns, ok := keepwarm.DmTurns(e, path)
	if !ok {
		return keepwarm.DmExitHandoff
	}
	if settings.ContainsStr(args, "--json") {
		_, _ = io.WriteString(out, quality.JsonDumpsIndent(turns, true)+"\n")
		return 0
	}
	list, _ := turns.([]any)
	_, _ = io.WriteString(out, dmTurnsTable(list, analytics.DbSmallPricingTierLabel(quality.PricingTier(e.Env))))
	return 0
}
