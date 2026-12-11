//go:build windows

package advice

import (
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	settingspkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// avSettingsLock is `with facade._settings_lock(user_initiated=True) as acquired`.
func avSettingsLock(c *settingspkg.SsCtx) (release func(), ok bool) {
	l := platform.NewPtLeaseOS(filepath.Join(filepath.Dir(settingspkg.SsSettingsPath(c)), ".settings.lease"), 2.0, false)
	l.ReclaimReleased = true
	if !l.Acquire() {
		return nil, false
	}
	return l.Release, true
}

// avCompactApply is autocompact_advice.apply_item(facade, item, before_write).
func avCompactApply(x *analytics.AvCtx, item pyx.JsonObj, beforeWrite func(pyx.JsonObj)) pyx.JsonObj {
	fail := pyx.JsonObj{{K: "ok", V: false}}
	target, model := pyx.PtQGet(item, "target", nil), pyx.PtQGet(item, "model", nil)
	n, isNum := pyx.PtQNumOf(target)
	m, isStr := model.(string)
	if !isNum || n.Float() != analytics.AvRecommendedWindow || !isStr || m == "" {
		return fail
	}
	release, ok := avSettingsLock(x.C)
	if !ok {
		return fail
	}
	defer release()
	identity := settingspkg.SsSettingsFileIdentity(settingspkg.SsSettingsPath(x.C))
	settings, ok := settingspkg.SsSettingsReadForWrite(x.C)
	if !ok {
		return fail
	}
	models, _ := pyx.PtQGet(settings, "modelSettings", nil).(pyx.JsonObj)
	modelSettings, isDict := pyx.PtQGet(models, m, nil).(pyx.JsonObj)
	_, hasKey := pyx.JsonObjGet(modelSettings, "autoCompactWindow")
	perModel := isDict && hasKey
	container := settings
	if perModel {
		container = modelSettings
	}
	previous, existed := pyx.JsonObjGet(container, "autoCompactWindow")
	var recModel any
	if perModel {
		recModel = m
	}
	receipt := pyx.JsonObj{{K: "ok", V: true}, {K: "before", V: previous}, {K: "before_exists", V: existed}, {K: "after", V: target}, {K: "model", V: recModel}}
	if beforeWrite != nil {
		beforeWrite(receipt)
	}
	if perModel {
		modelSettings = quality.JsonObjSet(modelSettings, "autoCompactWindow", target)
		models = quality.JsonObjSet(models, m, modelSettings)
		settings = quality.JsonObjSet(settings, "modelSettings", models)
	} else {
		settings = quality.JsonObjSet(settings, "autoCompactWindow", target)
	}
	if !settingspkg.SsWriteSettingsLocked(x.C, settings, false, &identity) {
		return fail
	}
	return receipt
}

// avCompactUndo is autocompact_advice.undo_item(facade, receipt).
func avCompactUndo(x *analytics.AvCtx, receipt pyx.JsonObj) bool {
	release, ok := avSettingsLock(x.C)
	if !ok {
		return false
	}
	defer release()
	identity := settingspkg.SsSettingsFileIdentity(settingspkg.SsSettingsPath(x.C))
	settings, ok := settingspkg.SsSettingsReadForWrite(x.C)
	if !ok {
		return false
	}
	model := pyx.PtQGet(receipt, "model", nil)
	var container pyx.JsonObj
	var models pyx.JsonObj
	var key string
	if model != nil {
		models, _ = pyx.PtQGet(settings, "modelSettings", nil).(pyx.JsonObj)
		k, isStr := model.(string)
		if !isStr {
			pyx.PtQFail("receipt model that is not a str")
		}
		key = k
		c, isDict := pyx.PtQGet(models, k, nil).(pyx.JsonObj)
		if !isDict {
			return false
		}
		container = c
	} else {
		container = settings
	}
	if !settingspkg.SsPyEqual(pyx.PtQGet(container, "autoCompactWindow", nil), pyx.PtQGet(receipt, "after", nil)) {
		return false
	}
	beforeExists := pyx.PtQTruthy(pyx.PtQGet(receipt, "before_exists", nil))
	if beforeExists {
		before, has := pyx.JsonObjGet(receipt, "before")
		if !has {
			analytics.AvRaise("KeyError")
		}
		container = quality.JsonObjSet(container, "autoCompactWindow", before)
	} else {
		container = settingspkg.SsObjDel(container, "autoCompactWindow")
	}
	if model != nil {
		models = quality.JsonObjSet(models, key, container)
		settings = quality.JsonObjSet(settings, "modelSettings", models)
	} else {
		settings = container
	}
	if model == nil && !beforeExists {
		return settingspkg.SsMisc2WriteLocked(x.C, settings, "autoCompactWindow", &identity)
	}
	return settingspkg.SsWriteSettingsLocked(x.C, settings, false, &identity)
}

// avColdSetMode is cold_guard._set_mode(facade, mode).
func avColdSetMode(x *analytics.AvCtx, mode string) {
	x.C.WriteConfigFlag("cold_guard_mode", mode)
	if v, _ := x.C.ReadConfigFlag("cold_guard_mode", nil).(string); v != mode {
		analytics.AvRaise("OSError")
	}
}

// avColdApply is cold_guard.apply_item(facade, item).
func avColdApply(x *analytics.AvCtx) pyx.JsonObj {
	previous := analytics.AvColdConfigured(x)
	avColdSetMode(x, "ask")
	return pyx.JsonObj{{K: "ok", V: true}, {K: "before", V: previous}, {K: "after", V: "ask"}}
}

// avColdUndo is cold_guard.undo_item(facade, receipt).
func avColdUndo(x *analytics.AvCtx, receipt pyx.JsonObj) bool {
	before := pyx.PtQGet(receipt, "before", nil)
	if !analytics.AvIsColdMode(before) || !settingspkg.SsPyEqual(analytics.AvColdConfigured(x), pyx.PtQGet(receipt, "after", nil)) {
		return false
	}
	avColdSetMode(x, before.(string))
	return true
}

// avKwSetFlag is keepwarm_auto._set_flag(facade, enabled): the previous value.
func avKwSetFlag(x *analytics.AvCtx, enabled bool) any {
	previous := x.C.ReadConfigFlag("keepwarm_auto", false)
	x.C.WriteConfigFlag("keepwarm_auto", enabled)
	if v, ok := x.C.ReadConfigFlag("keepwarm_auto", nil).(bool); !ok || v != enabled {
		analytics.AvRaise("OSError")
	}
	return previous
}

// avKwApply is keepwarm_auto.apply_item(facade, item).
func avKwApply(x *analytics.AvCtx, item pyx.JsonObj) pyx.JsonObj {
	if pyx.PtQGet(item, "id", nil) != "keepwarm_auto:on" {
		analytics.AvRaise("ValueError")
	}
	previous := avKwSetFlag(x, true)
	return pyx.JsonObj{{K: "ok", V: true}, {K: "before", V: previous}, {K: "after", V: true}}
}

// avKwUndo is keepwarm_auto.undo_item(facade, receipt).
func avKwUndo(x *analytics.AvCtx, receipt pyx.JsonObj) bool {
	// `flag is not receipt.get('after')`: the same bool, or both None.
	same := func(a, b any) bool {
		if a == nil && b == nil {
			return true
		}
		ab, ok1 := a.(bool)
		bb, ok2 := b.(bool)
		return ok1 && ok2 && ab == bb
	}
	if !analytics.AvIsTrue(pyx.PtQGet(receipt, "ok", nil)) || !same(x.C.ReadConfigFlag("keepwarm_auto", false), pyx.PtQGet(receipt, "after", nil)) {
		return false
	}
	before, isBool := pyx.PtQGet(receipt, "before", nil).(bool)
	if !isBool {
		before = false
	}
	avKwSetFlag(x, before)
	return true
}
