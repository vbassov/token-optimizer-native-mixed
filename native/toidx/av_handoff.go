package main

// av_handoff.go: what every `measure.py` command shares about exit 75 (the
// line that says why) and the global --context-size flag of cli.main.

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// avWhyRemoteHost is the reason every command gives on a cloud or Cowork host
// (ptLocalHost false): avNoPort(avWhyRemoteHost), which avExit prints.
const avWhyRemoteHost = "not supported on a cloud or Cowork host"

// avWhy is the reason of the latest hand-off (ptQFail, colFail, avNoPort).
var avWhy string

// avNoPort is the exit code of a case this binary does not handle.
func avNoPort(why string) int {
	avWhy = why
	return dmExitHandoff
}

// avExit ends a command. Exit 75 comes with one line on stderr; the caller
// still decides what to do with the code.
func avExit(command string, code int) {
	if code == dmExitHandoff && command != "hook" && command != "procs" && command != "compute" {
		why := avWhy
		if why == "" {
			why = "input or state this version does not support"
		}
		_, _ = fmt.Fprintf(os.Stderr, "tokopt %s: cannot handle this (%s)\n", command, strings.ReplaceAll(why, "\n", " "))
	}
	os.Exit(code)
}

// avCLIContextSize is the global --context-size N (0: not given).
var avCLIContextSize int64

// avGlobalArgs takes --context-size N out of argv, wherever it stands, as
// cli.main does for every measure.py command. The other scripts keep theirs.
func avGlobalArgs(argv []string) []string {
	out := argv[:1:1]
	var size int64
	for i := 1; i < len(argv); i++ {
		if argv[i] != "--context-size" || i+1 >= len(argv) {
			out = append(out, argv[i])
			continue
		}
		i++
		v, valid, sure := pyIntStr(argv[i])
		switch {
		case !sure:
			avWhy = "a --context-size value int() may read differently"
			avExit("--context-size", dmExitHandoff)
		case !valid:
			_, _ = io.WriteString(ptTextStdout(os.Stdout), "[Error] Invalid --context-size value: "+argv[i]+"\n")
			os.Exit(1)
		}
		size = v
	}
	if len(out) > 1 {
		switch out[1] {
		case "hook", "procs", "compute", "codemap", "pull-checkpoint", "fleet", "source-digest":
			return argv
		}
	}
	avCLIContextSize = size
	return out
}
