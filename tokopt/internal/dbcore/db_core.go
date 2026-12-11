package dbcore

// db_core.go: the dashboard unit registry (dashboard-contract.md,
// sections 7 and 9). A unit session adds db_<unit>_*.go and calls DbRegister
// from init(); nothing else in the foundation has to change.

import (
	"fmt"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// DbUnit builds some keys of the data model.
type DbUnit struct {
	ID    string   // "snapshot"
	Keys  []string // output paths: "snapshot", or "savings.model_routing" for a fragment
	Deps  []string // unit IDs this unit reads through c.Result
	Build func(c *DbCtx) (pyx.JsonObj, error)
	// Build returns one pyx.JsonKV per entry of Keys, named by the path ("savings.model_routing"),
	// in Python's insertion order. A "savings." fragment may be left out when Python does
	// not set the key; a top-level key may not.
}

type DbRegistry struct {
	Units map[string]DbUnit `json:"-"`
	keys  map[string]string // path -> unit ID
}

func newDbRegistry() *DbRegistry {
	return &DbRegistry{Units: map[string]DbUnit{}, keys: map[string]string{}}
}

// dbUnits is the registry of the running binary.
var dbUnits = newDbRegistry()

// DbRegister adds a unit; a bad registration is a programming error and panics at start-up.
func DbRegister(u DbUnit) { dbUnits.add(u) }

func (r *DbRegistry) add(u DbUnit) {
	if u.ID == "" || u.ID == DbFoundationID || u.Build == nil || len(u.Keys) == 0 {
		panic("dbRegister: incomplete or reserved unit " + u.ID)
	}
	if _, dup := r.Units[u.ID]; dup {
		panic("dbRegister: duplicate unit " + u.ID)
	}
	for _, k := range u.Keys {
		if !dbUnitKeyAllowed(k) {
			panic(fmt.Sprintf("dbRegister %s: %q is not a unit key of the data model", u.ID, k))
		}
		if other, dup := r.keys[k]; dup {
			panic(fmt.Sprintf("dbRegister %s: %q already belongs to %s", u.ID, k, other))
		}
		r.keys[k] = u.ID
	}
	r.Units[u.ID] = u
}

// ids lists the registered units in a fixed order.
func (r *DbRegistry) Ids() []string {
	out := make([]string, 0, len(r.Units))
	for id := range r.Units {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// missing lists the model paths no registered unit owns: a full build needs none.
func (r *DbRegistry) Missing() []string {
	var out []string
	for _, k := range dbModelKeys {
		if k == "savings" {
			for _, s := range DbSavingsKeys {
				if _, ok := r.keys["savings."+s]; !ok {
					out = append(out, "savings."+s)
				}
			}
			continue
		}
		if _, ok := r.keys[k]; !ok && !dbFoundationKey(k) {
			out = append(out, k)
		}
	}
	return out
}

func dbUnitKeyAllowed(path string) bool {
	if sub, ok := strings.CutPrefix(path, "savings."); ok {
		return DbInList(DbSavingsKeys, sub)
	}
	// "savings" is only built from fragments, foundation keys only by db_model.go.
	return path != "savings" && !dbFoundationKey(path) && DbInList(dbModelKeys, path)
}

func DbInList(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// DbCopy is copy.deepcopy for the JSON-like values units exchange.
func DbCopy(v any) any {
	switch x := v.(type) {
	case pyx.JsonObj:
		out := make(pyx.JsonObj, len(x))
		for i, kv := range x {
			out[i] = pyx.JsonKV{K: kv.K, V: DbCopy(kv.V)}
		}
		return out
	case []any:
		if x == nil {
			return []any{}
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = DbCopy(e)
		}
		return out
	case []string:
		return append([]string{}, x...)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = DbCopy(e)
		}
		return out
	}
	return v
}

// DbGet is d.get(key) on a dict value; ok=false when v is not a dict or has no such key.
func DbGet(v any, key string) (any, bool) {
	switch x := v.(type) {
	case pyx.JsonObj:
		for _, kv := range x {
			if kv.K == key {
				return kv.V, true
			}
		}
	case map[string]any:
		e, ok := x[key]
		return e, ok
	}
	return nil, false
}
