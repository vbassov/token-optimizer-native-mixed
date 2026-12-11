package posttool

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
	if !PtMCPRegex() { // the caller compiles them before asking for a preview
		t.Fatal("preview regexes do not compile")
	}
	if got := PtStructuredPreview(strings.Repeat("\U00020000", 4000)); !strings.Contains(got, "middle omitted") {
		t.Fatal("structured preview")
	}
	if lang, ok := PtStructureLanguage(`C:\p\a.py.`); lang != "unknown" || !ok {
		t.Fatalf("language: %q %v", lang, ok)
	}
}
