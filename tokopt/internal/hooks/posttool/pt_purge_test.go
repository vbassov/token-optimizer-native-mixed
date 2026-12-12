package posttool

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// The purge deletes the file's file_reads and cached_content rows, only that
// file's, and commits both (another connection sees neither).
func TestPtPurgeFileRows(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	db, err := platform.SQLConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Script(`CREATE TABLE file_reads (file_path TEXT PRIMARY KEY, n INTEGER);
		CREATE TABLE cached_content (file_path TEXT PRIMARY KEY, content TEXT);
		INSERT INTO file_reads VALUES ('a', 1), ('b', 2);
		INSERT INTO cached_content VALUES ('a', 'x'), ('b', 'y');`); err != nil {
		t.Fatal(err)
	}
	ptPurgeFileRows(db, "a")
	if db.InTransaction() {
		t.Fatal("purge left a transaction open")
	}
	other, err := platform.SQLConnect(path, time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	for _, table := range []string{"file_reads", "cached_content"} {
		rows, err := other.Query("SELECT file_path FROM " + table + " ORDER BY file_path")
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0][0] != "b" {
			t.Errorf("%s after purge of a: %v, want only b", table, rows)
		}
	}
}
