package ledger

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
)

// ColTailDT is a parsed fromisoformat result: the wall time read as UTC
// (microseconds) and, when aware, its UTC offset in seconds.
type ColTailDT struct {
	WallUS int64
	off    int64
	Aware  bool
}

// utcUS is the instant of an aware value (microseconds since the epoch).
func (d ColTailDT) UtcUS() int64 { return d.WallUS - d.off*1_000_000 }

// ColTailISO is datetime.fromisoformat(s): ok=false is the ValueError of a
// string Python surely rejects; a shape this port does not reproduce hands off.
func ColTailISO(s string) (ColTailDT, bool) { return colISOParse(s, "tail_iso") }

// colISOParse is ColTailISO; a hand-off is reported as why+"_format" or
// why+"_hour_24".
func colISOParse(s, why string) (ColTailDT, bool) {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return ColTailDT{}, false
	}
	bad := func() { store.ColFail(why + "_format") }
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		bad()
	}
	y, ok1 := ColCtdDigits(s, 0, 4)
	mo, ok2 := ColCtdDigits(s, 5, 2)
	d, ok3 := ColCtdDigits(s, 8, 2)
	if !ok1 || !ok2 || !ok3 {
		bad()
	}
	h, mi, sec, us := 0, 0, 0, 0
	rest := ""
	if len(s) > 10 {
		if s[10] != 'T' && s[10] != ' ' {
			bad()
		}
		t := s[11:]
		var okH, okM bool
		h, okH = ColCtdDigits(t, 0, 2)
		if !okH || len(t) < 5 || t[2] != ':' {
			bad()
		}
		mi, okM = ColCtdDigits(t, 3, 2)
		if !okM {
			bad()
		}
		i := 5
		if i < len(t) && t[i] == ':' {
			v, ok := ColCtdDigits(t, 6, 2)
			if !ok {
				bad()
			}
			sec = v
			i = 8
			if i < len(t) && t[i] == '.' {
				n := 0
				for i+1+n < len(t) && t[i+1+n] >= '0' && t[i+1+n] <= '9' {
					n++
				}
				if n == 0 {
					bad()
				}
				take := min(n, 6)
				us, _ = ColCtdDigits(t, i+1, take)
				for k := take; k < 6; k++ {
					us *= 10
				}
				i += 1 + n
			}
		}
		rest = t[i:]
	}
	var off int64
	aware := rest != ""
	if rest == "Z" {
		rest = "+00:00"
	}
	if aware {
		if len(rest) != 6 && len(rest) != 9 || (rest[0] != '+' && rest[0] != '-') || rest[3] != ':' {
			bad()
		}
		hh, ok1 := ColCtdDigits(rest, 1, 2)
		mm, ok2 := ColCtdDigits(rest, 4, 2)
		ss := 0
		ok3 := true
		if len(rest) == 9 {
			if rest[6] != ':' {
				bad()
			}
			ss, ok3 = ColCtdDigits(rest, 7, 2)
		}
		if !ok1 || !ok2 || !ok3 || hh > 23 || mm > 59 || ss > 59 {
			bad()
		}
		off = int64(hh*3600 + mm*60 + ss)
		if rest[0] == '-' {
			off = -off
		}
	}
	if h == 24 {
		store.ColFail(why + "_hour_24")
	}
	if y < 1 || mo < 1 || mo > 12 || d < 1 || h > 23 || mi > 59 || sec > 59 {
		return ColTailDT{}, false
	}
	wall := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if wall.Day() != d {
		return ColTailDT{}, false
	}
	return ColTailDT{WallUS: wall.Unix()*1_000_000 + int64(us), off: off, Aware: aware}, true
}
