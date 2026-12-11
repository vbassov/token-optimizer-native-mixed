package main

import "strings"

// mcCmdText is a literal command line that a message names. While measure.py
// ships, the text stays Python's; once it is gone the toidx binary takes its
// place. mcHint covers the lines Python itself resolves.
func mcCmdText(root, s string) string {
	if !rpScriptGone(root, "measure.py") {
		return s
	}
	bin := ptShellPath(rpToidxPath(root))
	// At one position the first pattern that matches wins: longest first.
	return strings.NewReplacer("python3 $MEASURE_PY", bin, "python3 measure.py", bin, "measure.py", bin,
		"python3 fleet.py", bin+" fleet", "fleet.py", bin+" fleet",
		"pull_checkpoint.py", bin+" pull-checkpoint").Replace(s)
}
