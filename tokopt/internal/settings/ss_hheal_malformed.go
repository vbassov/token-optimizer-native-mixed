package settings

// ss_hheal_malformed.go: the malformed-hook heal (lifecycle.
// _fix_malformed_hook_commands 3217 = hook_heal.heal_settings, plan_removals,
// _write_bound, _resolved, _read_settings_at) and the stale plugin path
// rewrite's write half (lifecycle._fix_stale_settings_paths 2877-2961 with
// hook_provenance.record_rewrites).

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssHHealPlan is plan_removals' result.
type ssHHealPlan struct {
	newHooks pyx.JsonObj
	removed  int
	kept     []SsHHealCtx
	unproven []ssHHealUnprovenEntry
}

// ssHHealPlanRemovals is hook_heal.plan_removals(settings, prov); nil when
// settings has no non-empty hooks map.
func ssHHealPlanRemovals(settings pyx.JsonObj, p *ssHHealProv) *ssHHealPlan {
	hooks, isObj := pyx.PtQGet(settings, "hooks", nil).(pyx.JsonObj)
	if !isObj || len(hooks) == 0 {
		return nil
	}
	plan := &ssHHealPlan{newHooks: pyx.JsonObj{}}
	for _, ev := range hooks {
		groups, isList := ev.V.([]any)
		if !isList {
			plan.newHooks = append(plan.newHooks, ev)
			continue
		}
		var newGroups []any
		for _, g := range groups {
			grp, isObj := g.(pyx.JsonObj)
			var entries []any
			ok := false
			if isObj {
				entries, ok = pyx.PtQGet(grp, "hooks", []any{}).([]any)
			}
			if !ok {
				newGroups = append(newGroups, g)
				continue
			}
			var kept []any
			for _, h := range entries {
				hook, isHook := h.(pyx.JsonObj)
				if !isHook {
					kept = append(kept, h)
					continue
				}
				switch p.VerdictEntry(ev.K, grp, hook) {
				case ssHHealRemove:
					plan.removed++
					continue
				case SsHHealUnproven:
					cmd, _ := pyx.PtQGet(hook, "command", "").(string)
					plan.unproven = append(plan.unproven, ssHHealUnprovenEntry{ev.K, cmd})
				}
				if x, ok := SsHHealEntryContext(ev.K, grp, hook); ok {
					plan.kept = append(plan.kept, x)
				}
				kept = append(kept, hook)
			}
			if len(kept) > 0 {
				newGroups = append(newGroups, quality.JsonObjSet(SsObjCopy(grp), "hooks", kept))
			}
		}
		if len(newGroups) > 0 {
			plan.newHooks = append(plan.newHooks, pyx.JsonKV{K: ev.K, V: newGroups})
		}
	}
	return plan
}

// ssHHealReadSettingsAt is hook_heal._read_settings_at(dest) (nil = None).
func ssHHealReadSettingsAt(dest string) pyx.JsonObj {
	f := platform.PtQReadJSON(dest, true)
	if f.State != platform.JsonFileOK {
		return nil
	}
	d, _ := f.V.(pyx.JsonObj)
	return d
}

func ssHHealSameDest(c *SsCtx, dest string) bool {
	return SsHHealPyLower(SsResolveLoose(SsSettingsPath(c))) == SsHHealPyLower(dest)
}

// ssHHealWriteBound is hook_heal._write_bound(facade, dest, prov).
func ssHHealWriteBound(c *SsCtx, dest string, p *ssHHealProv) (int, *ssHHealPlan) {
	release, acquired := ssHHealSettingsLease(c)
	if !acquired {
		return 0, nil
	}
	defer release()
	if !ssHHealSameDest(c, dest) {
		return 0, nil
	}
	identity := SsSettingsFileIdentity(dest)
	fresh := ssHHealReadSettingsAt(dest)
	if fresh == nil {
		return 0, nil
	}
	plan := ssHHealPlanRemovals(fresh, p)
	if plan == nil || plan.removed == 0 || !ssHHealSameDest(c, dest) {
		return 0, plan
	}
	ns := quality.JsonObjSet(SsObjCopy(fresh), "hooks", plan.newHooks)
	if !SsWriteSettingsLocked(c, ns, false, &identity) {
		return 0, plan
	}
	return plan.removed, plan
}

// ssHHealFixMalformed is _fix_malformed_hook_commands() (hook_heal.heal_settings).
func ssHHealFixMalformed(c *SsCtx) int {
	sp := SsSettingsPath(c)
	if !quality.PtQExists(sp) {
		return 0 // _read_settings_at: FileNotFoundError
	}
	dest := SsResolveLoose(sp)
	current := ssHHealReadSettingsAt(dest)
	if current == nil {
		return 0
	}
	p := SsHHealNewProv(c, dest)
	plan := ssHHealPlanRemovals(current, p)
	if plan == nil {
		return 0
	}
	removed := 0
	if plan.removed > 0 {
		// The ledger's hand-offs are decided before settings.json is written.
		p.prepare(plan.unproven)
		var fresh *ssHHealPlan
		removed, fresh = ssHHealWriteBound(c, dest, p)
		if fresh != nil {
			plan = fresh
		}
	}
	p.finish(plan.kept, plan.unproven)
	if removed == 0 {
		return 0
	}
	c.WriteConfigFlag("last_hook_heal_check", json.Number("0"))
	// Script installs need the current hooks back now; plugin installs get
	// them from hooks.json. A hand-off in there is safe: with the throttle at
	// 0, Python's heal block re-provisions on the rerun.
	inst, err := SsPluginInstalled(c)
	if err != nil {
		return 0 // the exception escapes heal_settings; caught there
	}
	if !inst && SsHSetSetupAllHooks(c).Failed {
		// Python appends its error text; this line only reaches the diagnostics log.
		c.Warn("  [Token Optimizer] Warning: hook re-provisioning failed after cleanup: setup_all_hooks\n")
	}
	return removed
}

// ssHHealStaleRewrite is the rewrite half of _fix_stale_settings_paths
// (Windows): text is json.dumps(settings), norm its "\\"->"/" form, current
// the running root with forward slashes.
func ssHHealStaleRewrite(c *SsCtx, settings pyx.JsonObj, text, norm, current string) int {
	stale := map[string]bool{}
	for _, m := range pyx.ReFindAll(ssStaleRootRe(), norm) {
		root, _, _, _ := pyx.PyreGroup(m, 1)
		if root != current {
			stale[root] = true
		}
	}
	if len(stale) == 0 {
		return 0
	}
	roots := make([]string, 0, len(stale))
	for r := range stale {
		roots = append(roots, r)
	}
	sort.Strings(roots) // Python iterates a set (hash order)
	replacement := strings.ReplaceAll(ssInstallRoot(c), `\`, `\\`)
	newText := text
	for _, r := range roots {
		newText = strings.ReplaceAll(newText, strings.ReplaceAll(r, "/", `\\`), replacement)
	}
	if newText == text {
		return 0
	}
	v, ok := ssJSONLoads(newText)
	if !ok {
		return 0
	}
	ns, isObj := v.(pyx.JsonObj)
	if !isObj {
		return 0 // _write_settings_atomic on a non-dict raises: caught
	}
	prov, ctxs := ssHHealRewritesPlan(c, settings, ns)
	if !SsWriteSettingsAtomic(c, ns) {
		return 0
	}
	ssHHealRewritesCommit(c, prov, ctxs, "fix_stale_settings_paths")
	return len(stale)
}
