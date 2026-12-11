package analytics

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// The desktop band shows what status-bar's quality lookup finds: the session's
// own cache wins, and a cache named after the transcript counts only when its
// hash names this very transcript (a same-named transcript in another project
// must never lend its score).
func TestDbSbarQualityLookup(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "token-optimizer")
	plugin := filepath.Join(root, "plugins", "data", "token-optimizer-x", "token-optimizer")
	for _, d := range []string{legacy, plugin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	c := &dbcore.DbCtx{RuntimeDir: root, Env: &platform.Env{CacheDir: legacy}, Getenv: func(string) string { return "" }}
	write := func(dir, name, body string, age time.Duration) {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
	}
	score := func(v any) string {
		o, ok := v.(pyx.JsonObj)
		if !ok {
			return "none"
		}
		return fmt.Sprint(pyx.PtQGet(o, "score", nil))
	}
	mine := `C:\Users\me\.claude\projects\C--work-b\abcdef-123.jsonl`

	if got := dbSbarQuality(c, "sess-1", mine); got != nil {
		t.Fatalf("no cache: got %v", got)
	}
	// Under the transcript's name without a hash, or with another transcript's: nothing.
	write(plugin, "quality-cache-abcdef-123.json", `{"score": 66}`, 0)
	if got := dbSbarQuality(c, "sess-1", mine); got != nil {
		t.Fatalf("unhashed transcript-named cache: got %v", got)
	}
	write(plugin, "quality-cache-abcdef-123.json", `{"score": 66, "transcript_hash": "`+quality.PtQTranscriptHash(`C:\Users\me\.claude\projects\C--work-a\abcdef-123.jsonl`)+`"}`, 0)
	if got := dbSbarQuality(c, "sess-1", mine); got != nil {
		t.Fatalf("other project's cache: got %v", got)
	}
	// The same path spelled with other separators and case is this transcript.
	write(plugin, "quality-cache-abcdef-123.json", `{"score": 66, "transcript_hash": "`+quality.PtQTranscriptHash(`c:/users/ME/.claude/projects/C--work-b/abcdef-123.jsonl`)+`"}`, 0)
	if got := score(dbSbarQuality(c, "sess-1", mine)); got != "66" {
		t.Fatalf("own transcript-named cache: score %v", got)
	}
	// The session's own file wins, the freshest across the dirs.
	write(legacy, "quality-cache-sess-1.json", `{"score": 40}`, time.Hour)
	write(plugin, "quality-cache-sess-1.json", `{"score": 81}`, 0)
	if got := score(dbSbarQuality(c, "sess-1", mine)); got != "81" {
		t.Fatalf("freshest own cache: score %v", got)
	}
	write(legacy, "quality-cache-sess-1.json", `{"score": 40}`, -time.Minute)
	if got := score(dbSbarQuality(c, "sess-1", mine)); got != "40" {
		t.Fatalf("newer legacy cache: score %v", got)
	}
}
