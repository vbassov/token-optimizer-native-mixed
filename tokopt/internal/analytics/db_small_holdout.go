package analytics

// db_small_holdout.go: the holdout card. Mirrors
// skills/token-optimizer/scripts/_measure/holdout_report.py (collect with its
// defaults) and the parts of CPython it leans on: random.Random(seed) (the
// Mersenne Twister, init_by_array seeding, randrange via getrandbits) and
// statistics.NormalDist().inv_cdf.

import (
	"math"
	"sort"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	dbHoldoutMinSessions = 30
	dbHoldoutMinCalls    = 10
	dbHoldoutResamples   = 2000
	dbHoldoutSeed        = 1729
)

// dbHoldoutConfidence is CONFIDENCE, a variable so that every expression on
// it is evaluated in float64 at run time (as Python does), never folded.
var dbHoldoutConfidence = 0.95

func dbHoldoutEmpty(enabled bool) pyx.JsonObj {
	return pyx.JsonObj{{K: "available", V: true}, {K: "ready", V: false}, {K: "enabled", V: enabled},
		{K: "arms", V: pyx.JsonObj{{K: "control", V: int64(0)}, {K: "treatment", V: int64(0)}}},
		{K: "needed", V: int64(dbHoldoutMinSessions)}, {K: "min_calls", V: int64(dbHoldoutMinCalls)}}
}

func dbHoldoutUnreadable() pyx.JsonObj {
	return pyx.JsonObj{{K: "available", V: false}, {K: "ready", V: false}, {K: "why", V: "ledger unreadable"}}
}

type dbHoldoutRow struct {
	calls  int64
	tokens int64
	reexp  bool
}

// dbSmallHoldout is holdout_report.collect(TRENDS_DB).
func dbSmallHoldout(c *dbcore.DbCtx) pyx.JsonObj {
	if !platform.IsFileFollow(c.TrendsDB) {
		return dbHoldoutEmpty(false)
	}
	db, err := c.DB()
	if err != nil {
		return dbHoldoutUnreadable()
	}
	arms := map[string][]dbHoldoutRow{}
	rows, present, ok := dbHoldoutSessions(db)
	if !ok {
		return dbHoldoutUnreadable()
	}
	if !present {
		return dbHoldoutEmpty(false)
	}
	for _, r := range rows {
		arm := r.arm
		if r.calls >= dbHoldoutMinCalls {
			arms[arm] = append(arms[arm], r.dbHoldoutRow)
		}
	}
	nc, nt := int64(len(arms["control"])), int64(len(arms["treatment"]))
	out := dbHoldoutEmpty(true)
	out = quality.JsonObjSet(out, "arms", pyx.JsonObj{{K: "control", V: nc}, {K: "treatment", V: nt}})
	if min(nc, nt) < dbHoldoutMinSessions {
		return out
	}
	metrics := pyx.JsonObj{}
	for idx, name := range []string{"calls_per_session", "tokens_per_call", "reexpand_rate"} {
		perArm := map[string][]pyx.Num{}
		for _, a := range []string{"control", "treatment"} {
			for _, r := range arms[a] {
				var v pyx.Num
				switch idx {
				case 0:
					v = pyx.I(r.calls)
				case 1:
					v = pyx.DivN(pyx.I(r.tokens), pyx.I(r.calls))
				default:
					v = pyx.Fl(0.0)
					if r.reexp {
						v = pyx.Fl(1.0)
					}
				}
				perArm[a] = append(perArm[a], v)
			}
		}
		entry := pyx.JsonObj{}
		for _, a := range []string{"control", "treatment"} {
			var m, lo, hi float64
			if name != "reexpand_rate" {
				m, lo, hi = dbHoldoutBootstrapMean(perArm[a])
			} else {
				m, lo, hi = dbHoldoutWilson(pyx.SumN(perArm[a]...).Float(), int64(len(perArm[a])))
			}
			entry = append(entry, pyx.JsonKV{K: a, V: pyx.JsonObj{{K: "mean", V: m}, {K: "low", V: lo}, {K: "high", V: hi}}})
		}
		m, lo, hi := dbHoldoutBootstrapDiff(perArm["control"], perArm["treatment"])
		entry = append(entry, pyx.JsonKV{K: "difference", V: pyx.JsonObj{{K: "mean", V: m}, {K: "low", V: lo}, {K: "high", V: hi}}})
		metrics = append(metrics, pyx.JsonKV{K: name, V: entry})
	}
	out = quality.JsonObjSet(out, "ready", true)
	out = append(out, pyx.JsonKV{K: "metrics", V: metrics}, pyx.JsonKV{K: "interval", V: dbHoldoutConfidence})
	return out
}

