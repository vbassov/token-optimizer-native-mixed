package main

import "testing"

// The status line and the desktop band (through tokopt status-bar) show a score
// found under the transcript's file name only when it carries this hash;
// statusline.js _transcriptHash computes it the same way.
func TestPtQTranscriptHash(t *testing.T) {
	if got := ptQTranscriptHash("abc"); got != "ba7816bf8f01cfea414140de5dae2223" {
		t.Fatalf("hash of abc = %s", got)
	}
	mine := `C:\Users\me\.claude\projects\C--work-b\abcdef-123.jsonl`
	if ptQTranscriptHash(mine) != ptQTranscriptHash("c:/users/ME/.claude/projects/C--work-b/abcdef-123.jsonl") {
		t.Fatal("one file spelled with other separators or case must hash the same")
	}
	if ptQTranscriptHash(mine) == ptQTranscriptHash(`C:\Users\me\.claude\projects\C--work-a\abcdef-123.jsonl`) {
		t.Fatal("a same-named transcript from another project must hash differently")
	}
}
