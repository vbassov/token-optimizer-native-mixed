package collect

// col_tail_util.go (P5b): Python semantics shared by the tail steps:
// datetime.fromisoformat (3.11+) for the shapes the hooks write,
// transcript_backfill.local_naive, json.dumps(separators=(",", ":")),
// format(n, ",").

import (
	"math"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ColTailStr is str(v) for the scalar values a JSON transcript holds;
// containers hand off (their repr is not reproduced here).
func ColTailStr(v any, why string) string {
	s, ok := pyx.StrScalar(v)
	if !ok {
		store.ColFail(why)
	}
	return s
}

// colTailLocalWall is aware.astimezone() (local, naive): the local wall time
// of the instant, microseconds read as UTC.
func colTailLocalWall(utcUS int64) int64 {
	sec := keepwarm.ColFloorDiv(utcUS, 1_000_000)
	frac := utcUS - sec*1_000_000
	lw, ok := ledger.ColCtdLocal(sec) // TZ included (platform.ColTZWall)
	if !ok {
		store.ColFail("tail_localtime_range") // OSError / OverflowError in Python
	}
	return lw*1_000_000 + frac
}

// colTailNaiveToUTC is naive.astimezone(timezone.utc) (naive = local time).
func colTailNaiveToUTC(wallUS int64) int64 {
	sec := keepwarm.ColFloorDiv(wallUS, 1_000_000)
	frac := wallUS - sec*1_000_000
	u, ok := ledger.ColCtdLocalToUTC(sec)
	if !ok {
		store.ColFail("tail_localtime_range")
	}
	return u*1_000_000 + frac
}

// ColTailLocalNaive is transcript_backfill.local_naive(ts_utc): "" is None.
func ColTailLocalNaive(ts any) string {
	if ts == nil {
		return "" // str(None) does not parse
	}
	s, isStr := ts.(string)
	if !isStr {
		store.ColFail("transcript_backfill_timestamp_type") // str() of a number may be a basic ISO date
	}
	d, ok := ledger.ColTailISO(strings.ReplaceAll(s, "Z", "+00:00"))
	if !ok {
		return ""
	}
	u := d.WallUS
	if d.Aware {
		u = d.UtcUS()
	}
	return ledger.ColCtdISO(colTailLocalWall(u))
}

// colTailSubSeconds is (fromisoformat(a) - fromisoformat(b)).total_seconds():
// ok=false for the ValueError / TypeError (unparseable, non-str, naive minus aware).
func colTailSubUS(a string, b any) (int64, bool) {
	bs, isStr := b.(string)
	if !isStr {
		return 0, false
	}
	da, ok := ledger.ColTailISO(a)
	if !ok {
		return 0, false
	}
	db, ok := ledger.ColTailISO(bs)
	if !ok || da.Aware != db.Aware {
		return 0, false
	}
	if da.Aware {
		return da.UtcUS() - db.UtcUS(), true
	}
	return da.WallUS - db.WallUS, true
}

// ColTailRunePrefix is s[:n] on code points.
func ColTailRunePrefix(s string, n int) string {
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

// ColTailTokensFromBytes is token_estimate.estimate_tokens_from_bytes(n).
func ColTailTokensFromBytes(n int64) int64 {
	if n <= 0 {
		return 0
	}
	return max(1, int64(math.Ceil(float64(n)/3.3)))
}

// ColTailDumpsCompact is json.dumps(v, separators=(",", ":")).
func ColTailDumpsCompact(v any) string {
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

// ColTailObjSet is d[k] = v on an insertion-ordered dict.
func ColTailObjSet(o pyx.JsonObj, k string, v any) pyx.JsonObj {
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