type dbHoldoutArmRow struct {
	arm string
	dbHoldoutRow
}

// dbHoldoutSessions is _sessions(db_path): present=false is its None (no
// holdout table); ok=false is the (sqlite3.Error, OSError, ValueError) the
// caller reports as an unreadable ledger.
func dbHoldoutSessions(db *platform.SqlDB) (rows []dbHoldoutArmRow, present, ok bool) {
	names, err := db.Query("SELECT name FROM sqlite_master WHERE type='table'")
	if err != nil {
		return nil, false, false
	}
	tables := map[string]bool{}
	for _, r := range names {
		if s, isStr := r[0].(string); isStr {
			tables[s] = true
		}
	}
	if !tables["holdout_sessions"] {
		return nil, false, true
	}
	if !tables["session_log"] {
		return nil, true, true
	}
	reexpanded := map[string]bool{}
	if tables["savings_events"] {
		rs, err := db.Query("SELECT DISTINCT session_uuid FROM savings_events " +
			"WHERE event_type = 'tool_archive_reexpand' AND session_uuid IS NOT NULL")
		if err != nil {
			return nil, true, false
		}
		for _, r := range rs {
			reexpanded[dbHoldoutKey(r[0])] = true
		}
	}
	rs, err := db.Query("SELECT h.arm, h.session_uuid, MAX(COALESCE(s.api_calls, 0)), " +
		"MAX(COALESCE(s.input_tokens, 0) + COALESCE(s.output_tokens, 0)) " +
		"FROM holdout_sessions h JOIN session_log s ON s.session_uuid = h.session_uuid " +
		"WHERE COALESCE(s.is_sidechain, 0) = 0 AND h.arm IN ('control', 'treatment') " +
		"GROUP BY h.arm, h.session_uuid")
	if err != nil {
		return nil, true, false
	}
	for _, r := range rs {
		arm, isStr := r[0].(string)
		if !isStr {
			pyx.PtQFail("db_small_holdout_arm_not_str")
		}
		calls, okC := dbHoldoutInt(r[2])
		tokens, okT := dbHoldoutInt(r[3])
		if !okC || !okT {
			return nil, true, false // int() raised ValueError
		}
		rows = append(rows, dbHoldoutArmRow{arm, dbHoldoutRow{calls, tokens, reexpanded[dbHoldoutKey(r[1])]}})
	}
	return rows, true, true
}

// dbHoldoutKey keys session_uuid values (set membership in Python).
func dbHoldoutKey(v any) string {
	if f, isF := v.(float64); isF {
		if f == float64(int64(f)) {
			pyx.PtQFail("db_small_holdout_float_key")
		}
		return "f" + pyx.FloatStr(f)
	}
	return dbSmallSQLKey(v)
}

// dbHoldoutInt is int(v) of a MAX(...) value; ok=false where int() raises ValueError.
func dbHoldoutInt(v any) (int64, bool) {
	switch x := v.(type) {
	case int64:
		return x, true
	case float64:
		if x != x {
			return 0, false
		}
		if math.IsInf(x, 0) {
			pyx.PtQFail("db_small_holdout_int_of_inf") // OverflowError escapes collect
		}
		return pyx.TruncInt(x), true
	case string:
		if !pyx.PtQASCII(x) {
			pyx.PtQFail("db_small_holdout_int_of_non_ascii")
		}
		return platform.PyParseIntStr(x)
	}
	pyx.PtQFail("db_small_holdout_int_of_other") // None / bytes: TypeError escapes
	return 0, false
}

// ---- statistics -----------------------------------------------------------------------

// dbHoldoutQuantile is _quantile(sorted_values, q).
func dbHoldoutQuantile(sv []float64, q float64) float64 {
	pos := float64(q * float64(len(sv)-1))
	lo, hi := int(math.Floor(pos)), int(math.Ceil(pos))
	return sv[lo] + float64((sv[hi]-sv[lo])*(pos-float64(lo)))
}

// dbHoldoutMeanOf is sum(values) / n.
func dbHoldoutMeanOf(values []pyx.Num) float64 {
	return pyx.DivN(pyx.SumN(values...), pyx.I(int64(len(values)))).F
}

