//go:build windows

package settings

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func ptAtomicLeftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			out = append(out, e.Name())
		}
	}
	return out
}

// A reader that opened the target with platform.OpenFileShared never blocks the
// replace, and keeps reading the old contents.
func TestWriteFileAtomicReplacesSharedReader(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "status.json")
	if err := os.WriteFile(p, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	f, err := platform.OpenFileShared(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// The reader keeps its handle open for the whole call, so retrying cannot
	// help: success proves the POSIX-semantics replace worked. No wall-clock
	// bound here, it flaked under machine load.
	if err := platform.WriteFileAtomic(p, []byte("new"), 0o666); err != nil {
		t.Fatalf("replace under a shared reader: %v", err)
	}
	old := make([]byte, 8)
	n, _ := f.Read(old)
	if string(old[:n]) != "old" {
		t.Fatalf("open handle reads %q, want the old contents", old[:n])
	}
	got, err := platform.ReadFileShared(p)
	if err != nil || string(got) != "new" {
		t.Fatalf("after replace: %q, %v", got, err)
	}
	if l := ptAtomicLeftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

// A plain os.Open reader that lets go within the wait no longer drops the write.
func TestWriteFileAtomicRetriesBriefPlainReader(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "cache.json")
	if err := os.WriteFile(p, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = f.Close()
	}()
	if err := platform.WriteFileAtomicSync(p, []byte("new"), 0o600); err != nil {
		t.Fatalf("replace after a brief reader: %v", err)
	}
	if got, _ := os.ReadFile(p); string(got) != "new" {
		t.Fatalf("contents %q", got)
	}
}

// Every failure path removes the temp file and leaves the target alone.
func TestWriteFileAtomicRemovesTempOnFailure(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "held.json")
	if err := os.WriteFile(p, []byte("old"), 0o666); err != nil {
		t.Fatal(err)
	}
	// The wait is deadline-based, so machine load only stretches the last
	// sleep and the temp-file work around it. A load spike is transient and a
	// real regression (a wait that ignores its deadline) is not: a run over the
	// bound is measured again, and the test fails only when all of them are.
	const attempts = 3
	slack := 100 * time.Millisecond
	var waits []time.Duration
	for range attempts {
		f, err := os.Open(p) // held past the wait
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		err = platform.WriteFileAtomic(p, []byte("new"), 0o666)
		d := time.Since(start)
		_ = f.Close()
		if err == nil {
			t.Fatal("replace over a held file succeeded")
		}
		if d < platform.AtomicReplaceWait {
			t.Fatalf("gave up after %v, before the %v budget", d, platform.AtomicReplaceWait)
		}
		if got, _ := os.ReadFile(p); string(got) != "old" {
			t.Fatalf("target changed to %q", got)
		}
		waits = append(waits, d)
		if d <= platform.AtomicReplaceWait+slack {
			break
		}
	}
	if len(waits) == attempts && waits[attempts-1] > platform.AtomicReplaceWait+slack {
		t.Fatalf("waited %v in %d runs, budget %v + %v", waits, attempts, platform.AtomicReplaceWait, slack)
	}
	// A target that is a non-empty directory: the rename fails.
	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(filepath.Join(sub, "x"), 0o777); err != nil {
		t.Fatal(err)
	}
	if platform.WriteFileAtomic(sub, []byte("x"), 0o666) == nil {
		t.Fatal("replace over a directory succeeded")
	}
	// A missing parent: the temp cannot even be created.
	if platform.WriteFileAtomic(filepath.Join(dir, "missing", "a.json"), []byte("x"), 0o666) == nil {
		t.Fatal("write into a missing folder succeeded")
	}
	if l := ptAtomicLeftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

// platform.WriteFileAtomicVia: the temp gets the caller's name (here mkstemp-like, in
// another folder, as the queue writers do), the data lands, and the temp is
// gone after success and after a failed replace.
func TestWriteFileAtomicViaNamedTemp(t *testing.T) {
	dir := t.TempDir()
	tmpDir := filepath.Join(dir, "tmp")
	qdir := filepath.Join(dir, "q")
	for _, d := range []string{tmpDir, qdir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var made []string
	gen := platform.TempNameLike(tmpDir, ".q-*.tmp")
	name := func() string { n := gen(); made = append(made, n); return n }
	dest := filepath.Join(qdir, "rec")
	if err := platform.WriteFileAtomicVia(dest, name, []byte("one"), 0o600, platform.PtSyncStrict); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "one" {
		t.Fatalf("dest = %q", got)
	}
	if len(made) != 1 || !strings.HasPrefix(filepath.Base(made[0]), ".q-") || filepath.Dir(made[0]) != tmpDir {
		t.Fatalf("temp names %v", made)
	}
	// A clash with an existing name takes the next one.
	clash := filepath.Join(tmpDir, ".q-clash.tmp")
	if err := os.WriteFile(clash, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	calls := 0
	clashFirst := func() string {
		calls++
		if calls == 1 {
			return clash
		}
		return name()
	}
	if err := platform.WriteFileAtomicVia(dest, clashFirst, []byte("two"), 0o600, platform.SyncNone); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != "two" {
		t.Fatalf("dest after clash = %q", got)
	}
	_ = os.Remove(clash)
	// A destination that is a non-empty directory: the replace fails, the temp goes.
	if err := os.MkdirAll(filepath.Join(qdir, "busy", "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if platform.WriteFileAtomicVia(filepath.Join(qdir, "busy"), name, []byte("x"), 0o600, platform.PtSyncLoose) == nil {
		t.Fatal("replace over a directory succeeded")
	}
	if l := ptAtomicLeftovers(t, tmpDir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

// Concurrent writers and shared readers: every read and the final file are one
// complete version, and no temp file is left.
func TestWriteFileAtomicConcurrentWriters(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "hook-status.json")
	versions := map[string]bool{}
	for w := range 6 {
		versions[strings.Repeat(string(rune('a'+w)), 64<<10)] = true
	}
	if err := os.WriteFile(p, []byte(strings.Repeat("z", 64<<10)), 0o666); err != nil {
		t.Fatal(err)
	}
	versions[strings.Repeat("z", 64<<10)] = true
	var wg sync.WaitGroup
	stop := make(chan struct{})
	var bad sync.Map
	for r := 0; r < 2; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if got, err := platform.ReadFileShared(p); err == nil && !versions[string(got)] {
					bad.Store(len(got), true)
				}
			}
		}()
	}
	var writers sync.WaitGroup
	for w := range 6 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			body := []byte(strings.Repeat(string(rune('a'+w)), 64<<10))
			for range 20 {
				_ = platform.WriteFileAtomic(p, body, 0o666)
			}
		}()
	}
	writers.Wait()
	close(stop)
	wg.Wait()
	bad.Range(func(k, _ any) bool {
		t.Errorf("a reader saw a partial file of %v bytes", k)
		return true
	})
	got, err := os.ReadFile(p)
	if err != nil || !versions[string(got)] || bytes.Equal(got, []byte(strings.Repeat("z", 64<<10))) {
		t.Fatalf("final file is not a complete written version (%d bytes, %v)", len(got), err)
	}
	if l := ptAtomicLeftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

// A target rewritten by another program while the replace waits for it is
// not overwritten: the check runs again before the retry and stops it.
func TestReplaceFileIfRechecksBeforeRetry(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "settings.json")
	if err := os.WriteFile(dest, []byte(`{"a":1}`), 0o666); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, ".settings-x.json")
	if err := os.WriteFile(src, []byte(`{"stale":true}`), 0o666); err != nil {
		t.Fatal(err)
	}
	holder, err := os.Open(dest) // no FILE_SHARE_DELETE: the first rename fails
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	want := SsSettingsFileIdentity(dest)
	calls := 0
	check := func() bool {
		calls++
		if calls == 2 { // the concurrent writer lands, then lets go of the file
			if err := os.WriteFile(dest, []byte(`{"a":1,"user":"rule"}`), 0o666); err != nil {
				t.Error(err)
			}
			_ = holder.Close()
		}
		return SsSettingsFileIdentity(dest).equal(want)
	}
	err = platform.ReplaceFileIf(src, dest, check)
	if !errors.Is(err, platform.ErrReplaceTargetChanged) {
		t.Fatalf("replace returned %v after %d checks, want errReplaceTargetChanged", err, calls)
	}
	if got, _ := os.ReadFile(dest); string(got) != `{"a":1,"user":"rule"}` {
		t.Fatalf("concurrent write lost: %q", got)
	}
	// An unchanged target is replaced once the holder lets go.
	if err := platform.ReplaceFileIf(src, dest, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(dest); string(got) != `{"stale":true}` {
		t.Fatalf("contents %q", got)
	}
}

