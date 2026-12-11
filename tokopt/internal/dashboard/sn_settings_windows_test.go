//go:build windows

package dashboard

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// snSettingsCtx is a command context whose Claude dir is a temp dir. It
// returns the context, the settings.json path and the snapshot dir.
func snSettingsCtx(t *testing.T) (c *settingspkg.SsCtx, settings, snap string) {
	t.Helper()
	_, claudeDir := snIsolate(t)
	snap = filepath.Join(t.TempDir(), "snap")
	c = &settingspkg.SsCtx{Home: claudeDir, Snap: snap, Now: time.Now(), Env: &platform.Env{
		ClaudeDir: claudeDir,
		Now:       time.Now(),
		Lookup:    func(string) (string, bool) { return "", false },
	}}
	// the read -> write state lives on the context: a new one starts clean
	return c, filepath.Join(claudeDir, "settings.json"), snap
}

// snNoSettingsTemps fails when a write left a temp file next to settings.json.
func snNoSettingsTemps(t *testing.T, settings string) {
	t.Helper()
	dir := filepath.Dir(settings)
	for _, pat := range []string{".settings-*.json", ".apply-safe-*"} {
		if m := snGlob(t, filepath.Join(dir, pat)); len(m) != 0 {
			t.Errorf("leftover temp files: %v", m)
		}
	}
}

func snParse(t *testing.T, s string) pyx.JsonObj {
	t.Helper()
	v, err := pyx.JsonLoads(s)
	if err != nil {
		t.Fatalf("not JSON: %v\n%s", err, s)
	}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		t.Fatalf("not an object: %s", s)
	}
	return o
}

// snKeys is the top-level keys of a settings document, in order.
func snKeys(o pyx.JsonObj) []string {
	var ks []string
	for _, kv := range o {
		ks = append(ks, kv.K)
	}
	return ks
}

const snRichSettings = `{
  "model": "opus",
  "someFutureKey": {"nested": [1, 2, {"deep": true}]},
  "env": {"A": "1", "B": "ü"},
  "hooks": {
    "PreToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo hi"}]}]
  },
  "permissions": {"allow": ["Bash(ls)"]}
}
`

func TestSnSettingsWritePreservesUnknownKeysAndOrder(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, snRichSettings)

	d, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok {
		t.Fatal("read for write failed")
	}
	d = quality.JsonObjSet(d, "model", "sonnet")
	if !settingspkg.SsWriteSettingsAtomic(c, d) {
		t.Fatalf("write refused: %s", c.Settings.LastRefusal)
	}
	after, _ := snRead(t, p)
	got := snParse(t, after)
	want := []string{"model", "someFutureKey", "env", "hooks", "permissions"}
	if strings.Join(snKeys(got), ",") != strings.Join(want, ",") {
		t.Errorf("key order %v, want %v", snKeys(got), want)
	}
	orig := snParse(t, snRichSettings)
	for _, k := range []string{"someFutureKey", "env", "hooks", "permissions"} {
		a, _ := pyx.JsonObjGet(orig, k)
		b, _ := pyx.JsonObjGet(got, k)
		if pyx.JsonDumps(a, true, true) != pyx.JsonDumps(b, true, true) {
			t.Errorf("key %q changed:\n%s\n%s", k, pyx.JsonDumps(a, true, true), pyx.JsonDumps(b, true, true))
		}
	}
	if m, _ := pyx.JsonObjGet(got, "model"); m != "sonnet" {
		t.Errorf("model = %v", m)
	}
	if !strings.Contains(after, `"B": "ü"`) {
		t.Errorf("non-ASCII text was escaped:\n%s", after)
	}
	if !strings.HasPrefix(after, "{\n  \"model\"") || !strings.HasSuffix(after, "}\n") || strings.Contains(after, "\r") {
		t.Errorf("format (indent 2, trailing LF) changed:\n%q", after)
	}
	snNoSettingsTemps(t, p)
}

func TestSnSettingsWriteKeepsCRLF(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, strings.ReplaceAll(snRichSettings, "\n", "\r\n"))
	d, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok {
		t.Fatal("read for write failed")
	}
	if !settingspkg.SsWriteSettingsAtomic(c, quality.JsonObjSet(d, "model", "sonnet")) {
		t.Fatalf("write refused: %s", c.Settings.LastRefusal)
	}
	after, _ := snRead(t, p)
	if strings.Count(after, "\n") == 0 || strings.Count(after, "\r\n") != strings.Count(after, "\n") {
		t.Errorf("line endings are not CRLF only:\n%q", after)
	}
}

