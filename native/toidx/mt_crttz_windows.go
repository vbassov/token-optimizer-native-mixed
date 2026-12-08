//go:build windows

package main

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

import (
	"time"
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
// _timezone (seconds west of UTC), daylight is _daylight. ok=false for a value
// this port does not reproduce (shorter than three characters, non-ASCII,
// long, or numbers past six digits).
func mtCRTParseTZ(tz string) (offset int64, daylight, ok bool) {
	if len(tz) < 3 || len(tz) > 200 || !ptQASCII(tz) {
		return 0, false, false
	}
	p := tz[3:]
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

// mtLocalNaive is datetime.now() for the moment t: the local wall time as a
// UTC-located time, to the microsecond (as ptQEnv.localNaive rounds it). tz
// and set are the TZ variable; a TZ value this port does not read hands off.
func mtLocalNaive(t time.Time, tz string, set bool) time.Time {
	us := (t.Nanosecond() + 500) / 1000
	if !set || tz == "" {
		l := t.In(time.Local)
		return time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), us*1000, time.UTC)
	}
	offset, daylight, ok := mtCRTParseTZ(tz)
	if !ok {
		ptQFail("a TZ value this port does not read like the C runtime")
	}
	lt := time.Unix(t.Unix()-offset, 0).UTC()
	if daylight && mtCRTIsDST(lt) {
		lt = lt.Add(time.Hour)
	}
	return time.Date(lt.Year(), lt.Month(), lt.Day(), lt.Hour(), lt.Minute(), lt.Second(), us*1000, time.UTC)
}

// mtEnvLocalNaive is mtLocalNaive with TZ from the command's environment.
func mtEnvLocalNaive(e *ptQEnv, t time.Time) time.Time {
	tz, set := e.env("TZ")
	return mtLocalNaive(t, tz, set)
}
