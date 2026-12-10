package main

// ss_misc2_routing.go: routing_default._trims_recorded(f) for a trims ledger
// that holds records: bool(structural_ledger.load_trims(data_dir)), True when
// it raises. load_trims_from either raises or keeps a trim as soon as one
// trim row reaches a parseable ts, so the answer does not depend on the row
// order:
//
//	a non-dict row (r.get: AttributeError)                       True
//	a "void" row with a truthy unhashable batch (set: TypeError) True
//	a "close" row with a truthy unhashable trim_id and a ts       True
//	a "trim" row: unhashable id -> True; a repeated id -> skipped;
//	  a truthy batch that is unhashable -> True, voided -> skipped;
//	  to_epoch(ts) not None -> True (kept, or int(tokens) raises)
//	nothing of the above                                          False

// ssMisc2Hashable is the set key of a decoded JSON scalar; ok=false for a
// list / dict (unhashable). Numbers and bools hand off (1 == 1.0 == True
// share a hash: not reproduced).
func ssMisc2Hashable(v any) (string, bool) {
	switch x := v.(type) {
	case []any, jsonObj, map[string]any:
		return "", false
	case nil:
		return "n", true
	case string:
		return "s" + x, true
	}
	ptQFail("trims ledger id or batch that is a number")
	return "", false
}

// ssMisc2TrimsAny is bool(load_trims_from(rows)) with an exception counted True.
func ssMisc2TrimsAny(rows []any) bool {
	objs := make([]jsonObj, 0, len(rows))
	for _, r := range rows {
		o, ok := r.(jsonObj)
		if !ok {
			return true
		}
		objs = append(objs, o)
	}
	kind := func(o jsonObj) string {
		k, _ := jsonObjGet(o, "kind")
		s, _ := k.(string)
		return s
	}
	voided := map[string]bool{}
	for _, o := range objs {
		if b, _ := jsonObjGet(o, "batch"); kind(o) == "void" && ptQTruthy(b) {
			key, ok := ssMisc2Hashable(b)
			if !ok {
				return true
			}
			voided[key] = true
		}
	}
	for _, o := range objs {
		if tid, _ := jsonObjGet(o, "trim_id"); kind(o) == "close" && ptQTruthy(tid) {
			ts, _ := jsonObjGet(o, "ts")
			if _, has, _ := ssStructuralToEpoch(ts); has {
				if _, ok := ssMisc2Hashable(tid); !ok {
					return true
				}
			}
		}
	}
	seen := map[string]bool{}
	for _, o := range objs {
		if kind(o) != "trim" {
			continue
		}
		id, _ := jsonObjGet(o, "id")
		key, ok := ssMisc2Hashable(id)
		if !ok {
			return true
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if b, _ := jsonObjGet(o, "batch"); ptQTruthy(b) {
			bk, ok := ssMisc2Hashable(b)
			if !ok {
				return true
			}
			if voided[bk] {
				continue
			}
		}
		ts, _ := jsonObjGet(o, "ts")
		if _, has, _ := ssStructuralToEpoch(ts); has {
			return true
		}
	}
	return false
}
