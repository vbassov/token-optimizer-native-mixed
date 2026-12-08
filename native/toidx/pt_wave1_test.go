package main

import (
	"strings"
	"testing"
)

// A rare character at the cut no longer stops the archive preview, and a file
// name ending in a dot has no language.
func TestPtPreviewCutAndTrailingDot(t *testing.T) {
	// U+20000 (CJK extension B) sits right at the cut.
	text := strings.Repeat("a", ptArchivePreview) + "\U00020000 tail"
	if got := ptPreviewSlice(text); got != text[:ptArchivePreview] {
		t.Fatalf("preview length %d", len(got))
	}
	if !ptMCPRegex() { // the caller compiles them before asking for a preview
		t.Fatal("preview regexes do not compile")
	}
	if got := ptStructuredPreview(strings.Repeat("\U00020000", 4000)); !strings.Contains(got, "middle omitted") {
		t.Fatal("structured preview")
	}
	if lang, ok := ptStructureLanguage(`C:\p\a.py.`); lang != "unknown" || !ok {
		t.Fatalf("language: %q %v", lang, ok)
	}
}

// An odd transcript path names the same throttle marker as Path(...).stem.
func TestPtPathStem(t *testing.T) {
	for in, want := range map[string]string{
		`C:\p\abc.jsonl`: "abc",
		`C:\p\abc/`:      "abc",
		`C:\p\abc\.`:     "abc",
		`C:\p\x.`:        "x.",
		`C:\`:            "",
		`/`:              "",
	} {
		if got := ptPathStem(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
