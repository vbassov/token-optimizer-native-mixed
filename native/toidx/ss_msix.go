package main

import (
	"regexp"
	"strings"
)

var ssStructMSIXRe = regexp.MustCompile(`(?i)^([A-Za-z]:[\\/]Users[\\/][^\\/]+)[\\/]AppData[\\/]Local[\\/]Packages[\\/][^\\/]+[\\/]LocalCache[\\/](Roaming|Local)((?:[\\/].*)?)$`)

// ssStructUnvirtualize is runtime._unvirtualize_msix_path: an MSIX physical
// LocalCache path back to the logical AppData path.
func ssStructUnvirtualize(text string) string {
	if strings.Contains(text, "\n") {
		ptQFail("path with a newline")
	}
	g := ssStructMSIXRe.FindStringSubmatch(text)
	if g == nil {
		return text
	}
	sep := "/"
	if strings.Contains(text, `\`) {
		sep = `\`
	}
	return g[1] + sep + "AppData" + sep + g[2] + g[3]
}
