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
// this root by stale_paths, which runs just before. A front-door copy that
// names the binary as "$D/<former folder>/..." behind D="<root>" is replaced
// whole by the script install's hook heal (ss_hset.go).

import (
	"sort"
	"strings"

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
			if s != "" && !seen[s] {
				seen[s] = true
				roots = append(roots, s)
			}
		}
	}
	return roots
}

// ssExeLayoutRewrite re-points, in the JSON text of settings.json, every path
// below one of roots that names the binary in platform.LegacyBinDirRel (under its
// current or former name) to platform.PluginExeRel, keeping the path's separator: "\\"
// (an escaped backslash) or "/". It returns the new text and the count.
func ssExeLayoutRewrite(text string, roots []string) (string, int) {
	// Longest first: a root that is a prefix of another never cuts into it.
	sorted := append([]string(nil), roots...)
	sort.SliceStable(sorted, func(i, j int) bool { return len(sorted[i]) > len(sorted[j]) })
	n := 0
	for _, root := range sorted {
		for _, sep := range []string{`\\`, "/"} {
			base := strings.NewReplacer(`\`, sep, "/", sep).Replace(root) + sep
			to := base + strings.ReplaceAll(platform.PluginExeRel, "/", sep)
			dir := base + strings.ReplaceAll(platform.LegacyBinDirRel, "/", sep) + sep
			for _, name := range []string{"tokopt.exe", platform.LegacyBinName + ".exe"} {
				from := dir + name
				if k := strings.Count(text, from); k > 0 {
					n += k
					text = strings.ReplaceAll(text, from, to)
				}
			}
		}
	}
	return text, n
}

// SsHealExeLayout rewrites settings.json once there is something to re-point;
// it returns how many paths it re-pointed (0: nothing, or the write was refused).
func SsHealExeLayout(c *SsCtx) int {
	settings, ok := SsSettingsReadForWrite(c)
	if !ok || len(settings) == 0 {
		return 0
	}
	text := pyx.JsonDumps(settings, true, false)
	if !strings.Contains(strings.ReplaceAll(text, `\\`, "/"), "/"+platform.LegacyBinDirRel+"/") {
		return 0
	}
	newText, n := ssExeLayoutRewrite(text, ssExeLayoutRoots(c))
	if n == 0 {
		return 0
	}
	v, ok := ssJSONLoads(newText)
	if !ok {
		return 0
	}
	ns, isObj := v.(pyx.JsonObj)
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
