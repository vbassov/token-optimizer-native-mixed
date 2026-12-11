//go:build windows

package platform

// mt_crttz_windows.go: local time as the Universal C Runtime computes it for
// Python's datetime.now() / time.localtime() on Windows (localtime_s after
// _tzset). With TZ unset or empty the CRT asks Windows for the time zone,
// which is what Go's time.Local holds. With TZ set it reads the variable its
// own way (tzset_from_environment): three characters of zone name, then
// [-]hh[:mm[:ss]] west of UTC, and any character after that turns on daylight
// saving time with the hard-wired US rules (second Sunday of March to the
// first Sunday of November from 2007, first Sunday of April to the last
// Sunday of October before). An IANA name such as "Europe/Berlin" therefore
// reads as UTC with US daylight saving time, as it does in Python.
//
// Shared helpers, TZ set or not (pass os.LookupEnv("TZ") or e.env("TZ")):
//   - MtLocalNaive / MtEnvLocalNaive: datetime.now();
//   - MtWall: time.localtime(sec), as seconds read as UTC;
//   - MtNaiveEpoch: datetime(...).timestamp() of a naive value.

import (
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mtCRTAtol is _wtol(s): leading white space, an optional sign, digits.
// ok=false for a value this port does not reproduce (more than 6 digits).
func mtCRTAtol(s string) (int64, bool) {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] >= '\t' && s[i] <= '\r') {
		i++
	}
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	var n int64
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		n = n*10 + int64(s[i]-'0')
		digits++
		if digits > 6 {
			return 0, false
		}
		i++
	}
	if neg {
		n = -n
	}
	return n, true
}

// mtCRTParseTZ reads a TZ value as tzset_from_environment does: offset is
// _timezone (seconds west of UTC), daylight is _daylight. ok=false only for
// numbers past six digits.
func mtCRTParseTZ(tz string) (offset int64, daylight, ok bool) {
	w := utf16.Encode([]rune(tz)) // the CRT skips three wide characters of name
	p := string(utf16.Decode(w[min(3, len(w)):]))
	i := 0
	neg := false
	if i < len(p) && p[i] == '-' {
		neg = true
		i++
	}
	digit := func() bool { return i < len(p) && p[i] >= '0' && p[i] <= '9' }
	h, ok := mtCRTAtol(p[i:])
	if !ok {
		return 0, false, false
	}
	offset = h * 3600
	for i < len(p) && (p[i] == '+' || p[i] >= '0' && p[i] <= '9') {
		i++
	}
	if i < len(p) && p[i] == ':' {
		i++
		m, ok := mtCRTAtol(p[i:])
		if !ok {
			return 0, false, false
		}
		offset += m * 60
		for digit() {
			i++
		}
		if i < len(p) && p[i] == ':' {
			i++
			s, ok := mtCRTAtol(p[i:])
			if !ok {
				return 0, false, false
			}
			offset += s
			for digit() {
				i++
			}
		}
	}
	if neg {
		offset = -offset
	}
	return offset, i < len(p), true
}

// mtCRTNthSunday is the 0-based day of the year of the week-th Sunday of
// month (week 5: the last one), as the CRT's cvtdate computes it.
func mtCRTNthSunday(year int, month time.Month, week int) int {
	first := time.Date(year, month, 1, 0, 0, 0, 0, time.UTC)
	d := 1 + (7-int(first.Weekday()))%7 + (week-1)*7
	last := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if d > last {
		d -= 7
	}
	return time.Date(year, month, d, 0, 0, 0, 0, time.UTC).YearDay() - 1
}

// mtCRTIsDST is _isindst for a standard-time wall clock tm (US rules: start at
// 02:00 standard time, end at 01:00 standard time, the 02:00 DST end).
func mtCRTIsDST(tm time.Time) bool {
	y := tm.Year()
	sm, sw, em, ew := time.March, 2, time.November, 1
	if y < 2007 {
		sm, sw, em, ew = time.April, 1, time.October, 5
	}
	startYD, endYD := mtCRTNthSunday(y, sm, sw), mtCRTNthSunday(y, em, ew)
	const startMS, endMS = 2 * 3600 * 1000, 1 * 3600 * 1000
	yd := tm.YearDay() - 1
	if yd < startYD || yd > endYD {
		return false
	}
	if yd > startYD && yd < endYD {
		return true
	}
	ms := 1000 * (tm.Second() + 60*tm.Minute() + 3600*tm.Hour())
	if yd == startYD {
		return ms >= startMS
	}
	return ms < endMS
}

// MtWall is localtime_s(sec): the local wall time as seconds since the epoch
// read as UTC. A TZ number past six digits hands off.
func MtWall(sec int64, tz string, set bool) int64 {
	if set && tz != "" {
		offset, daylight, ok := mtCRTParseTZ(tz)
		if !ok {
			pyx.PtQFail("a TZ value this port does not read like the C runtime")
		}
		lt := sec - offset
		if daylight && mtCRTIsDST(time.Unix(lt, 0).UTC()) {
			lt += 3600
		}
		return lt
	}
	var tzi syscall.Timezoneinformation
	if sec > 3*86400 {
		if rc, _ := syscall.GetTimeZoneInformation(&tzi); rc != 0xFFFFFFFF {
			return dkModCRTLocal(sec, &tzi)
		}
	}
	_, off := time.Unix(sec, 0).In(time.Local).Zone()
	return sec + int64(off)
}

// MtNaiveEpoch is CPython's local_to_seconds (fold=0), which is what
// datetime.timestamp() does to a naive value: wall is the local time as
// seconds read as UTC, the result the epoch second.
func MtNaiveEpoch(wall int64, tz string, set bool) int64 {
	local := func(u int64) int64 { return MtWall(u, tz, set) }
	a := local(wall) - wall
	u1 := wall - a
	t1 := local(u1)
	var b int64
	if t1 == wall {
		u2 := u1 - 86400
		b = local(u2) - u2
		if a == b {
			return u1
		}
	} else {
		b = t1 - u1
	}
	u2 := wall - b
	switch {
	case local(u2) == wall:
		return u2
	case t1 == wall:
		return u1
	}
	return max(u1, u2) // a wall time skipped by a DST change
}

// MtLocalNaive is datetime.now() for the moment t: the local wall time as a
// UTC-located time, to the microsecond (as Env.localNaive rounds it). tz
// and set are the TZ variable.
func MtLocalNaive(t time.Time, tz string, set bool) time.Time {
	us := (t.Nanosecond() + 500) / 1000
	return time.Unix(MtWall(t.Unix(), tz, set), int64(us)*1000).UTC()
}

// MtEnvLocalNaive is MtLocalNaive with TZ from the command's environment.
func MtEnvLocalNaive(e *Env, t time.Time) time.Time {
	tz, set := e.Getenv("TZ")
	return MtLocalNaive(t, tz, set)
}