func TestSnSettingsWriteCreatesMissingFileWithLF(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	if !settingspkg.SsWriteSettingsAtomic(c, pyx.JsonObj{{K: "model", V: "opus"}}) {
		t.Fatalf("write refused: %s", c.Settings.LastRefusal)
	}
	if after, _ := snRead(t, p); after != "{\n  \"model\": \"opus\"\n}\n" {
		t.Errorf("new file: %q", after)
	}
}

// Whatever the cause, a write that cannot be proven non-destructive leaves
// settings.json byte for byte as it was and leaves no temp file.
func TestSnSettingsWriteRefusals(t *testing.T) {
	cases := []struct {
		name    string
		onDisk  string
		data    pyx.JsonObj
		refusal string
		setup   func(t *testing.T, p string)
	}{
		{"malformed json", "{ this is not json", pyx.JsonObj{{K: "a", V: int64(1)}}, "malformed", nil},
		{"truncated json", `{"a": 1, "b": `, pyx.JsonObj{{K: "a", V: int64(1)}, {K: "b", V: int64(2)}}, "malformed", nil},
		{"not an object", `["a", "b"]`, pyx.JsonObj{{K: "a", V: int64(1)}}, "not a JSON object", nil},
		{"drops a top-level key", `{"a": 1, "keep": 2}`, pyx.JsonObj{{K: "a", V: int64(1)}}, "would DROP top-level key(s): keep", nil},
		{"drops several keys sorted", `{"z": 1, "b": 2, "a": 3}`, pyx.JsonObj{}, "would DROP top-level key(s): a, b, z", nil},
		{"drops an env var", `{"env": {"A": "1", "B": "2"}}`, pyx.JsonObj{{K: "env", V: pyx.JsonObj{{K: "A", V: "1"}}}}, "would DROP env var(s): env.B", nil},
		{"read-only file", `{"a": 1}`, pyx.JsonObj{{K: "a", V: int64(2)}}, "read-only on purpose", func(t *testing.T, p string) {
			if err := os.Chmod(p, 0o444); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(p, 0o644) })
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, p, _ := snSettingsCtx(t)
			snWrite(t, p, tc.onDisk)
			if tc.setup != nil {
				tc.setup(t, p)
			}
			if settingspkg.SsWriteSettingsAtomic(c, tc.data) {
				t.Fatal("write was not refused")
			}
			if !strings.Contains(c.Settings.LastRefusal, tc.refusal) {
				t.Errorf("refusal %q does not contain %q", c.Settings.LastRefusal, tc.refusal)
			}
			if after, _ := snRead(t, p); after != tc.onDisk {
				t.Errorf("settings.json changed: %q", after)
			}
			snNoSettingsTemps(t, p)
		})
	}
}

func TestSnSettingsReadForWriteNeverInventsData(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	// missing: ok for a read, but there is nothing to write back
	if v, ok := settingspkg.SsReadSettingsChecked(c); !ok || len(v.(pyx.JsonObj)) != 0 {
		t.Errorf("missing file: %v %v", v, ok)
	}
	if _, ok := settingspkg.SsSettingsReadForWrite(c); ok {
		t.Error("read-for-write of a missing file succeeded")
	}
	for name, content := range map[string]string{"malformed": "{oops", "array": "[1]", "string": `"x"`} {
		snWrite(t, p, content)
		if _, ok := settingspkg.SsSettingsReadForWrite(c); ok {
			t.Errorf("%s: read-for-write succeeded", name)
		}
	}
	// the checked read only judges the JSON: a non-object comes back as is,
	// and it is the write-side read that refuses it (above)
	snWrite(t, p, `"x"`)
	if v, ok := settingspkg.SsReadSettingsChecked(c); !ok {
		t.Error("valid JSON read as broken")
	} else if _, isObj := v.(pyx.JsonObj); isObj {
		t.Error("a string document came back as an object")
	}
	snWrite(t, p, "{oops")
	if _, ok := settingspkg.SsReadSettingsChecked(c); ok {
		t.Error("malformed document read as fine")
	}
}

