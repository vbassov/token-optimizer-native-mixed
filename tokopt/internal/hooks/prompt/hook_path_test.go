package prompt

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// A first-prompt transcript that does not exist yet, and a component Windows
// refuses as a name: realpath(strict=False) walks past both. The hooks used
// to skip these ("transcript path that does not resolve").
func TestHookResolveNonStrict(t *testing.T) {
	dir := t.TempDir()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(dir, "projects", "C--repo")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		filepath.Join(proj, "new-session.jsonl"):        filepath.Join(real, "projects", "C--repo", "new-session.jsonl"),
		filepath.Join(proj, "missing", "deeper.jsonl"):  filepath.Join(real, "projects", "C--repo", "missing", "deeper.jsonl"),
		filepath.Join(proj, "bad<name>", "x.jsonl"):     filepath.Join(real, "projects", "C--repo", "bad<name>", "x.jsonl"),
		filepath.Join(dir, "projects", "..", "out.txt"): filepath.Join(real, "out.txt"),
	}
	for in, want := range cases {
		got, err := platform.HookResolveNonStrict(filepath.Clean(in))
		if err != nil || !strings.EqualFold(got, want) {
			t.Errorf("hookResolveNonStrict(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	e := &platform.Env{ClaudeDir: dir}
	got, ok := UpsConfineTranscript(e, filepath.Join(proj, "new-session.jsonl"))
	if !ok || !strings.EqualFold(got, cases[filepath.Join(proj, "new-session.jsonl")]) {
		t.Errorf("upsConfineTranscript of a transcript not written yet = %q, %v", got, ok)
	}
	if _, ok := UpsConfineTranscript(e, filepath.Join(dir, "elsewhere.jsonl")); ok {
		t.Error("upsConfineTranscript accepted a path outside projects")
	}
}
