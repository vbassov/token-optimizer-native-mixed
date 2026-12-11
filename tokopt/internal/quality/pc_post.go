package quality

import (
	"bytes"
	"io"
	"os"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const pcCompactTailBytes = 4 << 20 // _COMPACT_TAIL_BYTES

const pcBoundaryFreshS = 120 // _COMPACT_BOUNDARY_FRESH_S

// recentCompactBoundary is quality_archive._recent_compact_boundary(path): the
// transcript's newest compact_boundary row is under 120 s old, so the
// compaction PostCompact reports is already in the parse.
func recentCompactBoundary(e *platform.Env, path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return false
	}
	if _, err := f.Seek(max(0, size-pcCompactTailBytes), io.SeekStart); err != nil {
		return false
	}
	tail, err := io.ReadAll(f)
	if err != nil {
		return false
	}
	mark := []byte("compact_boundary")
	var row pyx.JsonObj
	found := false
	for i := bytes.LastIndex(tail, mark); i >= 0; {
		start := bytes.LastIndexByte(tail[:i], '\n') + 1
		end := len(tail)
		if j := bytes.IndexByte(tail[i:], '\n'); j >= 0 {
			end = i + j
		}
		if r, ok := pcBoundaryRow(tail[start:end]); ok {
			row, found = r, true
			break
		}
		i = bytes.LastIndex(tail[:start], mark)
	}
	if !found {
		return false
	}
	ts := KeepwarmEpoch(e, pyx.PtQGet(row, "timestamp", nil))
	if ts == nil {
		return false
	}
	age := PtQEpoch(e.Now) - *ts
	return 0 <= age && age <= pcBoundaryFreshS
}

// pcBoundaryRow is json.loads(line) being a system compact_boundary row.
func pcBoundaryRow(line []byte) (pyx.JsonObj, bool) {
	line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf")) // json.loads(bytes) detects utf-8-sig
	if !utf8.Valid(line) {
		return nil, false // json.loads(bytes) raises UnicodeDecodeError: row = None
	}
	v, err := pyx.JsonLoads(string(line))
	if err != nil {
		return nil, false
	}
	o, isObj := v.(pyx.JsonObj)
	if !isObj {
		return nil, false
	}
	if pyx.PtQGet(o, "type", nil) == "system" && pyx.PtQGet(o, "subtype", nil) == "compact_boundary" {
		return o, true
	}
	return nil, false
}