// Paths past MAX_PATH work as they do with os.Rename and os.Open.
func TestWriteFileAtomicLongPath(t *testing.T) {
	dir := t.TempDir()
	for len(dir) < 300 {
		dir = filepath.Join(dir, strings.Repeat("d", 40))
	}
	if err := os.MkdirAll(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "hook-status.json")
	for _, body := range []string{"first", "second"} { // create, then replace
		if err := platform.WriteFileAtomic(p, []byte(body), 0o666); err != nil {
			t.Fatalf("write %d-char path: %v", len(p), err)
		}
		got, err := platform.ReadFileShared(p)
		if err != nil || string(got) != body {
			t.Fatalf("read back %q, %v", got, err)
		}
	}
	if l := ptAtomicLeftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

func TestAtomicTempName(t *testing.T) {
	name := filepath.Base(platform.AtomicTempName(`C:\x\hook-status.json`))
	if !platform.IsAtomicTempName(name) {
		t.Fatalf("%q not recognised", name)
	}
	for _, n := range []string{"hook-status.json", ".hook-status.json.12.abc.tmp", "hook-status.json.12.0123abcd.tmp", ".a.12.0123abcd.tmpx"} {
		if platform.IsAtomicTempName(n) {
			t.Errorf("%q recognised", n)
		}
	}
}
