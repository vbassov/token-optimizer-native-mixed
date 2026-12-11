package quality

// pt_quality_ckpt_restore.go: quality_checkpoint.restore(f, checkpoint), the
// resume point of the quality parser (pt_quality_parse.go).
//
// A checkpoint is a cache of a full parse written by save. Any shape this
// reader does not expect (an older format, a damaged cache file) means "no
// checkpoint": the transcript is parsed from the start, as Python's restore
// does on KeyError / TypeError / ValueError. That gives the same result, only
// slower, so nothing here needs to skip the tick.

import (
	"encoding/json"
	"errors"
	"strconv"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ptQCkDec reads one checkpoint. The first shape problem is kept in err;
// the reads after it return zero values and the result is dropped.
type ptQCkDec struct{ err error }

func (d *ptQCkDec) fail(why string) {
	if d.err == nil {
		d.err = errors.New(why)
	}
}

func (d *ptQCkDec) i64(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case json.Number:
		if pyx.NumberIsInt(x) {
			if n, err := strconv.ParseInt(string(x), 10, 64); err == nil {
				return n
			}
		}
	}
	d.fail("checkpoint value that is not an int")
	return 0
}

func (d *ptQCkDec) str(v any, what string) string {
	s, ok := v.(string)
	if !ok {
		d.fail("checkpoint " + what + " that is not a str")
	}
	return s
}

func (d *ptQCkDec) list(v any, what string) []any {
	l, ok := v.([]any)
	if !ok {
		d.fail("checkpoint " + what + " that is not a list")
	}
	return l
}

func (d *ptQCkDec) obj(v any, what string) pyx.JsonObj {
	o, ok := v.(pyx.JsonObj)
	if !ok {
		d.fail("checkpoint " + what + " that is not a dict")
	}
	return o
}

func (d *ptQCkDec) flag(v any, what string) bool {
	b, ok := v.(bool)
	if !ok {
		d.fail("checkpoint " + what + " that is not a bool")
	}
	return b
}

// ptQCkKeys: o holds keys in this order, plus at most extra keys after them.
func ptQCkKeys(o pyx.JsonObj, keys []string, extra int) bool {
	if len(o) < len(keys) || len(o) > len(keys)+extra {
		return false
	}
	for i, k := range keys {
		if o[i].K != k {
			return false
		}
	}
	return true
}

// restore is quality_checkpoint.restore(f, checkpoint): the tracker state
// and the offset to go on from, or false ("seek(0), return None"): parse from
// the start.
func (t *ptQTranscript) restore(cp any) (*ptQRec, int64, bool) {
	c, ok := cp.(pyx.JsonObj)
	if !ok {
		return nil, 0, false // TypeError on checkpoint['offset']
	}
	d := &ptQCkDec{}
	offV, ok := pyx.JsonObjGet(c, "offset")
	if !ok {
		return nil, 0, false // KeyError
	}
	offset := d.i64(offV)
	if d.err != nil || offset < 0 || offset > t.size {
		return nil, 0, false
	}
	for _, k := range []string{"device", "inode"} {
		v, ok := pyx.JsonObjGet(c, k)
		if !ok {
			return nil, 0, false
		}
		want := t.dev
		if k == "inode" {
			want = t.ino
		}
		if n, isInt := ptQBigOf(v); !isInt || n.Cmp(want) != 0 {
			return nil, 0, false // st_dev != checkpoint['device'] (a non-int is unequal too)
		}
	}
	anchor, ok := pyx.JsonObjGet(c, "anchor")
	if !ok {
		return nil, 0, false
	}
	if s, isStr := anchor.(string); !isStr || s != t.anchor(offset) {
		return nil, 0, false
	}
	recV, ok := pyx.JsonObjGet(c, "rec")
	if !ok {
		return nil, 0, false
	}
	r := d.rec(recV)
	if d.err != nil {
		return nil, 0, false
	}
	return r, offset, true
}

