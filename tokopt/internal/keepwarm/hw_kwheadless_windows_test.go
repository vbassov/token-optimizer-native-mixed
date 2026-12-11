//go:build windows

package keepwarm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The headless keep-warm path spends tokens: the transcript path it accepts
// must resolve as ntpath.realpath(strict=True) does.
func TestHwKwResolveStrictRelativeAndDotDot(t *testing.T) {
	base, ok := platform.ResolveExisting(t.TempDir())
	if !ok {
		t.Skip("temp dir does not resolve")
	}
	sub := filepath.Join(base, "p", "s")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "p", "t.jsonl")
	if err := os.WriteFile(file, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(sub)
	for _, in := range []string{`..\t.jsonl`, "../t.jsonl", sub + `\..\t.jsonl`, base[:2] + `..\t.jsonl`} {
		if got := dkKwResolveStrict(in); got != file {
			t.Errorf("dkKwResolveStrict(%q) = %q, want %q", in, got, file)
		}
	}
	if !dkKwUNCTranscript(`\\server\share\p\t.jsonl`) || dkKwUNCTranscript(`\\?\C:\p\t.jsonl`) {
		t.Error("UNC / device classification wrong")
	}
}

// _keepwarm_extract_cwd reads the transcript with errors="replace": invalid
// bytes no longer stop the cwd lookup that a headless ping runs in.
func TestHwKwExtractCwdReplaceDecode(t *testing.T) {
	base, ok := platform.ResolveExisting(t.TempDir())
	if !ok {
		t.Skip("temp dir does not resolve")
	}
	t.Setenv("USERPROFILE", base)
	proj := filepath.Join(base, "proj")
	if err := os.Mkdir(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	cwdJSON, _ := json.Marshal(proj)
	tp := filepath.Join(base, "t.jsonl")
	data := "{\"msg\": \"bad \xff\xfe bytes\"}\n{\"cwd\": " + string(cwdJSON) + "}\n"
	if err := os.WriteFile(tp, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &DkModCtx{E: &store.ColEnv{Env: &platform.Env{}}}
	if got := c.kwExtractCwd(tp); got != proj {
		t.Errorf("kwExtractCwd = %q, want %q", got, proj)
	}
}
