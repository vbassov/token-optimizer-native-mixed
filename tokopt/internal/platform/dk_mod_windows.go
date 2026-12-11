//go:build windows

package platform

import (
	"syscall"
	"time"
)

// dkModCRTLocal is the UCRT's _localtime64_s(sec) without TZ (tzset from
// GetTimeZoneInformation, localtime.cpp / tzset.cpp _isindst), for sec past
// the first three days: the local wall time, as seconds since the epoch read
// as UTC. The UCRT applies the current DST rule to every year.
func dkModCRTLocal(sec int64, tzi *syscall.Timezoneinformation) int64 {
	timezone := int64(tzi.Bias) * 60
	if tzi.StandardDate.Month != 0 {
		timezone += int64(tzi.StandardBias) * 60
	}
	daylight := tzi.DaylightDate.Month != 0 && tzi.DaylightBias != 0
	dstbias := int64(0)
	if daylight {
		dstbias = int64(tzi.DaylightBias-tzi.StandardBias) * 60
	}
	ltime := sec - timezone
	if daylight && dkModCRTIsDST(time.Unix(ltime, 0).UTC(), tzi, dstbias) {
		ltime -= dstbias
	}
	return ltime
}

var (
	dkModCRTDays   = [13]int{-1, 30, 58, 89, 119, 150, 180, 211, 242, 272, 303, 333, 364}
	dkModCRTLpDays = [13]int{-1, 30, 59, 90, 120, 151, 181, 212, 243, 273, 304, 334, 365}
)

// dkModCRTIsDST is _isindst_nolock for tb, the standard local time.
func dkModCRTIsDST(tb time.Time, tzi *syscall.Timezoneinformation, dstbias int64) bool {
	year := tb.Year() - 1900 // tm_year
	leap := func(yr int) bool { return yr%4 == 0 && yr%100 != 0 || (yr+1900)%400 == 0 }
	days := func(i int) int {
		if leap(year) {
			return dkModCRTLpDays[i]
		}
		return dkModCRTDays[i]
	}
	const msPerDay = 24 * 60 * 60 * 1000
	cvt := func(st syscall.Systemtime) (yd, ms int) {
		month := int(st.Month)
		if st.Year == 0 { // day in month: wDay is the week (5 = last)
			yd = 1 + days(month-1)
			elapsedLeap := (year-1)/4 - (year-1)/100 + (year+299)/400 - 17
			monthdow := (yd + (year-70)*365 + elapsedLeap + 4) % 7
			week, dow := int(st.Day), int(st.DayOfWeek)
			if monthdow <= dow {
				yd += (dow - monthdow) + (week-1)*7
			} else {
				yd += (dow - monthdow) + week*7
			}
			if week == 5 && yd > days(month) {
				yd -= 7
			}
		} else {
			yd = days(month-1) + int(st.Day)
		}
		ms = int(st.Milliseconds) + 1000*(int(st.Second)+60*(int(st.Minute)+60*int(st.Hour)))
		return
	}
	startYD, startMS := cvt(tzi.DaylightDate)
	endYD, endMS := cvt(tzi.StandardDate)
	endMS += int(dstbias) * 1000 // the end is given in daylight time
	if endMS < 0 {
		endMS += msPerDay
		endYD--
	} else if endMS >= msPerDay {
		endMS -= msPerDay
		endYD++
	}
	yday := tb.YearDay() - 1
	if startYD < endYD {
		if yday < startYD || yday > endYD {
			return false
		}
		if yday > startYD && yday < endYD {
			return true
		}
	} else {
		if yday < endYD || yday > startYD {
			return true
		}
		if yday > endYD && yday < startYD {
			return false
		}
	}
	ms := 1000 * (tb.Second() + 60*tb.Minute() + 3600*tb.Hour())
	if yday == startYD {
		return ms >= startMS
	}
	return ms < endMS
}