// ptQCkValues are the parser values save stores next to the tracker.
type ptQCkValues struct {
	idx, compactions, toolCalls int64
	model, firstTS, lastTS      any // None or str
	cwd                         string
}

// ptQCkValuesOf reads them; false: the checkpoint is not used.
func ptQCkValuesOf(c pyx.JsonObj) (ptQCkValues, bool) {
	d := &ptQCkDec{}
	get := func(k string) any {
		v, ok := pyx.JsonObjGet(c, k)
		if !ok {
			d.fail("checkpoint without " + k)
		}
		return v
	}
	v := ptQCkValues{idx: d.i64(get("idx")), compactions: d.i64(get("compactions")), toolCalls: d.i64(get("tool_calls")),
		model: get("model"), firstTS: get("first_ts"), lastTS: get("last_ts"), cwd: d.str(get("cwd"), "cwd")}
	for _, s := range []any{v.model, v.firstTS, v.lastTS} {
		if _, isStr := s.(string); s != nil && !isStr {
			d.fail("checkpoint model or timestamp that is not a str")
		}
	}
	return v, d.err == nil
}

var ptQRecKeys = []string{"pending", "completed", "seg", "seg_completed", "seg_issued", "recent_sigs", "latest_sig",
	"read_versions", "versions", "boundaries", "open", "notices", "hookseen"}

// rec rebuilds the tracker from its JSON snapshot, re-linking the calls that
// appear in several collections (key (id, line), first wins).
func (d *ptQCkDec) rec(v any) *ptQRec {
	o, ok := v.(pyx.JsonObj)
	if !ok || !ptQCkKeys(o, ptQRecKeys, 0) {
		d.fail("checkpoint rec of an unexpected shape")
		return nil
	}
	r := newPtQRec()
	calls := map[string]*ptQCall{}
	link := func(v any) *ptQCall {
		c := d.call(v)
		if c == nil {
			return nil // d.err is set: the tracker is dropped
		}
		key := c.id + "\x00" + strconv.FormatInt(c.line, 10)
		if known, ok := calls[key]; ok {
			return known
		}
		calls[key] = c
		return c
	}
	for _, kv := range d.obj(o[0].V, "pending") {
		r.pending.set(kv.K, link(kv.V))
	}
	comp := d.list(o[1].V, "completed")
	if len(comp) > ptQCompletedMaxLen {
		comp = comp[len(comp)-ptQCompletedMaxLen:]
	}
	for _, c := range comp {
		r.completed = append(r.completed, link(c))
	}
	r.seg, r.segCompleted, r.segIssued = d.i64(o[2].V), d.i64(o[3].V), d.i64(o[4].V)
	sigs := d.list(o[5].V, "recent_sigs")
	if len(sigs) > ptQRecentSigsLen {
		sigs = sigs[len(sigs)-ptQRecentSigsLen:]
	}
	for _, s := range sigs {
		r.recentSigs = append(r.recentSigs, d.str(s, "sig"))
	}
	for _, kv := range d.obj(o[6].V, "latest_sig") {
		r.latestSig.set(kv.K, link(kv.V))
	}
	for i, m := range []*ptQOMap[int64]{r.readVersions, r.versions} {
		for _, kv := range d.obj(o[7+i].V, "versions") {
			m.set(kv.K, d.i64(kv.V))
		}
	}
	for _, b := range d.list(o[9].V, "boundaries") {
		r.boundaries = append(r.boundaries, d.obj(b, "boundary"))
	}
	if o[10].V != nil {
		r.open = d.open(o[10].V, link)
	}
	for _, n := range d.list(o[11].V, "notices") {
		nd, ok := n.(pyx.JsonObj)
		if !ok || !ptQCkKeys(nd, []string{"seg", "kind", "line"}, 0) {
			d.fail("checkpoint notice of an unexpected shape")
			continue
		}
		r.notices = append(r.notices, ptQNotice{d.i64(nd[0].V), d.str(nd[1].V, "notice kind"), d.i64(nd[2].V)})
	}
	for _, h := range d.list(o[12].V, "hookseen") {
		l, ok := h.([]any)
		if !ok || len(l) < 2 {
			d.fail("checkpoint hookseen item of an unexpected shape")
			continue
		}
		key := []any{d.str(l[0], "hookseen kind")}
		for _, x := range l[1:] {
			key = append(key, d.i64(x))
		}
		r.hookAdd(key)
	}
	return r
}

