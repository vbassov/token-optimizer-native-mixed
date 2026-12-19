package dashui

import (
	"bytes"
	"io"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ReadSummary reads the bounded trailer even when the session ledger is large.
// No page content is evaluated. Older files are only accepted by tokopt next.
func ReadSummary(r io.ReaderAt, size int64, legacy bool) pyx.Dict {
	const limit = 4 << 20
	buf := make([]byte, min(size, limit))
	if _, err := r.ReadAt(buf, size-int64(len(buf))); err != nil {
		return nil
	}
	_, tail, ok := bytes.Cut(buf, []byte(SummaryMarker))
	if ok {
		raw, _, closed := bytes.Cut(tail, []byte("</script>"))
		if !closed {
			return nil
		}
		v, e := pyx.Loads(string(raw))
		if e != nil {
			return nil
		}
		d, _ := v.(pyx.Dict)
		return d
	}
	if legacy && size <= limit {
		if _, tail, ok := bytes.Cut(buf, []byte("window.__TOKEN_DATA__ = ")); ok {
			p := pyx.JSONParser{S: []rune(string(tail))}
			v, e := p.Value()
			if e == nil {
				d, _ := v.(pyx.Dict)
				return d
			}
		}
	}
	return nil
}
