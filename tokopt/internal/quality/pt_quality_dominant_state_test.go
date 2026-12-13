package quality

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func ptQDomTestDir(t *testing.T) string {
	dir := filepath.Join(t.TempDir(), "dominant-model")
	saved := ptQDomStateDir
	ptQDomStateDir = func() (string, bool) { return dir, true }
	t.Cleanup(func() { ptQDomStateDir = saved })
	return dir
}

// The state file gives the answer a full read of the same bytes gives, through
// appends, partial last lines, ties, a rewritten head, a shrunk file and a
// change inside the counted part; and it overwrites only its own file.
func TestDominantStateMatchesFullRead(t *testing.T) {
	saved := ptQDomChunk
	t.Cleanup(func() { ptQDomChunk = saved })
	for _, chunk := range []int64{1 << 20, 4096, 61, 7} { // lines across chunks, lines over a chunk
		ptQDomChunk = chunk
		t.Run(strconv.FormatInt(chunk, 10), testDominantStateMatchesFullRead)
	}
}

func testDominantStateMatchesFullRead(t *testing.T) {
	dir := ptQDomTestDir(t)
	a := func(model string) string {
		return `{"type":"assistant","message":{"model":"` + model + `","content":[{"type":"text","text":"ok"}]}}` + "\n"
	}
	user := `{"type":"user","message":{"role":"user","content":"hi"}}` + "\n"
	path := filepath.Join(t.TempDir(), "s.jsonl")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(what string) {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := ptQDominantOf(data)
		got, ok := ptQDominantIncremental(path)
		if !ok || got != want {
			t.Fatalf("%s: incremental %q (ok=%v), full read %q", what, got, ok, want)
		}
		if got := PtQDominantModel(path); got != want {
			t.Fatalf("%s: PtQDominantModel %q, full read %q", what, got, want)
		}
		// The state describes the bytes counted: the next call reads on from it.
		st, _, ok := ptQDomLoad(ptQDomStatePath(dir, path), path)
		end := int64(strings.LastIndexByte(string(data), '\n') + 1)
		if !ok || st.Off != end || st.Head != ptQDomDigest(data[:min(end, ptQDomEdge)]) ||
			st.Anchor != ptQDomDigest(data[max(0, end-ptQDomEdge):end]) {
			t.Fatalf("%s: state %+v does not describe the %d bytes counted", what, st, end)
		}
	}
	body := user + a("claude-sonnet-4-5") + a("claude-opus-4-5")
	write(body)
	check("first count") // tie: sonnet seen first
	body += a("claude-opus-4-5")
	write(body)
	check("append")
	write(body + `{"type":"assistant","message":{"model":"claude-haiku-4-5"`) // a partial line
	check("partial last line")
	body += a("claude-haiku-4-5") + a("claude-haiku-4-5") + a("claude-haiku-4-5")
	write(body)
	check("the partial line completed")
	big := body + strings.Repeat(user+a("claude-sonnet-4-5"), 200) // past both 4 KiB edges
	write(big)
	check("past the edges")
	write(big + a("claude-opus-4-5"))
	check("append after the edges")
	// Other bytes at the head: counted from the start.
	write(strings.Replace(big, "claude-sonnet-4-5", "claude-haiku-4-55", 1) + a("claude-opus-4-5"))
	check("head rewritten")
	// Other bytes just before the counted offset.
	cur, _ := os.ReadFile(path)
	write(string(cur[:len(cur)-len(a("claude-opus-4-5"))]) + a("claude-haiku-4-5"))
	check("anchor rewritten")
	write(body) // shorter than the offset
	check("shrunk")
	write(body + "\r\n" + a("claude-opus-4-5"))
	if _, ok := ptQDominantIncremental(path); ok {
		t.Fatal("a file with \\r went through the state")
	}
	if got, want := PtQDominantModel(path), ptQDominantOf([]byte(body+"\r\n"+a("claude-opus-4-5"))); got != want {
		t.Fatalf("\\r: %q, want %q", got, want)
	}
	// Only the state file of this transcript was written, and a broken one is ignored.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	state := ptQDomStatePath(dir, path)
	if len(names) != 2 || !strings.Contains(strings.Join(names, " "), filepath.Base(state)) {
		t.Fatalf("state dir holds %v", names)
	}
	write(body)
	if err := os.WriteFile(state, []byte(`{"v":1,"path":"x"`), 0o600); err != nil {
		t.Fatal(err)
	}
	check("broken state")
}