var ptQCallKeys = []string{"id", "line", "seg", "ts", "name", "sig", "edit_version", "test_runner", "read",
	"reread", "reread_unchanged", "repeat", "repeat_after_error", "expand", "result_line", "result_ts",
	"error", "shell_nonzero"}

func (d *ptQCkDec) call(v any) *ptQCall {
	o, ok := v.(pyx.JsonObj)
	if !ok || !ptQCkKeys(o, ptQCallKeys, 1) {
		d.fail("checkpoint call of an unexpected shape")
		return nil
	}
	c := &ptQCall{id: d.str(o[0].V, "call id"), line: d.i64(o[1].V), seg: d.i64(o[2].V), ts: o[3].V,
		name: d.str(o[4].V, "call name"), sig: d.str(o[5].V, "call sig"), editVersion: d.i64(o[6].V)}
	c.testRunner = d.flag(o[7].V, "test_runner")
	c.read, c.reread, c.rereadUnchanged = d.i64(o[8].V), d.i64(o[9].V), d.i64(o[10].V)
	c.repeat, c.repeatAfterError, c.expand = d.i64(o[11].V), d.i64(o[12].V), d.i64(o[13].V)
	if o[14].V != nil {
		c.resultLine = d.i64(o[14].V)
	}
	c.resultTS = o[15].V
	c.errorN, c.shellNonzero = d.i64(o[16].V), d.i64(o[17].V)
	if len(o) > len(ptQCallKeys) {
		if o[18].K != "test_error_edited" || o[18].V != true {
			d.fail("checkpoint call of an unexpected shape")
		}
		c.testErrorEdited = true
	}
	return c
}

var ptQOpenKeys = []string{"boundary_id", "ordinal", "line", "ts", "trigger", "pre_tokens", "post_tokens",
	"host_version", "model", "pre_seg", "pre_seg_calls", "pre_tail", "post_seg_calls", "post_calls",
	"restore_transcript", "restore_line", "capture_notice", "window_data"}

func (d *ptQCkDec) open(v any, link func(any) *ptQCall) *ptQOpen {
	o, ok := v.(pyx.JsonObj)
	if !ok || !ptQCkKeys(o, ptQOpenKeys, 0) {
		d.fail("checkpoint open boundary of an unexpected shape")
		return nil
	}
	if o[8].V != nil {
		d.str(o[8].V, "model")
	}
	list := func(v any) []*ptQCall {
		l := d.list(v, "boundary calls")
		out := make([]*ptQCall, len(l))
		for i, c := range l {
			out[i] = link(c)
		}
		return out
	}
	var restoreLine any
	if o[15].V != nil {
		restoreLine = d.i64(o[15].V)
	}
	return &ptQOpen{boundaryID: d.str(o[0].V, "boundary_id"), ordinal: d.i64(o[1].V), line: d.i64(o[2].V), ts: o[3].V,
		trigger: o[4].V, preTokens: o[5].V, postTokens: o[6].V, hostVersion: o[7].V, model: o[8].V,
		preSeg: d.i64(o[9].V), preSegCalls: d.i64(o[10].V), preTail: list(o[11].V),
		postSegCalls: d.i64(o[12].V), postCalls: list(o[13].V), restoreTranscript: d.flag(o[14].V, "boundary flag"),
		restoreLine: restoreLine, captureNotice: d.flag(o[16].V, "boundary flag"), windowData: d.flag(o[17].V, "boundary flag")}
}
