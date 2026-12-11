package transcript

// Python semantics for values decoded from transcript JSON.
//
// Values come from valyala/fastjson (a reusable, allocation-light parser);
// nil means "key absent". Every line is first checked with encoding/json's
// strict validator, so fastjson only ever sees valid JSON.
//
// The ports in turns.go and session.go only handle the common, well-formed
// shapes. Anything whose Python behavior is not replicated exactly here
// (numbers written as strings, lone surrogates, integers beyond 2^53,
// non-standard timestamps...) calls fb(), which abandons the native result
// for that file so Python computes it instead.

import (
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ---- datetimes ------------------------------------------------------------

// localDay is _request_local_day: dt.astimezone().strftime("%Y-%m-%d"),
// with the local offset taken from the table Python built with its own
// time.localtime (see native_compute._tz_table).
func (c *ComputeCtx) localDay(t pyx.DT) string {
	sec := pyx.DivideNearest(t.Us, 1_000_000)
	off, ok := c.offsetAt(sec)
	if !ok {
		pyx.Fb("timezone table range")
	}
	local := time.UnixMicro(t.Us + off*1_000_000).UTC()
	if local.Year() < 1000 {
		pyx.Fb("year < 1000")
	}
	return local.Format("2006-01-02")
}
