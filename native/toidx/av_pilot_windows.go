//go:build windows

package main

// av_pilot_windows.go: `toidx pilot-report [--json]` (pilot_report.main). The
// option handling is native: -h/--help and an unknown option print what Python
// prints. The report itself (collect / render) needs the 7-day and N-day
// savings units, which the Go savings port only has for 30 days, so a run that
// computes a report hands off (exit 75, nothing printed).

import (
	"io"
	"os"
	"strings"
)

func runPilotReport(args []string) int {
	_, _, rest := dmCLIFlags(args)
	for _, a := range rest {
		if a == "--context-size" || strings.HasPrefix(a, "--context-size=") {
			return dmExitHandoff // measure.py strips (or rejects) the global flag first
		}
	}
	out := ""
	code := dmExitHandoff
	for _, a := range rest {
		if a == "--json" {
			continue
		}
		if a == "-h" || a == "--help" {
			out = "Usage: python3 measure.py pilot-report [--json]\n" +
				"  Weekly pilot report for Slack. --json prints the same data as JSON.\n"
			code = 0
		} else {
			out = "[Error] Unknown pilot-report option: " + a + "\n"
			code = 2
		}
		break
	}
	if code == dmExitHandoff {
		return code // collect() and render() stay Python's for now
	}
	_, _ = io.WriteString(ptTextStdout(os.Stdout), out)
	return code
}
