package quality

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// A parser checkpoint of an older or damaged shape used to skip the quality
// tick; now the transcript is parsed from the start, with the same result.
func TestQualityCheckpointRestoreFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	body := `{"type":"user","timestamp":"2026-12-08T10:00:00Z","message":{"role":"user","content":"fix the parser please"}}` + "\n" +
		`{"type":"assistant","timestamp":"2026-12-08T10:00:05Z","message":{"model":"claude-opus-4-5","content":[{"type":"text","text":"Looking at it now."}]}}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	tr, ok := ptQReadTranscript(path)
	if !ok {
		t.Fatal("read")
	}
	good := tr.save(tr.size, newPtQRec(), 2, 0, 0, "claude-opus-4-5", "2026-12-08T10:00:00Z", "2026-12-08T10:00:05Z", "C:/repo")
	if _, off, ok := tr.restore(good); !ok || off != tr.size {
		t.Fatalf("restore of a fresh checkpoint = %v, %d", ok, off)
	}
	if _, ok := ptQCkValuesOf(good); !ok {
		t.Fatal("values of a fresh checkpoint refused")
	}

	damaged := func(edit func(pyx.JsonObj) pyx.JsonObj) pyx.JsonObj {
		v, err := pyx.JsonLoads(pyx.JsonDumps(good, false, false))
		if err != nil {
			t.Fatal(err)
		}
		return edit(v.(pyx.JsonObj))
	}
	recEdit := func(k string, nv any) func(pyx.JsonObj) pyx.JsonObj {
		return func(c pyx.JsonObj) pyx.JsonObj {
			r, _ := pyx.JsonObjGet(c, "rec")
			return JsonObjSet(c, "rec", JsonObjSet(r.(pyx.JsonObj), k, nv))
		}
	}
	for name, cp := range map[string]pyx.JsonObj{
		"completed is a dict": damaged(recEdit("completed", pyx.JsonObj{})),
		"sig is a number":     damaged(recEdit("recent_sigs", []any{int64(3)})),
		"bad hookseen item":   damaged(recEdit("hookseen", []any{[]any{"x"}})),
		"offset is text":      damaged(func(c pyx.JsonObj) pyx.JsonObj { return JsonObjSet(c, "offset", "12") }),
	} {
		var ok bool
		if err := platform.CatchSkip(func() { _, _, ok = tr.restore(cp) }); err != nil || ok {
			t.Errorf("%s: restore = %v, skip %v; want a plain false", name, ok, err)
		}
	}
	noIdx := damaged(func(c pyx.JsonObj) pyx.JsonObj { return JsonObjSet(c, "idx", "two") })
	if _, ok := ptQCkValuesOf(noIdx); ok {
		t.Error("values with a non-int idx accepted")
	}

	dir := t.TempDir()
	e := &platform.Env{Lookup: func(string) (string, bool) { return "", false }, ClaudeDir: dir,
		CacheDir: filepath.Join(dir, "token-optimizer"), Now: time.Now()}
	full, _, ok1 := parseJSONLForQuality(e, path, nil)
	fallback, _, ok2 := parseJSONLForQuality(e, path, noIdx)
	if !ok1 || !ok2 || full == nil || fallback == nil {
		t.Fatalf("parse: full ok=%v, with a damaged checkpoint ok=%v", ok1, ok2)
	}
	if len(full.Messages) != 2 || len(fallback.Messages) != len(full.Messages) || fallback.ParsedFromOffset != 0 {
		t.Errorf("damaged checkpoint: %d messages from offset %d, full parse %d", len(fallback.Messages), fallback.ParsedFromOffset, len(full.Messages))
	}
}
