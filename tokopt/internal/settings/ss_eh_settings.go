package settings

// ss_eh_settings.go: the settings.json blocks of lifecycle.run_ensure_health
// (4755): self_heal, cleanup_period, hook_heal, stale_paths,
// statusline_stable, statusline_dangling, malformed_hooks, quality_bar. Each
// keeps its Python try/except: the stderr notice on the same condition, the
// rest swallowed. A repair this port does not reproduce hands off (pyx.Fail).

import (
	"encoding/json"
	"math"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	SsEHRegister("self_heal", ssEHSelfHeal)
	SsEHRegister("cleanup_period", ssEHCleanupPeriod)
	SsEHRegister("hook_heal", ssEHHookHeal)
	SsEHRegister("stale_paths", ssEHStalePaths)
	SsEHRegister("statusline_stable", ssEHStatuslineStable)
	SsEHRegister("statusline_dangling", ssEHStatuslineDangling)
	SsEHRegister("malformed_hooks", ssEHMalformedHooks)
	SsEHRegister("quality_bar", SsEHQualityBar)
}

// ssEHSelfHeal: `try: _maybe_self_heal_settings() except Exception: pass`.
func ssEHSelfHeal(c *SsCtx) {
	platform.CatchAs[SsHealAbort](func() { ssMaybeSelfHealSettings(c) })
}

// ssCleanupPeriodSet in config.json says that cleanupPeriodDays was in
// settings.json at some session start, whoever put it there.
const ssCleanupPeriodSet = "cleanup_period_set"

// ssEHCleanupPeriod sets cleanupPeriodDays=99999 once (not lean). From then on
// the key is the user's: removed or changed, it stays so. The flag is stored
// before the setting, so a flag that cannot be stored never lets it come back.
func ssEHCleanupPeriod(c *SsCtx) {
	if c.Lean {
		return
	}
	data, ok := SsSettingsReadForWrite(c)
	if !ok || len(data) == 0 || pyx.PtQTruthy(c.ReadConfigFlag(ssCleanupPeriodSet, false)) {
		return
	}
	if !c.WriteConfigFlag(ssCleanupPeriodSet, true) || SsObjHas(data, "cleanupPeriodDays") {
		return
	}
	nd := quality.JsonObjSet(SsObjCopy(data), "cleanupPeriodDays", json.Number("99999"))
	if SsWriteSettingsAtomic(c, nd) {
		c.Warn("  [Token Optimizer] Set cleanupPeriodDays=99999 (preserves transcripts for trends)\n")
	} else {
		c.WriteConfigFlag(ssCleanupPeriodSet, false) // not set yet: the next session tries again
		c.Warn("  [Token Optimizer] cleanupPeriodDays was not changed (settings.json locked or refused).\n")
	}
}

// ssPyIntOrZero is int(v or 0); ok=false where Python raises, or for a damaged
// value (past int64, non-ASCII digits): the block ends there.
func ssPyIntOrZero(v any) (int64, bool) {
	if !pyx.PtQTruthy(v) {
		return 0, true
	}
	switch x := v.(type) {
	case bool:
		return 1, true
	case json.Number:
		if pyx.NumberIsInt(x) {
			n, err := strconv.ParseInt(pyx.IntRepr(x), 10, 64)
			if err != nil {
				return 0, false
			}
			return n, true
		}
		f := pyx.FloatOf(x)
		if math.IsNaN(f) || math.Abs(f) > 9e18 {
			return 0, false
		}
		return int64(f), true
	case float64:
		return 0, false // NaN / inf
	case string:
		n, valid, sure := pyx.IntStr(x)
		return n, valid && sure
	}
	return 0, false
}

// ssEHHookHeal: the 24h hook heal (not lean).
func ssEHHookHeal(c *SsCtx) {
	if c.Lean {
		return
	}
	last, ok := ssPyIntOrZero(c.ReadConfigFlag("last_hook_heal_check", json.Number("0")))
	if !ok {
		return
	}
	now := time.Now().Unix()
	if now-last <= 86400 {
		return
	}
	ssFossilProbe(c)
	installed, err := SsPluginInstalled(c)
	if err != nil {
		return
	}
	if !installed {
		// _should_skip_self_heal_hooks + setup_all_hooks (script installs): ss_hset.go.
		ssHSetHookHealScript(c, now)
		return
	}
	removed, err := ssCleanupDuplicatePluginHooks(c)
	if err != nil {
		return
	}
	if removed > 0 {
		c.Warn("  [Token Optimizer] Removed " + pyx.Itoa(removed) + " duplicate hook(s) from settings.json. Restart to apply.\n")
	}
	c.WriteConfigFlag("last_hook_heal_check", json.Number(strconv.FormatInt(now, 10)))
}

