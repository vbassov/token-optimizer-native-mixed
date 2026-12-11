//go:build windows

package keepwarm

import (
	"math"
	"math/big"
	"os"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

// snapshot is mod_action_booking._snapshot(facade, event, sid).
func (c *DkModCtx) Snapshot(ev pyx.JsonObj, sid string) pyx.JsonObj {
	tpv, has := pyx.JsonObjGet(ev, "transcript_path")
	if !has {
		DkModRaise("KeyError")
	}
	tp, isS := tpv.(string)
	if !isS {
		DkModRaise("TypeError") // Path(non-str)
	}
	p := DkModTranscriptPath(tp)
	sizeV, has := pyx.JsonObjGet(ev, "byte_size")
	if !has {
		DkModRaise("KeyError")
	}
	mtV, has := pyx.JsonObjGet(ev, "transcript_mtime")
	if !has {
		DkModRaise("KeyError")
	}
	mtime := DkModFloat(mtV)
	if p.Name != sid+".jsonl" || platform.IsSymlink(p.Str) {
		DkModRaise("ValueError")
	}
	size, isInt := DkModPyInt(sizeV)
	if !isInt || size <= 0 || !DkModFinite64(mtime) {
		DkModRaise("ValueError")
	}
	st, err := os.Stat(p.Str)
	if err != nil {
		DkModRaiseOS(err, false)
	}
	if !st.Mode().IsRegular() || st.Size() != size || math.Abs(dkModMtime(st)-mtime) > 0.001 {
		DkModRaise("ValueError") // transcript changed
	}
	dev, ino := dkModFileID(p.Str)
	usage, model, last, found := c.LastUsage(p.Str)
	if !found || !pyx.PtQTruthy(model) || !c.IsPriced(model) {
		DkModRaise("ValueError") // model unpriced
	}
	ttl := DkModTTL(usage)
	if ttl == "unknown" && pyx.PtQTruthy(pyx.PtQGet(ev, "auto", nil)) {
		if measured, lastModel := c.kwStatusBarState(p.Str); measured != "" && DkModStrIs(model, lastModel) {
			ttl = measured
		}
	}
	var lastTurn any
	if ep := quality.KeepwarmEpoch(c.E.Env, last); ep != nil {
		lastTurn = *ep
	}
	return pyx.JsonObj{{K: "path", V: p.Str}, {K: "byte_size", V: sizeV}, {K: "mtime", V: mtime},
		{K: "device", V: pyx.JsonRaw(dev.String())}, {K: "inode", V: pyx.JsonRaw(ino.String())}, {K: "model", V: model},
		{K: "ttl", V: ttl}, {K: "prefix", V: dkModPrefix(usage)}, {K: "last_turn", V: lastTurn}}
}

// DkModStillUsable is mod_action_booking._snapshot_still_usable(snapshot).
func DkModStillUsable(snap pyx.JsonObj) bool {
	pv, has := pyx.JsonObjGet(snap, "path")
	if !has {
		return false
	}
	ps, isS := pv.(string)
	if !isS {
		return false
	}
	p := DkModTranscriptPath(ps)
	st, err := os.Stat(p.Str)
	if err != nil {
		return false
	}
	if platform.IsSymlink(p.Str) || !st.Mode().IsRegular() {
		return false
	}
	dev, ino := dkModFileID(p.Str)
	dv, has1 := pyx.JsonObjGet(snap, "device")
	iv, has2 := pyx.JsonObjGet(snap, "inode")
	if !has1 || !has2 || !DkModEq(dev, dv) || !DkModEq(ino, iv) {
		return false
	}
	bv, has := pyx.JsonObjGet(snap, "byte_size")
	if !has {
		return false
	}
	bn, isN := DkModNumOf(bv)
	if !isN {
		return false // TypeError
	}
	cmp, ordered := DkModCmpN(DkModN{R: new(big.Rat).SetInt64(st.Size())}, bn)
	if !ordered || cmp < 0 {
		return false
	}
	if cmp > 0 {
		return true
	}
	mv, has := pyx.JsonObjGet(snap, "mtime")
	if !has {
		return false
	}
	mn, isN := DkModNumOf(mv)
	if !isN {
		return false
	}
	return math.Abs(dkModMtime(st)-dkModFloatN(mn)) <= 0.001
}

// DkModSet is dict(d, key=value): an existing key keeps its place.
func DkModSet(d pyx.JsonObj, k string, v any) pyx.JsonObj {
	for i := range d {
		if d[i].K == k {
			d[i].V = v
			return d
		}
	}
	return append(d, pyx.JsonKV{K: k, V: v})
}

// dkModSplat is [*v]: the items of a list, the characters of a str, the keys
// of a dict; anything else raises TypeError.
func dkModSplat(v any) []any {
	out, ok := DkModItems(v)
	if !ok {
		DkModRaise("TypeError")
	}
	return out
}

// DkModItems is [*v], ok=false where it raises TypeError.
func DkModItems(v any) ([]any, bool) {
	var out []any
	switch x := v.(type) {
	case []any:
		out = append(out, x...)
	case string:
		for _, r := range x {
			out = append(out, string(r))
		}
	case pyx.JsonObj:
		for _, kv := range x {
			out = append(out, kv.K)
		}
	default:
		return nil, false
	}
	return out, true
}
