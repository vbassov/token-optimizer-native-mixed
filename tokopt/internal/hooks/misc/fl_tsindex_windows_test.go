package hookmisc

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The transcript-index prune deletes only the rows of transcripts that are
// gone (and orphan records), never those of a file that exists or of a tree
// that is not there at all, and gives the space back.
func TestFlPruneTranscriptIndex(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "projects", "C--proj")
	if err := os.MkdirAll(proj, 0o700); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(proj, "live.jsonl")
	if err := os.WriteFile(live, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(proj, "gone.jsonl")                          // deleted by Claude Code
	unmounted := filepath.Join(root, "elsewhere", "p", "x.jsonl")      // its whole tree is missing
	orphan := filepath.Join(proj, "orphan.jsonl")                      // records without a files row
	relative := filepath.Join("projects", "C--proj", "relative.jsonl") // never judged

	dbPath := filepath.Join(root, "transcript-index.db")
	db, err := platform.SqlConnect(dbPath, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Script(quality.ColTSSchema); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("r", 64<<10)
	add := func(path string, n int, withFile bool) {
		t.Helper()
		if withFile {
			if _, err := db.Exec("INSERT INTO files VALUES (?,?,?,?,?,?,?)", path, "2:1:1", 10, 10, 1, "a", 0); err != nil {
				t.Fatal(err)
			}
		}
		for i := range n {
			if _, err := db.Exec("INSERT INTO records VALUES (?,?,?)", path, i, big); err != nil {
				t.Fatal(err)
			}
		}
	}
	add(live, 10, true)
	add(gone, 700, true) // about 45 MB: enough free space for the VACUUM
	add(unmounted, 3, true)
	add(orphan, 3, false)
	add(relative, 3, true)
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	db.Close()
	before, _ := os.Stat(dbPath)

	soon := func() time.Time { return time.Now().Add(time.Minute) }
	if n := flPruneTranscriptIndex(dbPath, soon(), soon()); n != 2 {
		t.Errorf("removed %d paths, want 2 (gone, orphan)", n)
	}
	after, _ := os.Stat(dbPath)
	if after.Size() >= before.Size()/2 {
		t.Errorf("index %d bytes after the prune, %d before: the space was not given back", after.Size(), before.Size())
	}

	db, err = platform.SqlConnect(dbPath, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	count := func(q, path string) int64 {
		row, err := db.QueryRow(q, path)
		if err != nil || row == nil {
			t.Fatalf("%s: %v", q, err)
		}
		n, _ := platform.SqlColInt(row[0])
		return n
	}
	for path, want := range map[string]int64{live: 10, gone: 0, unmounted: 3, orphan: 0, relative: 3} {
		if n := count("SELECT COUNT(*) FROM records WHERE path=?", path); n != want {
			t.Errorf("%s: %d records, want %d", filepath.Base(path), n, want)
		}
	}
	for path, want := range map[string]int64{live: 1, gone: 0, unmounted: 1, relative: 1} {
		if n := count("SELECT COUNT(*) FROM files WHERE path=?", path); n != want {
			t.Errorf("%s: %d files rows, want %d", filepath.Base(path), n, want)
		}
	}
	if n := count("SELECT COUNT(*) FROM records WHERE path=? AND length(data)=65536", live); n != 10 {
		t.Errorf("live records changed: %d intact", n)
	}
	if row, _ := db.QueryRow("PRAGMA auto_vacuum"); row == nil || row[0] != int64(2) {
		t.Errorf("auto_vacuum = %v, want 2 (incremental) after the VACUUM", row)
	}
	db.Close()

	// A second run finds nothing to do.
	if n := flPruneTranscriptIndex(dbPath, soon(), soon()); n != 0 {
		t.Errorf("second run removed %d paths", n)
	}
	// No index file: nothing is created.
	missing := filepath.Join(root, "none", "transcript-index.db")
	if n := flPruneTranscriptIndex(missing, soon(), soon()); n != 0 || platform.IsFileFollow(missing) {
		t.Error("a missing index was created or pruned")
	}
}
