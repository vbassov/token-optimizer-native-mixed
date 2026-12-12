package redact

// redact_memo.go: the last few successful CredentialsWhy results of this
// process. A PostToolUse hook redacts the same large tool output two or three
// times (a plan checks that it can be redacted, the archive write redacts it
// again), 20-150 ms a pass on 1 MB.
//
// Only a success is kept: a refusal (invalid UTF-8, engine error, custom
// patterns unknown, mask exhausted, disagreeing readings, timeout) is never
// stored, so a refused text is redacted afresh next time and still fails
// closed if it fails again. The key is everything the result depends on: the
// exact text, the command flag and the custom pattern state the pass ran
// under (the pointer CustomCached returned: a reload allocates a new one, and
// CustomReset empties the memo). The built-in engine is built once per
// process. A redaction is otherwise a pure function of those inputs, so a hit
// returns the bytes a fresh call would; the time budget only decides whether
// a call refuses, never what a success returns.

import "sync"

const (
	// rdMemoMinBytes: shorter texts are cheap to redact and would only push the
	// large ones out.
	rdMemoMinBytes = 4096
	// rdMemoMaxEntries and rdMemoMaxBytes bound what a long-running process
	// (dashboard, daemon) keeps alive: text plus result of every entry.
	rdMemoMaxEntries = 4
	rdMemoMaxBytes   = 16 << 20
)

type rdMemoEntry struct {
	text, out string
	command   bool
	st        *rdCustomState
}

var rdMemo struct {
	sync.Mutex
	entries []rdMemoEntry // oldest first
	bytes   int
}

func rdMemoGet(text string, command bool, st *rdCustomState) (string, bool) {
	if len(text) < rdMemoMinBytes {
		return "", false
	}
	rdMemo.Lock()
	defer rdMemo.Unlock()
	for _, en := range rdMemo.entries {
		if en.st == st && en.command == command && len(en.text) == len(text) && en.text == text {
			return en.out, true
		}
	}
	return "", false
}

func rdMemoPut(text string, command bool, st *rdCustomState, out string) {
	size := len(text) + len(out)
	if len(text) < rdMemoMinBytes || size > rdMemoMaxBytes {
		return
	}
	rdMemo.Lock()
	defer rdMemo.Unlock()
	for _, en := range rdMemo.entries {
		if en.st == st && en.command == command && en.text == text {
			return
		}
	}
	for len(rdMemo.entries) > 0 && (len(rdMemo.entries) >= rdMemoMaxEntries || rdMemo.bytes+size > rdMemoMaxBytes) {
		old := rdMemo.entries[0]
		rdMemo.entries[0] = rdMemoEntry{}
		rdMemo.entries = rdMemo.entries[1:]
		rdMemo.bytes -= len(old.text) + len(old.out)
	}
	rdMemo.entries = append(rdMemo.entries, rdMemoEntry{text: text, out: out, command: command, st: st})
	rdMemo.bytes += size
}

// rdMemoReset forgets every kept result (CustomReset).
func rdMemoReset() {
	rdMemo.Lock()
	rdMemo.entries, rdMemo.bytes = nil, 0
	rdMemo.Unlock()
}
