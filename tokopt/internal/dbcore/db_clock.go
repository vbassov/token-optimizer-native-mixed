package dbcore

// db_clock.go: the dashboard's clock. TOKOPT_DASHBOARD_NOW pins it for the A/B
// harness (seconds since the epoch); everything else reads DbCtx.Now.

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

const dbNowEnv = "TOKOPT_DASHBOARD_NOW"

// DbClock returns time.Now, or the pinned instant.
func DbClock(getenv func(string) string) (func() time.Time, error) {
	raw := getenv(dbNowEnv)
	if raw == "" {
		return time.Now, nil
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > 1e11 {
		return nil, errors.New(dbNowEnv + " is not an epoch time")
	}
	sec, frac := math.Modf(f)
	at := time.Unix(int64(sec), int64(math.Round(frac*1e6))*1000)
	return func() time.Time { return at }, nil
}

// DbEpoch is time.time().
func DbEpoch(t time.Time) float64 { return float64(t.UnixNano()) / 1e9 }

// DbKeepwarmEpoch is cache_policy._keepwarm_iso_to_epoch(s) where s may be a bare
// date (the since-install anchor): fromisoformat reads it as local midnight.
func DbKeepwarmEpoch(c *DbCtx, s string) *float64 {
	if t, err := time.ParseInLocation("2006-01-02", s, c.Loc); err == nil {
		at := float64(t.Unix())
		return &at
	}
	return quality.KeepwarmEpoch(c.Env, s)
}

// DbISOFormat is datetime.fromtimestamp(t).isoformat() in loc: naive local
// time, microseconds only when they are not zero.
func DbISOFormat(t time.Time, loc *time.Location) string {
	t = t.In(loc)
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}
	return s
}

// DbDate is date.today() as midnight UTC, so that day differences are exact.
func DbDate(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}