// Another program saved settings.json between our read and our write: its
// change is kept, ours is applied on top.
func TestSnSettingsConcurrentEditIsMerged(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, `{"model": "opus", "env": {"A": "1"}}`)
	d, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok {
		t.Fatal("read failed")
	}
	// the other writer
	snWrite(t, p, `{"model": "opus", "env": {"A": "1", "THEIRS": "x"}, "theirKey": true, "extra": [1]}`)
	if err := os.Chtimes(p, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	d = quality.JsonObjSet(d, "model", "sonnet")
	d = quality.JsonObjSet(d, "env", quality.JsonObjSet(d[1].V.(pyx.JsonObj), "MINE", "y"))
	if !settingspkg.SsWriteSettingsAtomic(c, d) {
		t.Fatalf("write refused: %s", c.Settings.LastRefusal)
	}
	after, _ := snRead(t, p)
	got := snParse(t, after)
	if m, _ := pyx.JsonObjGet(got, "model"); m != "sonnet" {
		t.Errorf("our change lost: model = %v", m)
	}
	if v, _ := pyx.JsonObjGet(got, "theirKey"); v != true {
		t.Errorf("their key lost:\n%s", after)
	}
	if _, has := pyx.JsonObjGet(got, "extra"); !has {
		t.Errorf("their second key lost:\n%s", after)
	}
	env, _ := pyx.JsonObjGet(got, "env")
	eo, _ := env.(pyx.JsonObj)
	for _, k := range []string{"A", "THEIRS", "MINE"} {
		if _, has := pyx.JsonObjGet(eo, k); !has {
			t.Errorf("env.%s lost:\n%s", k, after)
		}
	}
}

// The read -> write hand-over belongs to the context: the read records the
// snapshot on it, the next write consumes it, and a write on another context
// never merges against it (it refuses a drop instead of re-merging).
func TestSnSettingsSnapshotIsPerContext(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, `{"model": "opus", "keep": 1}`)
	d, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok || c.Settings.Snapshot == nil {
		t.Fatalf("read did not record a snapshot: ok=%v", ok)
	}
	other := &settingspkg.SsCtx{Home: c.Home, Snap: c.Snap, Now: c.Now, Env: c.Env}
	if other.Settings.Snapshot != nil {
		t.Fatal("a fresh context sees another context's snapshot")
	}
	// another program adds a key: only a merge against the snapshot keeps it
	snWrite(t, p, `{"model": "opus", "keep": 1, "theirs": true}`)
	if err := os.Chtimes(p, time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if settingspkg.SsWriteSettingsAtomic(other, quality.JsonObjSet(settingspkg.SsObjCopy(d), "model", "sonnet")) {
		t.Fatal("a write without a snapshot dropped the new key")
	}
	if !strings.Contains(other.Settings.LastRefusal, "would DROP top-level key(s): theirs") {
		t.Errorf("other refusal = %q", other.Settings.LastRefusal)
	}
	if c.Settings.LastRefusal != "" || c.Settings.Snapshot == nil {
		t.Errorf("the other context's write touched this one: %+v", c.Settings)
	}
	if !settingspkg.SsWriteSettingsAtomic(c, quality.JsonObjSet(d, "model", "sonnet")) {
		t.Fatalf("write refused: %s", c.Settings.LastRefusal)
	}
	if c.Settings.Snapshot != nil {
		t.Error("the write did not consume the snapshot")
	}
	got := snParse(t, mustRead(t, p))
	if m, _ := pyx.JsonObjGet(got, "model"); m != "sonnet" {
		t.Errorf("model = %v", m)
	}
	if v, _ := pyx.JsonObjGet(got, "theirs"); v != true {
		t.Errorf("their key lost: %v", got)
	}
}

// A second Token Optimizer process holds the settings lease: the write gives
// up, the file is untouched and the denial is logged.
func TestSnSettingsLeaseDenied(t *testing.T) {
	c, p, snap := snSettingsCtx(t)
	snWrite(t, p, `{"a": 1}`)
	holder := platform.NewPtLease(filepath.Join(filepath.Dir(p), ".settings.lease"), 1, false)
	if !holder.Acquire() {
		t.Fatal("test lease not acquired")
	}
	defer holder.Release()
	if settingspkg.SsWriteSettingsAtomic(c, pyx.JsonObj{{K: "a", V: int64(2)}}) {
		t.Fatal("write succeeded while another holder had the lease")
	}
	if after, _ := snRead(t, p); after != `{"a": 1}` {
		t.Errorf("file changed: %q", after)
	}
	log, ok := snRead(t, filepath.Join(snap, "logs", "settings-lease-denials.log"))
	if !ok || !strings.Contains(log, "lease denied") {
		t.Errorf("denial not logged: %q", log)
	}
	if !strings.Contains(c.Settings.LastRefusal, "lease denied") {
		t.Errorf("lastRefusal = %q", c.Settings.LastRefusal)
	}
}

