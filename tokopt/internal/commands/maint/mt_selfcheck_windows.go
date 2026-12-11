//go:build windows

package maint

// mt_selfcheck_windows.go: `tokopt health-selfcheck` (cli.py
// "health-selfcheck"; daemon.py health_selfcheck). Same report shape and exit
// code (1 when a probe fails), but the probes test the native Session Health
// code (mc_health_windows.go, procs_windows.go) instead of the PowerShell /
// wmic pipelines and Python parsers the original probed.

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func RunHealthSelfcheck(args []string) int {
	w := checkpoint.PtTextStdout(os.Stdout)
	line := func(s string) { _, _ = io.WriteString(w, s+"\n") }
	line("\nSESSION HEALTH SELF-CHECK  (platform: Windows)")
	line(strings.Repeat("=", 60))

	passed, failed := 0, 0
	check := func(name string, probe func() (bool, string)) {
		ok, detail := func() (ok bool, detail string) {
			defer func() {
				if r := recover(); r != nil {
					ok, detail = false, fmt.Sprintf("exception: %v", r)
				}
			}()
			return probe()
		}()
		mark := "FAIL"
		if ok {
			mark = "PASS"
			passed++
		} else {
			failed++
		}
		line("  [" + mark + "]  " + name)
		if detail != "" {
			line("          " + detail)
		}
	}

	check("MSVC command-line tokenizer", func() (bool, string) {
		got := analytics.McCmdlineTokens(`"C:\Program Files\Claude\claude.exe" --resume "a b" x\"y`)
		want := []string{`C:\Program Files\Claude\claude.exe`, "--resume", "a b", `x"y`}
		return slices.Equal(got, want), ""
	})

	check("process classifier (helper / unknown / desktop app)", func() (bool, string) {
		exe := `C:\Program Files\Claude\claude.exe`
		ok := analytics.McClassify("node.exe", 1, &analytics.McDetail{Path: `C:\node.exe`, Cmdline: "node app.js"}, nil, nil) == "helper" &&
			analytics.McClassify("claude.exe", 2, nil, nil, nil) == "unknown" &&
			analytics.McClassify("claude.exe", 3, &analytics.McDetail{Path: exe, Cmdline: `"` + exe + `" --type=renderer`}, nil, nil) == "helper" &&
			analytics.McClassify("claude.exe", 4, &analytics.McDetail{Path: exe, Cmdline: `"` + exe + `"`}, map[uint32]bool{4: true}, nil) == "desktop_app"
		return ok, ""
	})

	own := uint32(os.Getpid())
	check("native process snapshot", func() (bool, string) {
		list, err := platform.Snapshot()
		if err != nil {
			return false, "exception: " + err.Error()
		}
		for _, p := range list {
			if p.Pid == own {
				return true, fmt.Sprintf("%d process(es)", len(list))
			}
		}
		return false, fmt.Sprintf("own pid %d missing from %d process(es)", own, len(list))
	})

	check("process start time + command line (self-pid)", func() (bool, string) {
		h, ok := platform.OpenLimited(own)
		if !ok {
			return false, "OpenProcess failed"
		}
		defer syscall.CloseHandle(h)
		started := platform.StartTimeUTC(h)
		if _, err := time.Parse(time.RFC3339, started); err != nil {
			return false, "start time " + fmt.Sprintf("%q", started)
		}
		if platform.CommandLine(h) == "" {
			return false, "empty command line"
		}
		return true, ""
	})

	check("native session collector end-to-end", func() (bool, string) {
		return true, fmt.Sprintf("returned %d session(s)", len(cmdmisc.McSessions(false)))
	})

	check("health data end-to-end", func() (bool, string) {
		c, ok := keepwarm.DmCLIContext("")
		if !ok {
			return false, "no measure context (plugin root or snapshot dir not found)"
		}
		h := cmdmisc.McCollectHealth(c)
		return true, fmt.Sprintf("%d running session(s)", len(h.Sessions))
	})

	line("")
	line(fmt.Sprintf("  Results: %d passed, %d failed", passed, failed))
	line("")
	if failed > 0 {
		line("  Paste this output into the issue to help us diagnose.")
		return 1
	}
	return 0
}