// dbHoldoutBootstrapMean is bootstrap_mean(values) with the defaults.
func dbHoldoutBootstrapMean(values []pyx.Num) (float64, float64, float64) {
	rng := newDbPyRandom(dbHoldoutSeed)
	n := len(values)
	means := make([]float64, 0, dbHoldoutResamples)
	draw := make([]pyx.Num, n)
	for i := 0; i < dbHoldoutResamples; i++ {
		for j := range draw {
			draw[j] = values[rng.randbelow(uint32(n))]
		}
		means = append(means, dbHoldoutMeanOf(draw))
	}
	sort.Float64s(means)
	tail := (1.0 - dbHoldoutConfidence) / 2.0
	return dbHoldoutMeanOf(values), dbHoldoutQuantile(means, tail), dbHoldoutQuantile(means, 1.0-tail)
}

// dbHoldoutBootstrapDiff is bootstrap_diff(control, treatment) with the defaults.
func dbHoldoutBootstrapDiff(control, treatment []pyx.Num) (float64, float64, float64) {
	rng := newDbPyRandom(dbHoldoutSeed)
	nc, nt := len(control), len(treatment)
	diffs := make([]float64, 0, dbHoldoutResamples)
	dt, dc := make([]pyx.Num, nt), make([]pyx.Num, nc)
	for i := 0; i < dbHoldoutResamples; i++ {
		for j := range dt {
			dt[j] = treatment[rng.randbelow(uint32(nt))]
		}
		mt := dbHoldoutMeanOf(dt)
		for j := range dc {
			dc[j] = control[rng.randbelow(uint32(nc))]
		}
		diffs = append(diffs, mt-dbHoldoutMeanOf(dc))
	}
	sort.Float64s(diffs)
	tail := (1.0 - dbHoldoutConfidence) / 2.0
	return dbHoldoutMeanOf(treatment) - dbHoldoutMeanOf(control),
		dbHoldoutQuantile(diffs, tail), dbHoldoutQuantile(diffs, 1.0-tail)
}

// dbHoldoutWilson is wilson(k, n) with the default confidence.
func dbHoldoutWilson(k float64, n int64) (float64, float64, float64) {
	z := dbNormalInvCDF((1.0 + dbHoldoutConfidence) / 2.0)
	fn := float64(n)
	z2, point := float64(z*z), k/fn
	denom := 1.0 + z2/fn
	center := (point + z2/float64(2.0*fn)) / denom
	half := float64((z / denom) * math.Sqrt(float64(point*(1.0-point))/fn+z2/float64(float64(4.0*fn)*fn)))
	low := 0.0 // max(0.0, x) keeps 0.0 unless x > 0.0
	if x := center - half; k != 0 && x > 0.0 {
		low = x
	}
	high := 1.0 // min(1.0, x) keeps 1.0 unless x < 1.0
	if x := center + half; k != fn && x < 1.0 {
		high = x
	}
	return point, low, high
}

// dbNormalInvCDF is statistics.NormalDist().inv_cdf(p) (mu 0, sigma 1):
// Wichura's AS241, in the operation order of statistics._normal_dist_inv_cdf.
func dbNormalInvCDF(p float64) float64 {
	if p <= 0.0 || p >= 1.0 {
		pyx.PtQFail("db_small_inv_cdf_domain")
	}
	q := p - 0.5
	if math.Abs(q) <= 0.425 {
		r := 0.180625 - float64(q*q)
		num := float64(dbHorner(r, 2.5090809287301226727e+3, 3.3430575583588128105e+4, 6.7265770927008700853e+4,
			4.5921953931549871457e+4, 1.3731693765509461125e+4, 1.9715909503065514427e+3,
			1.3314166789178437745e+2, 3.3871328727963666080e+0) * q)
		den := dbHorner(r, 5.2264952788528545610e+3, 2.8729085735721942674e+4, 3.9307895800092710610e+4,
			2.1213794301586595867e+4, 5.3941960214247511077e+3, 6.8718700749205790830e+2,
			4.2313330701600911252e+1, 1.0)
		return 0.0 + float64((num/den)*1.0)
	}
	r := p
	if q > 0.0 {
		r = 1.0 - p
	}
	r = math.Sqrt(-math.Log(r))
	var num, den float64
	if r <= 5.0 {
		r = r - 1.6
		num = dbHorner(r, 7.74545014278341407640e-04, 2.27238449892691845833e-02, 2.41780725177450611770e-01,
			1.27045825245236838258e+00, 3.64784832476320460504e+00, 5.76949722146069140550e+00,
			4.63033784615654529590e+00, 1.42343711074968357734e+00)
		den = dbHorner(r, 1.05075007164441684324e-09, 5.47593808499534494600e-04, 1.51986665636164571966e-02,
			1.48103976427480074590e-01, 6.89767334985100004550e-01, 1.67638483018380384940e+00,
			2.05319162663775882187e+00, 1.0)
	} else {
		r = r - 5.0
		num = dbHorner(r, 2.01033439929228813265e-07, 2.71155556874348757815e-05, 1.24266094738807843860e-03,
			2.65321895265761230930e-02, 2.96560571828504891230e-01, 1.78482653991729133580e+00,
			5.46378491116411436990e+00, 6.65790464350110377720e+00)
		den = dbHorner(r, 2.04426310338993978564e-15, 1.42151175831644588870e-07, 1.84631831751005468180e-05,
			7.86869131145613259100e-04, 1.48753612908506148525e-02, 1.36929880922735805310e-01,
			5.99832206555887937690e-01, 1.0)
	}
	x := num / den
	if q < 0.0 {
		x = -x
	}
	return 0.0 + float64(x*1.0)
}

