package main

// col_tstream_windows.go: transcript_stream.records / open_transcript
// (skills/token-optimizer/scripts/_measure/transcript_stream.py:16-41, 68-154,
// 166-222) for transcripts over LARGE_BYTES. Python never reads such a file
// directly: each open_transcript call first advances a durable index in
// <snapshot>/transcript-index.db (at most PASS_BYTES and PASS_SECONDS per
// call, conversation records only, a few bulky fields dropped), then yields
// the records indexed so far, each re-encoded as
// json.dumps(record, ensure_ascii=False, separators=(",", ":")) + "\n".
// A long session is therefore counted over several collects, as the index
// catches up. quality.ColTSOpenIndexed reproduces that pass and that line stream
// (rows are streamed, not held in memory), so the readers that take a
// transcript reader run unchanged over it.
//
// Differences kept small on purpose:
//   - a line whose bytes are not UTF-8 counts as a skipped record. Python
//     decodes json.loads(bytes) with surrogatepass, so raw surrogate bytes in
//     a dropped field (toolUseResult...) would still be stored; Claude Code
//     never writes such bytes (lone surrogates come escaped, which is exact).
//   - a line json.detect_encoding reads as UTF-16/32 (a NUL in its first two
//     bytes, a UTF-16/32 BOM) counts as skipped; Python decodes it with that
//     codec, which gives a record only for a UTF-16 line inside a UTF-8 file.
//   - nesting deeper than the shared JSON parser judges (200 levels) hands
//     off: the depth of Python's RecursionError is not knowable here.

import (
	"bufio"
	"io"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// ---- the cursor ------------------------------------------------------------------------

// colTSOpenRaw is transcript_stream.binary_lines(path) for a file over
// LARGE_BYTES: one records(path, raw=True) pass (binary_lines keeps no memo),
// then each stored record text plus "\n". err != nil where records raises.
func colTSOpenRaw(path string) (io.ReadCloser, error) {
	key, ok := quality.ColTSKey(path)
	if !ok {
		return nil, quality.ErrColTSResolve
	}
	db, _, _, err := quality.ColTSRecordsPass(key)
	if err != nil {
		return nil, err
	}
	r, err := quality.ColTSRows(db, key)
	if err != nil {
		return nil, err
	}
	r.(*quality.ColTSReader).Raw = true
	return r, nil
}

// colTSEachLine yields every "\n"-terminated line of r (the last one may lack
// it), with no length limit: _indexed_lines yields every record.
func colTSEachLine(r io.Reader, yield func(line []byte)) error {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			big := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = br.ReadSlice('\n')
				big = append(big, line...)
			}
			line = big
		}
		if len(line) > 0 {
			yield(line)
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
