package store

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

func claimsDayIndexDB(t *testing.T) *platform.SqlDB {
	t.Helper()
	db, err := platform.SqlConnect(filepath.Join(t.TempDir(), "trends.db"), 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db
}

func claimsDayIndexPlan(t *testing.T, db *platform.SqlDB) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN SELECT owner_hash, day, model, calls, cr, cc, cc_1h, cc_5m, inp "+
		"FROM usage_request_claims WHERE day >= ? AND day <= ?", "2031-01-01", "2031-01-31")
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for _, r := range rows {
		plan = append(plan, fmt.Sprint(r[len(r)-1]))
	}
	return strings.Join(plan, " | ")
}

// The dashboard reads the claims of a date window; without an index on day that
// is a scan of every claim ever made.
func TestClaimsDayIndexServesTheWindowQuery(t *testing.T) {
	db := claimsDayIndexDB(t)
	if err := db.Script(ColSchemaSQL); err != nil {
		t.Fatal(err)
	}
	if err := colMigrateClaims(db); err != nil {
		t.Fatal(err)
	}
	if plan := claimsDayIndexPlan(t, db); !strings.Contains(plan, "idx_usage_request_claims_day") {
		t.Fatalf("the window query does not use the day index: %s", plan)
	}
	if err := colMigrateClaims(db); err != nil { // idempotent
		t.Fatal(err)
	}
}

// A database from before the model and day columns existed must gain them, then
// the index, and keep its rows; the schema script alone must not fail on it.
func TestClaimsDayIndexOnAnOldLayout(t *testing.T) {
	db := claimsDayIndexDB(t)
	for _, q := range []string{
		"CREATE TABLE usage_request_claims (request_hash INTEGER NOT NULL, owner_hash INTEGER NOT NULL, " +
			"calls INTEGER NOT NULL DEFAULT 0, inp INTEGER NOT NULL DEFAULT 0, out INTEGER NOT NULL DEFAULT 0, " +
			"cr INTEGER NOT NULL DEFAULT 0, cc INTEGER NOT NULL DEFAULT 0, cc_1h INTEGER NOT NULL DEFAULT 0, " +
			"cc_5m INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (request_hash, owner_hash)) WITHOUT ROWID",
		"INSERT INTO usage_request_claims (request_hash, owner_hash, calls, inp) VALUES (1, 2, 3, 4)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.Script(ColSchemaSQL); err != nil {
		t.Fatalf("schema script on an old claims table: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := colMigrateClaims(db); err != nil {
			t.Fatal(err)
		}
	}
	row, err := db.QueryRow("SELECT COUNT(*), SUM(inp) FROM usage_request_claims")
	if err != nil || row == nil {
		t.Fatalf("count: %v", err)
	}
	if n, _ := platform.SqlColInt(row[0]); n != 1 {
		t.Fatalf("rows after migration = %d, want 1", n)
	}
	if plan := claimsDayIndexPlan(t, db); !strings.Contains(plan, "idx_usage_request_claims_day") {
		t.Fatalf("the window query does not use the day index: %s", plan)
	}
}
