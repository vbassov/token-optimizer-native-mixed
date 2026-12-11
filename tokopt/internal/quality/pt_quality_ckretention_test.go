package quality

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The checkpoint limits (audit D7): a session's newest checkpoint outlives
// the retention window for LATEST_DAYS only, the folder is capped in bytes
// oldest first, and nothing written in the last 24 h is removed by the cap.
func TestCleanupCheckpointsLimits(t *testing.T) {
	type ck struct {
		name    string
		age     time.Duration
		jsonLen int
	}
	setup := func(t *testing.T, env map[string]string, cks []ck) (*platform.Env, string) {
		t.Helper()
		cache := t.TempDir()
		dir := filepath.Join(cache, "checkpoints")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		for _, c := range cks {
			md := filepath.Join(dir, c.name+".md")
			body := "# Checkpoint\n\n## Active files\n- C:/src/some/file/that/matters.go\n"
			if err := os.WriteFile(md, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			side := filepath.Join(dir, c.name+".json")
			if err := os.WriteFile(side, []byte(`{"pad":"`+strings.Repeat("x", c.jsonLen)+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			for _, p := range []string{md, side} {
				if err := os.Chtimes(p, now.Add(-c.age), now.Add(-c.age)); err != nil {
					t.Fatal(err)
				}
			}
		}
		e := &platform.Env{Now: now, CacheDir: cache, Lookup: func(k string) (string, bool) {
			v, ok := env[k]
			return v, ok
		}}
		return e, dir
	}
	left := func(t *testing.T, dir string) map[string]bool {
		t.Helper()
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, en := range ents {
			out[en.Name()] = true
		}
		return out
	}
	day := 24 * time.Hour
	stamp := func(sid string, age time.Duration) string {
		return sid + "-" + time.Now().Add(-age).Format("20060102-150405") + "-stop"
	}
	type want map[string]bool // checkpoint name -> kept

	cases := []struct {
		name string
		env  map[string]string
		cks  []ck
		want want
	}{
		{"newest of a session goes after 30 days", map[string]string{"TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB": "0"},
			[]ck{{stamp("aaaa", 40*day), 40 * day, 10}, {stamp("aaaa", 41*day), 41 * day, 10},
				{stamp("bbbb", 10*day), 10 * day, 10}, {stamp("bbbb", 11*day), 11 * day, 10}},
			want{stamp("aaaa", 40*day): false, stamp("aaaa", 41*day): false,
				stamp("bbbb", 10*day): true, stamp("bbbb", 11*day): false}},
		{"LATEST_DAYS=0 keeps the newest forever", map[string]string{"TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB": "0",
			"TOKEN_OPTIMIZER_CHECKPOINT_LATEST_DAYS": "0"},
			[]ck{{stamp("aaaa", 400*day), 400 * day, 10}, {stamp("aaaa", 401*day), 401 * day, 10}},
			want{stamp("aaaa", 400*day): true, stamp("aaaa", 401*day): false}},
		{"over the cap the oldest go first", map[string]string{"TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB": "1"},
			[]ck{{stamp("cccc", 2*time.Hour), 2 * time.Hour, 400 << 10}, {stamp("dddd", 3*time.Hour), 3 * time.Hour, 400 << 10},
				{stamp("eeee", 30*time.Hour), 30 * time.Hour, 100 << 10}, {stamp("ffff", 3*day), 3 * day, 400 << 10}},
			want{stamp("cccc", 2*time.Hour): true, stamp("dddd", 3*time.Hour): true,
				stamp("eeee", 30*time.Hour): true, stamp("ffff", 3*day): false}},
		{"over the cap spare copies go before a session's only one", map[string]string{"TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB": "1"},
			[]ck{{stamp("aaaa", 5*day), 5 * day, 400 << 10}, {stamp("bbbb", 2*time.Hour), 2 * time.Hour, 400 << 10},
				{stamp("bbbb", 2*day), 2 * day, 400 << 10}, {stamp("bbbb", 3*day), 3 * day, 400 << 10}},
			want{stamp("aaaa", 5*day): true, stamp("bbbb", 2*time.Hour): true,
				stamp("bbbb", 2*day): false, stamp("bbbb", 3*day): false}},
		{"the last 24 h stay over the cap", map[string]string{"TOKEN_OPTIMIZER_CHECKPOINT_MAX_MB": "1"},
			[]ck{{stamp("cccc", 2*time.Hour), 2 * time.Hour, 900 << 10}, {stamp("dddd", 3*time.Hour), 3 * time.Hour, 900 << 10},
				{stamp("eeee", 30*time.Hour), 30 * time.Hour, 10}},
			want{stamp("cccc", 2*time.Hour): true, stamp("dddd", 3*time.Hour): true, stamp("eeee", 30*time.Hour): false}},
		{"under the cap nothing in the window goes", nil,
			[]ck{{stamp("cccc", 2*time.Hour), 2 * time.Hour, 10}, {stamp("eeee", 3*day), 3 * day, 10}},
			want{stamp("cccc", 2*time.Hour): true, stamp("eeee", 3*day): true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e, dir := setup(t, c.env, c.cks)
			cleanupCheckpoints(e, true)
			if got := left(t, dir); len(got) != 2*len(c.cks) {
				t.Fatalf("a dry run removed files: %d left of %d", len(got), 2*len(c.cks))
			}
			cleanupCheckpoints(e, false)
			got := left(t, dir)
			for name, kept := range c.want {
				if got[name+".md"] != kept || got[name+".json"] != kept {
					t.Errorf("%s: md %v json %v, want kept=%v", name, got[name+".md"], got[name+".json"], kept)
				}
			}
		})
	}
}
