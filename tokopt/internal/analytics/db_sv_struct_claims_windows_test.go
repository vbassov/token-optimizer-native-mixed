//go:build windows

package analytics

import (
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// value_trims adds floats in load_requests' row order. One load over both
// windows, cut per window, gives each window the rows the unordered query
// returned on its own (the day index's order: day, then the primary key).
func TestDbSvStructClaimsOrder(t *testing.T) {
	db, err := platform.SQLConnect(filepath.Join(t.TempDir(), "trends.db"), 5*time.Second, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Script(`CREATE TABLE usage_request_claims (request_hash INTEGER NOT NULL, owner_hash INTEGER NOT NULL,
		calls INTEGER NOT NULL DEFAULT 0, inp INTEGER NOT NULL DEFAULT 0, out INTEGER NOT NULL DEFAULT 0,
		cr INTEGER NOT NULL DEFAULT 0, cc INTEGER NOT NULL DEFAULT 0, cc_1h INTEGER NOT NULL DEFAULT 0,
		cc_5m INTEGER NOT NULL DEFAULT 0, model TEXT, day TEXT, PRIMARY KEY (request_hash, owner_hash)) WITHOUT ROWID;
		CREATE INDEX idx_usage_request_claims_owner ON usage_request_claims(owner_hash);
		CREATE INDEX idx_usage_request_claims_day ON usage_request_claims(day);`); err != nil {
		t.Fatal(err)
	}
	days := []string{"2026-11-01", "2026-11-20", "2026-12-01", "2026-12-05", "2026-12-10"}
	x := uint32(9)
	for i := range 400 {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		var day any = days[int(x)%len(days)]
		if i%97 == 0 {
			day = nil
		}
		if _, err := db.Exec("INSERT OR IGNORE INTO usage_request_claims (request_hash, owner_hash, calls, cr, inp, model, day) VALUES (?,?,?,?,?,?,?)",
			int64(x%5000), int64(i%7), int64(1+i%3), int64(i*11), int64(i), "claude-opus-4-5", day); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Commit(); err != nil {
		t.Fatal(err)
	}
	unordered := func(start, end string) []dbSvStructClaim {
		rows, err := db.Query("SELECT owner_hash, day, model, calls, cr, cc, cc_1h, cc_5m, inp FROM usage_request_claims "+
			"WHERE day >= ? AND day <= ?", start, end)
		if err != nil {
			t.Fatal(err)
		}
		out := []dbSvStructClaim{}
		for _, r := range rows {
			out = append(out, dbSvStructClaim{r[0].(int64), r[1], r[2], r[3], r[4], r[5], r[6], r[7], r[8]})
		}
		return out
	}
	all := dbSvStructLoadRequests(db, "2026-11-01", "2026-12-10")
	for _, w := range [][2]string{{"2026-11-01", "2026-12-10"}, {"2026-11-12", "2026-12-10"}, {"2026-12-02", "2026-12-04"}, {"2026-12-11", "2026-12-31"}} {
		want := unordered(w[0], w[1])
		if got := dbSvStructLoadRequests(db, w[0], w[1]); !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: ordered load differs from the unordered one (%d vs %d rows)", w, len(got), len(want))
		}
		if got := dbSvStructClaimsIn(all, w[0], w[1]); !reflect.DeepEqual(got, want) {
			t.Fatalf("%v: cut from the union differs (%d vs %d rows)", w, len(got), len(want))
		}
	}
	if dbSvStructClaimsIn(nil, "a", "b") != nil {
		t.Fatal("a failed load is not [] per window")
	}
}