// dbHorner is (((c0*r + c1)*r + c2)...)*r + cn with every product rounded
// on its own (the float64 conversions forbid a fused multiply-add).
func dbHorner(r float64, cs ...float64) float64 {
	acc := cs[0]
	for _, c := range cs[1:] {
		acc = float64(acc*r) + c
	}
	return acc
}

// ---- random.Random ------------------------------------------------------------------

// dbPyRandom is CPython's random.Random: MT19937 (_randommodule.c).
type dbPyRandom struct {
	mt  [624]uint32
	mti int
}

// newDbPyRandom is random.Random(seed) for a non-negative int seed below 2**32.
func newDbPyRandom(seed uint32) *dbPyRandom {
	r := &dbPyRandom{}
	r.initByArray([]uint32{seed})
	return r
}

func (r *dbPyRandom) initGenrand(s uint32) {
	r.mt[0] = s
	for i := 1; i < 624; i++ {
		r.mt[i] = 1812433253*(r.mt[i-1]^(r.mt[i-1]>>30)) + uint32(i)
	}
	r.mti = 624
}

func (r *dbPyRandom) initByArray(key []uint32) {
	r.initGenrand(19650218)
	i, j := 1, 0
	k := max(624, len(key))
	for ; k > 0; k-- {
		r.mt[i] = (r.mt[i] ^ ((r.mt[i-1] ^ (r.mt[i-1] >> 30)) * 1664525)) + key[j] + uint32(j)
		i++
		j++
		if i >= 624 {
			r.mt[0] = r.mt[623]
			i = 1
		}
		if j >= len(key) {
			j = 0
		}
	}
	for k = 623; k > 0; k-- {
		r.mt[i] = (r.mt[i] ^ ((r.mt[i-1] ^ (r.mt[i-1] >> 30)) * 1566083941)) - uint32(i)
		i++
		if i >= 624 {
			r.mt[0] = r.mt[623]
			i = 1
		}
	}
	r.mt[0] = 0x80000000
}

func (r *dbPyRandom) genrand() uint32 {
	mag01 := [2]uint32{0, 0x9908b0df}
	if r.mti >= 624 {
		kk := 0
		for ; kk < 624-397; kk++ {
			y := (r.mt[kk] & 0x80000000) | (r.mt[kk+1] & 0x7fffffff)
			r.mt[kk] = r.mt[kk+397] ^ (y >> 1) ^ mag01[y&1]
		}
		for ; kk < 623; kk++ {
			y := (r.mt[kk] & 0x80000000) | (r.mt[kk+1] & 0x7fffffff)
			r.mt[kk] = r.mt[kk+(397-624)] ^ (y >> 1) ^ mag01[y&1]
		}
		y := (r.mt[623] & 0x80000000) | (r.mt[0] & 0x7fffffff)
		r.mt[623] = r.mt[396] ^ (y >> 1) ^ mag01[y&1]
		r.mti = 0
	}
	y := r.mt[r.mti]
	r.mti++
	y ^= y >> 11
	y ^= (y << 7) & 0x9d2c5680
	y ^= (y << 15) & 0xefc60000
	y ^= y >> 18
	return y
}

// randbelow is randrange(n) (_randbelow_with_getrandbits) for 0 < n < 2**32.
func (r *dbPyRandom) randbelow(n uint32) int {
	if n == 0 {
		pyx.PtQFail("db_small_randrange_empty")
	}
	k := 0
	for v := n; v > 0; v >>= 1 {
		k++
	}
	for {
		x := r.genrand() >> (32 - k)
		if x < n {
			return int(x)
		}
	}
}