// The state keeps the names as the lines spell them, summed per normalized
// name only for the answer; a version-1 state (normalized names) is not read.
func TestDominantStateKeepsRawNames(t *testing.T) {
	dir := ptQDomTestDir(t)
	a := func(model string) string {
		return `{"type":"assistant","message":{"model":"` + model + `"}}` + "\n"
	}
	path := filepath.Join(t.TempDir(), "s.jsonl")
	body := a("claude-sonnet-5") + a("claude-opus-4-5") + a("claude-opus-4-6") + a("claude-sonnet-5")
	check := func(what string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		want := ptQDominantOf([]byte(body))
		if got, ok := ptQDominantIncremental(path); !ok || got != want {
			t.Fatalf("%s: incremental %q (ok=%v), full read %q", what, got, ok, want)
		}
	}
	check("tie of summed opus names and sonnet") // sonnet, seen first
	st, _, ok := ptQDomLoad(ptQDomStatePath(dir, path), path)
	if !ok || strings.Join(st.Order, ",") != "claude-sonnet-5,claude-opus-4-5,claude-opus-4-6" || st.Counts["claude-opus-4-6"] != 1 {
		t.Fatalf("state holds %v %v, want the raw names", st.Order, st.Counts)
	}
	body += a("claude-opus-4-7")
	check("append a third opus name") // opus 3, sonnet 2
	if got := ptQDominantOf([]byte(body)); got != "opus" {
		t.Fatalf("full read %q, want opus", got)
	}
	// A version-1 state that describes the bytes: not used.
	end := int64(len(body))
	data := []byte(body)
	old := `{"v":1,"path":` + strconv.Quote(path) + `,"off":` + strconv.FormatInt(end, 10) +
		`,"head":"` + ptQDomDigest(data[:min(end, ptQDomEdge)]) + `","anchor":"` + ptQDomDigest(data[max(0, end-ptQDomEdge):end]) +
		`","order":["haiku"],"counts":{"haiku":100}}`
	if err := os.WriteFile(ptQDomStatePath(dir, path), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	check("version-1 state")
}

// A transcript replaced by a rename, with its edges unchanged and other
// bytes in the middle, is counted again: the state names the file it counted.
func TestDominantStateSeesAReplacedFile(t *testing.T) {
	ptQDomTestDir(t)
	a := func(model string) string {
		return `{"type":"assistant","message":{"model":"` + model + `"}}` + "\n"
	}
	pad := strings.Repeat(`{"type":"user","message":{"role":"user","content":"hi"}}`+"\n", 100) // past 4 KiB
	tmpDir := t.TempDir()
	path := filepath.Join(tmpDir, "s.jsonl")
	mid := strings.Repeat(a("claude-sonnet-4-5"), 5)
	if err := os.WriteFile(path, []byte(pad+a("claude-opus-4-5")+mid+pad), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, ok := ptQDominantIncremental(path); !ok || got != "sonnet_legacy" {
		t.Fatalf("first count %q (ok=%v)", got, ok)
	}
	// Same size, same edges, another middle; written beside and renamed over.
	repl := pad + a("claude-opus-4-5") + strings.ReplaceAll(mid, "claude-sonnet-4-5", "claude-haiku-4-55") + pad
	tmp := filepath.Join(tmpDir, "s.jsonl.new")
	if err := os.WriteFile(tmp, []byte(repl), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	want := ptQDominantOf([]byte(repl))
	if got, ok := ptQDominantIncremental(path); !ok || got != want || want != "haiku" {
		t.Fatalf("after the replace: incremental %q (ok=%v), full read %q", got, ok, want)
	}
}

// Pruning removes only "<32 hex>.json" states older than the keep age, and
// the temp files of state writes older than a day.
func TestDominantStatePrune(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-ptQDomKeepAge - time.Hour)
	twoDays := now.Add(-48 * time.Hour)
	recent := strings.Repeat("b", 32) + ".json"
	freshTemp := "." + strings.Repeat("e", 32) + ".json.4242.0123abcd.tmp"
	files := map[string]bool{ // name -> removed
		strings.Repeat("a", 32) + ".json": true,
		recent:                            false,
		"notes.json":                      false,
		strings.Repeat("z", 32) + ".json": false, // not hex
		strings.Repeat("c", 32) + ".txt":  false,
		"." + strings.Repeat("d", 32) + ".json.4242.0123abcd.tmp": true, // an orphan temp
		freshTemp:                       false, // a write in progress
		".notes.json.4242.0123abcd.tmp": false, // not a state's temp
		"." + strings.Repeat("d", 32) + ".json.4242.0123abcd.tmpx": false,
	}
	for name, removed := range files {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		at := old
		switch {
		case name == recent:
			continue
		case name == freshTemp:
			at = now.Add(-time.Hour)
		case strings.HasPrefix(name, ".") && removed:
			at = twoDays
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	ptQDomPrune(dir, now)
	for name, removed := range files {
		_, err := os.Stat(filepath.Join(dir, name))
		if gone := os.IsNotExist(err); gone != removed {
			t.Errorf("%s: removed=%v, want %v", name, gone, removed)
		}
	}
	// Within a day of the last pass nothing is looked at.
	p := filepath.Join(dir, strings.Repeat("d", 32)+".json")
	if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, old, old); err != nil {
		t.Fatal(err)
	}
	ptQDomPrune(dir, now.Add(time.Hour))
	if _, err := os.Stat(p); err != nil {
		t.Fatal("pruned twice within a day")
	}
}
