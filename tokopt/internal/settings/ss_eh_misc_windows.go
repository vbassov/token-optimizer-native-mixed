//go:build windows

package settings

import (
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var SsMiscNow = time.Now // time.time()

// SsMiscExists is Path.exists() (symlinks followed).
func SsMiscExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// SsStructuralIntervalS is structural_ledger.SNAPSHOT_INTERVAL_S.
const SsStructuralIntervalS = 6 * 3600

// SsStructuralLastEpoch is last_history_epoch(dir): (epoch, not None, ok);
// ok=false where session_start_tick's except swallows an error.
func SsStructuralLastEpoch(path string) (float64, bool, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false, true // _read_jsonl's OSError: no rows
	}
	if !utf8.Valid(data) {
		return 0, false, false // UnicodeDecodeError escapes _read_jsonl
	}
	var last any
	have := false
	for _, line := range splitLinesUniversal(string(data)) {
		line = pyx.StripSpace(line)
		if line == "" {
			continue
		}
		v, err := pyx.JsonLoads(line)
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("structural history line this port cannot judge")
		}
		if err != nil {
			continue
		}
		last, have = v, true
	}
	if !have {
		return 0, false, true
	}
	row, isObj := last.(pyx.JsonObj)
	if !isObj {
		return 0, false, false // rows[-1].get: AttributeError
	}
	ts, _ := pyx.JsonObjGet(row, "ts")
	return SsStructuralToEpoch(ts)
}

var ssISORe = pyx.LazyRe(`^(\d{4})-(\d{2})-(\d{2})[T ](\d{2}):(\d{2}):(\d{2})(?:\.(\d{1,6}))?(?:([+-])(\d{2}):(\d{2}))?$`)

// SsStructuralToEpoch is structural_ledger.to_epoch(ts): (epoch, not None, ok).
func SsStructuralToEpoch(ts any) (float64, bool, bool) {
	switch x := ts.(type) {
	case nil:
		return 0, false, true
	case []any, pyx.JsonObj:
		return 0, false, true // str(container) is no ISO date: ValueError -> None
	case string:
		s := strings.ReplaceAll(x, "Z", "+00:00")
		m := ssISORe().FindStringSubmatch(s)
		if m == nil {
			pyx.PtQFail("structural history ts this port does not parse")
		}
		atoi := func(t string) int {
			n := 0
			for _, ch := range t {
				n = n*10 + int(ch-'0')
			}
			return n
		}
		us := 0
		if m[7] != "" {
			frac := m[7] + strings.Repeat("0", 6-len(m[7]))
			us = atoi(frac)
		}
		loc := time.UTC
		if m[8] != "" {
			if atoi(m[10]) > 59 {
				pyx.PtQFail("structural history ts with an offset minute past 59")
			}
			if atoi(m[9]) > 23 {
				return 0, false, true // offset not strictly inside a day: ValueError -> None
			}
			off := atoi(m[9])*3600 + atoi(m[10])*60
			if m[8] == "-" {
				off = -off
			}
			loc = time.FixedZone("", off)
		}
		mo, d, h, mi, sec := atoi(m[2]), atoi(m[3]), atoi(m[4]), atoi(m[5]), atoi(m[6])
		if atoi(m[1]) < 1 || mo < 1 || mo > 12 || d < 1 || d > 31 || h > 23 || mi > 59 || sec > 59 {
			return 0, false, true // ValueError -> None
		}
		t := time.Date(atoi(m[1]), time.Month(mo), d, h, mi, sec, us*1000, loc)
		if t.Day() != d {
			return 0, false, true // day out of range for month
		}
		return float64(t.UnixMicro()) / 1e6, true, true
	}
	f, st := pyx.FloatAny(ts) // int / float / bool
	if st != pyx.FloatOK {
		pyx.PtQFail("structural history ts of an unexpected type")
	}
	return f, true, true
}

// splitLinesUniversal is iterating a text-mode file: lines split at \n,
// \r and \r\n (the terminators are dropped; strip() would drop them anyway).
func splitLinesUniversal(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.Split(s, "\n")
}
