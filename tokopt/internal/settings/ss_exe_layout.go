package settings

// ss_exe_layout.go: the SessionStart heal for the binary's move from its 6.0.x
// folder (platform.LegacyExeRel) to <root>/tokopt/bin (platform.PluginExeRel).
// A settings.json string that names this install's binary in the old folder
// (a smart-compact hook, a hook line a script install copied, a user's own
// line or permission) would start a missing file, or an old binary that stands
// down: it is re-pointed through the same snapshot, lease and atomic write as
// the other settings heals, and recorded in the provenance ledger when the old
// line was proven ours.
//
// Only the roots of this install are rewritten: the hook's plugin root and
// the install root (normally the same tree, the one the running binary was
// released with). A line naming an older version folder is first moved to
// this root by stale_paths, which runs just before (in either spelling,
// ss_hheal_malformed.go ssHHealStaleRewrite). A front-door copy that
// names the binary as "$D/<former folder>/..." behind D="<root>" is replaced
// whole by the script install's hook heal (ss_hset.go).

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() { SsEHRegister("exe_layout", ssEHExeLayout) }

func ssEHExeLayout(c *SsCtx) {
	if n := SsHealExeLayout(c); n > 0 {
		c.Warn("  [Token Optimizer] Re-pointed " + pyx.Itoa(n) + " path(s) in settings.json to the binary's new folder (tokopt/bin)\n")
	}
}

// ssExeLayoutRoots are the plugin root and the install root, as given and
// resolved, without duplicates.
func ssExeLayoutRoots(c *SsCtx) []string {
	seen := map[string]bool{}
	var roots []string
	for _, r := range []string{c.Plan.Root, ssInstallRoot(c)} {
		if r == "" {
			continue
		}
		spellings := []string{r}
		if real, ok := platform.ResolveExisting(r); ok {
			spellings = append(spellings, real)
		}
		for _, s := range spellings {
			s = strings.TrimRight(s, `\/`)
			if key := strings.ToLower(s); s != "" && !seen[key] {
				seen[key] = true
				roots = append(roots, s)
			}
		}
	}
	return roots
}

// ssExeLayoutPat is one old binary path below a root: the root, a separator,
// then tail (platform.LegacyBinDirRel and the binary's current or former name).
type ssExeLayoutPat struct{ root, tail string }

// ssExeLayoutPats are the old binary paths below roots, longest root first so
// a root that is a prefix of another never cuts into it.
func ssExeLayoutPats(roots []string) []ssExeLayoutPat {
	sorted := append([]string(nil), roots...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	var pats []ssExeLayoutPat
	for _, root := range sorted {
		for _, name := range []string{"tokopt.exe", platform.LegacyBinName + ".exe"} {
			pats = append(pats, ssExeLayoutPat{root, platform.LegacyBinDirRel + "/" + name})
		}
	}
	return pats
}

// ssPathRuneEq compares two path characters as Windows does: "\" and "/"
// alike, letters without regard to case.
func ssPathRuneEq(a, b rune) bool {
	if a == b {
		return true
	}
	if (a == '\\' || a == '/') && (b == '\\' || b == '/') {
		return true
	}
	return strings.EqualFold(string(a), string(b))
}

// ssPathPrefix reports whether s starts with pat under ssPathRuneEq, and the
// length in bytes of s that matched.
func ssPathPrefix(s, pat string) (int, bool) {
	i := 0
	for _, pr := range pat {
		if i >= len(s) {
			return 0, false
		}
		sr, w := utf8.DecodeRuneInString(s[i:])
		if !ssPathRuneEq(sr, pr) {
			return 0, false
		}
		i += w
	}
	return i, true
}

// ssExeLayoutRewriteStr re-points, in one decoded settings.json string, every
// path in pats to platform.PluginExeRel. The root keeps its spelling as found
// and the new part takes the separator that follows the root. It returns the
// new string and the count.
func ssExeLayoutRewriteStr(s string, pats []ssExeLayoutPat) (string, int) {
	var b strings.Builder
	n, last := 0, 0
	for i := 0; i < len(s); {
		matched := false
		for _, p := range pats {
			rn, ok := ssPathPrefix(s[i:], p.root)
			if !ok || i+rn >= len(s) || (s[i+rn] != '\\' && s[i+rn] != '/') {
				continue
			}
			sep := s[i+rn : i+rn+1]
			tn, ok := ssPathPrefix(s[i+rn+1:], p.tail)
			if !ok {
				continue
			}
			b.WriteString(s[last : i+rn+1])
			b.WriteString(strings.ReplaceAll(platform.PluginExeRel, "/", sep))
			i += rn + 1 + tn
			last = i
			n++
			matched = true
			break
		}
		if !matched {
			_, w := utf8.DecodeRuneInString(s[i:])
			i += w
		}
	}
	if n == 0 {
		return s, 0
	}
	b.WriteString(s[last:])
	return b.String(), n
}

// ssExeLayoutRewrite re-points every string of the decoded settings value v
// (object keys included) with ssExeLayoutRewriteStr. It returns a copy and
// the count; v is not changed.
func ssExeLayoutRewrite(v any, pats []ssExeLayoutPat) (any, int) {
	switch x := v.(type) {
	case string:
		return ssExeLayoutRewriteStr(x, pats)
	case []any:
		out := make([]any, len(x))
		n := 0
		for i, e := range x {
			var k int
			out[i], k = ssExeLayoutRewrite(e, pats)
			n += k
		}
		return out, n
	case pyx.Dict:
		out := make(pyx.Dict, len(x))
		n := 0
		for i, it := range x {
			key, kn := ssExeLayoutRewriteStr(it.K, pats)
			val, vn := ssExeLayoutRewrite(it.V, pats)
			out[i] = pyx.DictItem{K: key, V: val}
			n += kn + vn
		}
		return out, n
	}
	return v, 0
}

// SsHealExeLayout rewrites settings.json once there is something to re-point;
// it returns how many paths it re-pointed (0: nothing, or the write was refused).
func SsHealExeLayout(c *SsCtx) int {
	settings, ok := SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return 0
	}
	v, n := ssExeLayoutRewrite(settings, ssExeLayoutPats(ssExeLayoutRoots(c)))
	if n == 0 {
		return 0
	}
	ns, isObj := v.(pyx.Dict)
	if !isObj {
		return 0
	}
	prov, ctxs := ssHHealRewritesPlan(c, settings, ns)
	if !SsWriteSettingsAtomic(c, ns) {
		return 0
	}
	ssHHealRewritesCommit(c, prov, ctxs, "exe_layout")
	return n
}
