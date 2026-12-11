package main

// col_tail_util.go (P5b): Python semantics shared by the tail steps:
// datetime.fromisoformat (3.11+) for the shapes the hooks write,
// transcript_backfill.local_naive, json.dumps(separators=(",", ":")),
// format(n, ",").

import (
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colTailDT is a parsed fromisoformat result: the wall time read as UTC
// (microseconds) and, when aware, its UTC offset in seconds.
type colTailDT struct {
	wallUS int64
	off    int64
	aware  bool
}

// utcUS is the instant of an aware value (microseconds since the epoch).
func (d colTailDT) utcUS() int64 { return d.wallUS - d.off*1_000_000 }

// colTailISO is datetime.fromisoformat(s): ok=false is the ValueError of a
// string Python surely rejects; a shape this port does not reproduce hands off.
func colTailISO(s string) (colTailDT, bool) { return colISOParse(s, "tail_iso") }

// colISOParse is colTailISO; a hand-off is reported as why+"_format" or
// why+"_hour_24".
func colISOParse(s, why string) (colTailDT, bool) {
	if s == "" || s[0] < '0' || s[0] > '9' {
		return colTailDT{}, false
	}
	bad := func() { store.ColFail(why + "_format") }
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		bad()
	}
	y, ok1 := colCtdDigits(s, 0, 4)
	mo, ok2 := colCtdDigits(s, 5, 2)
	d, ok3 := colCtdDigits(s, 8, 2)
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
		h, okH = colCtdDigits(t, 0, 2)
		if !okH || len(t) < 5 || t[2] != ':' {
			bad()
		}
		mi, okM = colCtdDigits(t, 3, 2)
		if !okM {
			bad()
		}
		i := 5
		if i < len(t) && t[i] == ':' {
			v, ok := colCtdDigits(t, 6, 2)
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
				us, _ = colCtdDigits(t, i+1, take)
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
		hh, ok1 := colCtdDigits(rest, 1, 2)
		mm, ok2 := colCtdDigits(rest, 4, 2)
		ss := 0
		ok3 := true
		if len(rest) == 9 {
			if rest[6] != ':' {
				bad()
			}
			ss, ok3 = colCtdDigits(rest, 7, 2)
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
		return colTailDT{}, false
	}
	wall := time.Date(y, time.Month(mo), d, h, mi, sec, 0, time.UTC)
	if wall.Day() != d {
		return colTailDT{}, false
	}
	return colTailDT{wallUS: wall.Unix()*1_000_000 + int64(us), off: off, aware: aware}, true
}

// colTailStr is str(v) for the scalar values a JSON transcript holds;
// containers hand off (their repr is not reproduced here).
func colTailStr(v any, why string) string {
	s, ok := pyx.StrScalar(v)
	if !ok {
		store.ColFail(why)
	}
	return s
}

// colTailLocalWall is aware.astimezone() (local, naive): the local wall time
// of the instant, microseconds read as UTC.
func colTailLocalWall(utcUS int64) int64 {
	sec := colFloorDiv(utcUS, 1_000_000)
	frac := utcUS - sec*1_000_000
	lw, ok := colCtdLocal(sec) // TZ included (platform.ColTZWall)
	if !ok {
		store.ColFail("tail_localtime_range") // OSError / OverflowError in Python
	}
	return lw*1_000_000 + frac
}

// colTailNaiveToUTC is naive.astimezone(timezone.utc) (naive = local time).
func colTailNaiveToUTC(wallUS int64) int64 {
	sec := colFloorDiv(wallUS, 1_000_000)
	frac := wallUS - sec*1_000_000
	u, ok := colCtdLocalToUTC(sec)
	if !ok {
		store.ColFail("tail_localtime_range")
	}
	return u*1_000_000 + frac
}

// colTailLocalNaive is transcript_backfill.local_naive(ts_utc): "" is None.
func colTailLocalNaive(ts any) string {
	if ts == nil {
		return "" // str(None) does not parse
	}
	s, isStr := ts.(string)
	if !isStr {
		store.ColFail("transcript_backfill_timestamp_type") // str() of a number may be a basic ISO date
	}
	d, ok := colTailISO(strings.ReplaceAll(s, "Z", "+00:00"))
	if !ok {
		return ""
	}
	u := d.wallUS
	if d.aware {
		u = d.utcUS()
	}
	return colCtdISO(colTailLocalWall(u))
}

// colTailSubSeconds is (fromisoformat(a) - fromisoformat(b)).total_seconds():
// ok=false for the ValueError / TypeError (unparseable, non-str, naive minus aware).
func colTailSubUS(a string, b any) (int64, bool) {
	bs, isStr := b.(string)
	if !isStr {
		return 0, false
	}
	da, ok := colTailISO(a)
	if !ok {
		return 0, false
	}
	db, ok := colTailISO(bs)
	if !ok || da.aware != db.aware {
		return 0, false
	}
	if da.aware {
		return da.utcUS() - db.utcUS(), true
	}
	return da.wallUS - db.wallUS, true
}

// colTailRunePrefix is s[:n] on code points.
func colTailRunePrefix(s string, n int) string {
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// colTailThousands is format(n, ",").
func colTailThousands(n int64) string {
	s := strconv.FormatInt(n, 10)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	if neg {
		return "-" + b.String()
	}
	return b.String()
}

// colTailTokensFromBytes is token_estimate.estimate_tokens_from_bytes(n).
func colTailTokensFromBytes(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return max(1, int64(math.Ceil(float64(n)/3.3)))
}

// colTailDumpsCompact is json.dumps(v, separators=(",", ":")).
func colTailDumpsCompact(v any) string {
	var b strings.Builder
	colTailDumpCompact(&b, v)
	return b.String()
}

func colTailDumpCompact(b *strings.Builder, v any) {
	switch x := v.(type) {
	case []any:
		b.WriteByte('[')
		for i, el := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			colTailDumpCompact(b, el)
		}
		b.WriteByte(']')
	case pyx.JsonObj:
		b.WriteByte('{')
		for i, kv := range x {
			if i > 0 {
				b.WriteByte(',')
			}
			pyx.JsonDumpStr(b, kv.K, true)
			b.WriteByte(':')
			colTailDumpCompact(b, kv.V)
		}
		b.WriteByte('}')
	default:
		pyx.JsonDumpTo(b, v, true, false)
	}
}

// colTailObjSet is d[k] = v on an insertion-ordered dict.
func colTailObjSet(o pyx.JsonObj, k string, v any) pyx.JsonObj {
	for i := range o {
		if o[i].K == k {
			o[i].V = v
			return o
		}
	}
	return append(o, pyx.JsonKV{K: k, V: v})
}

// colTailIntEnv is measure._int_env(key, default).
func colTailIntEnv(e *store.ColEnv, key string, def int64) int64 {
	raw, _ := e.LookupEnv(key)
	raw = pyx.StripSpace(raw)
	if raw == "" {
		return def
	}
	n, valid, sure := pyx.IntStr(raw)
	if !sure {
		store.ColFail("tail_env_int")
	}
	if !valid {
		return def
	}
	return n
}
