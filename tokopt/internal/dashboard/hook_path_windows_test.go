//go:build windows

package dashboard

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/prompt"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// A dangling link inside projects is not walked past as a plain name: Python
// follows it textually (it may point outside projects), so the resolve is
// refused and the transcript is not confined.
func TestHookResolveNonStrictRefusesDanglingLink(t *testing.T) {
	dir := t.TempDir()
	proj := filepath.Join(dir, "projects", "C--repo")
	outside := filepath.Join(dir, "outside")
	for _, d := range []string{proj, outside} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(proj, "link")
	snLinkDir(t, link, outside)
	in := filepath.Join(link, "x.jsonl")
	if _, err := platform.HookResolveNonStrict(in); err != nil {
		t.Fatalf("a live link was refused: %v", err)
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	if got, err := platform.HookResolveNonStrict(in); !errors.Is(err, platform.ErrHookDanglingLink) {
		t.Errorf("hookResolveNonStrict(%q) = %q, %v; want errHookDanglingLink", in, got, err)
	}
	e := &platform.Env{ClaudeDir: dir}
	if got, ok := prompt.UpsConfineTranscript(e, in); ok {
		t.Errorf("upsConfineTranscript accepted a path through a dangling link: %q", got)
	}
}