func ssEHStalePaths(c *SsCtx) {
	if n := ssFixStaleSettingsPaths(c); n > 0 {
		c.Warn("  [Token Optimizer] Fixed " + pyx.Itoa(n) + " stale plugin path(s) in settings.json\n")
	}
}

func ssEHStatuslineStable(c *SsCtx) {
	did, err := ssMigrateStatuslineToStable(c)
	if err != nil {
		c.Warn("  [Token Optimizer] statusLine path migration failed: " + err.Error() + "\n")
		return
	}
	if did {
		c.Warn("  [Token Optimizer] Migrated statusLine to stable path\n")
	}
}

func ssEHStatuslineDangling(c *SsCtx) {
	if ssHealDanglingStatusline(c) {
		c.Warn("  [Token Optimizer] Re-pointed a statusLine that ran a missing statusline.js\n")
	}
}

func ssEHMalformedHooks(c *SsCtx) {
	if n := ssFixMalformedHookCommands(c); n > 0 {
		c.Warn("  [Token Optimizer] Removed " + pyx.Itoa(n) + " malformed hook(s) from settings.json. Restart to apply.\n")
	}
}

// SsEHQualityBar: the quality bar statusLine / cache-hook self-heal (not
// lean). setup_quality_bar runs natively (ss_qbar.go).
func SsEHQualityBar(c *SsCtx) {
	if c.Lean {
		return
	}
	fail := func(err error) {
		c.Warn("  [Token Optimizer] quality bar setup failed: " + err.Error() + "\n")
	}
	disabled := c.ReadConfigFlag("quality_bar_disabled", false)
	isPlugin := SsIsRunningFromPluginCache(c)
	if !isPlugin {
		inst, err := SsPluginInstalled(c)
		if err != nil {
			fail(err)
			return
		}
		isPlugin = inst
	}
	sp := SsSettingsPath(c)
	if pyx.PtQTruthy(disabled) || !SsIsRegular(sp) {
		return
	}
	f := platform.ReadJSONOrSkip(sp, false)
	switch f.State {
	case platform.JsonFileReadError, platform.JsonFileNotRegular, platform.JSONFileMissing:
		fail(ssPyExc{"[Errno 13] Permission denied: '" + sp + "'"})
		return
	case platform.JsonFileBadUTF8, platform.JsonFileBadJSON:
		return // settings = None: skipped silently
	}
	settings, isObj := f.V.(pyx.Dict)
	if !isObj {
		return
	}
	hasStatusline := pyx.PtQTruthy(pyx.DictGetOr(settings, "statusLine", nil))
	if isPlugin {
		if !hasStatusline {
			ssQBarEHPlugin(c, fail) // setup_quality_bar(quiet=True) + the "enabled" notice (ss_qbar.go)
		}
		return
	}
	slv := pyx.DictGetOr(settings, "statusLine", nil)
	if !pyx.PtQTruthy(slv) {
		slv = pyx.Dict{}
	}
	sl, isObj := slv.(pyx.Dict)
	if !isObj {
		fail(ssNoAttr(slv, "get"))
		return
	}
	cmd := pyx.DictGetOr(sl, "command", "")
	if !pyx.PtQTruthy(cmd) {
		cmd = ""
	}
	ours := SsStatuslineCmdIsOurs(cmd)
	hv := pyx.DictGetOr(settings, "hooks", pyx.Dict{})
	hooks, isObj := hv.(pyx.Dict)
	if !isObj {
		fail(ssNoAttr(hv, "get"))
		return
	}
	present, err := SsQualityCacheHookPresent(pyx.DictGetOr(hooks, "UserPromptSubmit", []any{}))
	if err != nil {
		fail(ssPyExc{"'" + ssPyTypeName(pyx.DictGetOr(hooks, "UserPromptSubmit", nil)) + "' object is not iterable"})
		return
	}
	if hasStatusline && !ours && present {
		ssQBarEHRestore(c, fail) // notice + setup_quality_bar(force=True, quiet=True)
		return
	}
	if !hasStatusline || !present {
		ssQBarEHSetup(c, fail) // setup_quality_bar(quiet=True)
	}
}
