package cmdmisc

// ex_run.go: `tokopt expand ...`, the entry of the recovery command. The run is
// planned first; what it cannot handle is reported with exit 1, before
// anything was printed.

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
)

// exPlan runs the command up to its side effects; why is set when it cannot
// handle the call.
func exPlan(args []string) (res *exResult, why string) {
	defer func() {
		if p := recover(); p != nil {
			res, why = nil, fmt.Sprint(p)
		}
	}()
	for _, a := range args {
		if a == "--runtime" || strings.HasPrefix(a, "--runtime=") {
			return nil, "--runtime"
		}
	}
	args, bad := exFilterContextSize(args)
	if bad != nil {
		return bad, ""
	}
	o, bad := exParseArgs(args)
	if bad != nil {
		return bad, ""
	}
	if o.searchQuery != nil {
		return exSearch(o), ""
	}
	return exArchived(o), ""
}

// exWrite is a text-mode write on Windows: every "\n" becomes "\r\n".
func exWrite(w io.Writer, s string) error {
	if s == "" {
		return nil
	}
	_, err := io.WriteString(w, strings.ReplaceAll(s, "\n", posttool.PtTextNewline()))
	return err
}

// exBestEffort runs a bookkeeping write; it never fails the read.
func exBestEffort(f func()) {
	defer func() { _ = recover() }()
	f()
}

func RunExpand(args []string) int {
	res, why := exPlan(args)
	if res == nil {
		fmt.Fprintln(os.Stderr, "[Error] expand cannot read this result: "+strings.ReplaceAll(why, "\n", " "))
		return 1
	}
	for _, f := range res.pre {
		exBestEffort(f)
	}
	if err := exWrite(os.Stdout, res.stdout); err != nil {
		return 1
	}
	_ = exWrite(os.Stderr, res.stderr)
	for _, f := range res.post {
		exBestEffort(f)
	}
	return res.code
}
