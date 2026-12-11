package codesum

// sm_entry.go: the entry points of the native structure map: the Read hook
// calls smSummarize* where prr_struct.go used to hand the call to Python, and
// every input the port cannot match exactly is noted (SmNoteUnmatched), never
// silently approximated.

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// SmNoteUnmatched records, in the pre-read hand-off log, that a structure map
// was built from an input whose Python behaviour this port only approximates
// (a quirks-ledger entry at run time). Best effort.
func SmNoteUnmatched(path, reason string) {
	ext, _ := PrrSuffix(path)
	platform.PrrRecordHandOff("structure_unmatched:"+reason+":"+ext, time.Now())
}

// smSummarizePythonSource is summarize_code_source for a .py file.
func smSummarizePythonSource(filePath, source string, offset, limit, fileTokens, size int64) *PrrSummary {
	r := smSummarizePython(source, filePath, offset, limit, fileTokens, size)
	return r.summary()
}

// smSummarizeJSSource is summarize_code_source for a JS/TS file.
func smSummarizeJSSource(filePath, source string, offset, limit, fileTokens, size int64) *PrrSummary {
	r := smSummarizeJS(source, filePath, offset, limit, fileTokens, size)
	return r.summary()
}