// A holder paused past its lease's wall-clock expiry (sleep, antivirus scan)
// still holds the OS lock: a writer must not reclaim the lease under it and
// run a second read-modify-write of settings.json. Once it lets go, writes
// go through again.
func TestSnSettingsLeaseExpiredHolderStillExcludes(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, `{"a": 1}`)
	holder := platform.NewPtLeaseOS(filepath.Join(filepath.Dir(p), ".settings.lease"), 1, false)
	holder.Deadline = func() float64 { return 0.01 } // expires_wall 10 ms from now
	if !holder.Acquire() {
		t.Fatal("test lease not acquired")
	}
	defer holder.Release()
	time.Sleep(400 * time.Millisecond) // past expires_wall plus the 0.25 s grace
	if settingspkg.SsWriteSettingsAtomic(c, pyx.JsonObj{{K: "a", V: int64(2)}}) {
		t.Fatal("write reclaimed an expired lease whose holder is still alive")
	}
	if after, _ := snRead(t, p); after != `{"a": 1}` {
		t.Fatalf("file changed under the holder: %q", after)
	}
	holder.Release()
	if !settingspkg.SsWriteSettingsAtomic(c, pyx.JsonObj{{K: "a", V: int64(2)}}) {
		t.Fatalf("write refused after the holder released: %s", c.Settings.LastRefusal)
	}
	if after, _ := snRead(t, p); !strings.Contains(after, `"a": 2`) {
		t.Errorf("after release: %q", after)
	}
}

// A licensed removal drops exactly the licensed key and nothing else.
func TestSnSettingsLicensedRemoval(t *testing.T) {
	c, p, _ := snSettingsCtx(t)
	snWrite(t, p, `{"keep": 1, "subagentPromptCacheTtl": "1h", "other": 2}`)
	d, ok := settingspkg.SsSettingsReadForWrite(c)
	if !ok {
		t.Fatal("read failed")
	}
	if !settingspkg.SsMisc2WriteSettingsRemoving(c, settingspkg.SsObjDel(d, "subagentPromptCacheTtl"), "subagentPromptCacheTtl") {
		t.Fatalf("licensed removal refused: %s", c.Settings.LastRefusal)
	}
	after, _ := snRead(t, p)
	if strings.Join(snKeys(snParse(t, after)), ",") != "keep,other" {
		t.Errorf("after removal: %s", after)
	}

	// an unlicensed drop stays refused
	d, _ = settingspkg.SsSettingsReadForWrite(c)
	if settingspkg.SsMisc2WriteSettingsRemoving(c, settingspkg.SsObjDel(d, "other"), "subagentPromptCacheTtl") {
		t.Error("removal of an unlicensed key was allowed")
	}
	if again, _ := snRead(t, p); again != after {
		t.Errorf("file changed by a refused removal: %s", again)
	}
}

func TestSnPyEqual(t *testing.T) {
	load := func(s string) any {
		v, err := pyx.JsonLoads(s)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	cases := []struct {
		a, b string
		want bool
	}{
		{`1`, `1.0`, true},
		{`true`, `1`, true},
		{`false`, `0`, true},
		{`1`, `"1"`, false},
		{`null`, `null`, true},
		{`null`, `0`, false},
		{`{"a":1,"b":2}`, `{"b":2,"a":1}`, true},
		{`{"a":1}`, `{"a":1,"b":2}`, false},
		{`[1,2]`, `[2,1]`, false},
		{`[1,{"x":[true]}]`, `[1.0,{"x":[1]}]`, true},
		{`"a"`, `"a"`, true},
		{`"a"`, `"b"`, false},
	}
	for _, tc := range cases {
		if got := settingspkg.SsPyEqual(load(tc.a), load(tc.b)); got != tc.want {
			t.Errorf("ssPyEqual(%s, %s) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
