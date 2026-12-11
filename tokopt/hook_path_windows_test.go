//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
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
	if _, err := hookResolveNonStrict(in); err != nil {
		t.Fatalf("a live link was refused: %v", err)
	}
	if err := os.Remove(outside); err != nil {
		t.Fatal(err)
	}
	if got, err := hookResolveNonStrict(in); !errors.Is(err, errHookDanglingLink) {
		t.Errorf("hookResolveNonStrict(%q) = %q, %v; want errHookDanglingLink", in, got, err)
	}
	e := &ptQEnv{claudeDir: dir}
	if got, ok := upsConfineTranscript(e, in); ok {
		t.Errorf("upsConfineTranscript accepted a path through a dangling link: %q", got)
	}
}
