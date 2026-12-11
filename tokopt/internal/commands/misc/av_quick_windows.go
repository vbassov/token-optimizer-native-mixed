//go:build windows

package cmdmisc

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/sessionstart"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	qualitypkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// AvFmtWindow is _fmt_context_window(size).
func AvFmtWindow(size int64) string {
	if size >= 1_000_000 {
		prec := 1
		if size%1_000_000 == 0 {
			prec = 0
		}
		return analytics.DbDetectFixed(float64(size)/1_000_000, prec) + "M"
	}
	return analytics.DbPlanItoa(size/1000) + "K"
}

// AvAutoSnapshot is _auto_snapshot: kept for drift detection, never fails.
func AvAutoSnapshot(x *analytics.AvCtx, comps, totals pyx.Dict, window int64) {
	dir := filepath.Join(x.C.Snap, "auto-snapshots")
	if os.MkdirAll(dir, 0o777) != nil {
		return
	}
	now := time.Now()
	stamp := now.Format("2006-01-02T15:04:05")
	if us := now.Nanosecond() / 1000; us != 0 {
		stamp += fmt.Sprintf(".%06d", us)
	}
	get := func(comp, key string, def any) any {
		d, _ := pyx.DictGetOr(comps, comp, nil).(pyx.Dict)
		return pyx.DictGetOr(d, key, def)
	}
	var claudeMD int64
	for _, kv := range comps {
		if d, _ := kv.V.(pyx.Dict); strings.HasPrefix(kv.K, "claude_md") && pyx.PtQTruthy(pyx.DictGetOr(d, "exists", nil)) {
			claudeMD += AvInt(d, "tokens")
		}
	}
	snap := pyx.Dict{
		{K: "timestamp", V: stamp},
		{K: "context_window", V: window},
		{K: "total_overhead", V: pyx.DictGetOr(totals, "estimated_total", nil)},
		{K: "controllable_tokens", V: pyx.DictGetOr(totals, "controllable_tokens", nil)},
		{K: "fixed_tokens", V: pyx.DictGetOr(totals, "fixed_tokens", nil)},
		{K: "skill_count", V: get("skills", "count", int64(0))},
		{K: "skill_tokens", V: get("skills", "tokens", int64(0))},
		{K: "mcp_server_count", V: get("mcp_tools", "count", int64(0))},
		{K: "mcp_tokens", V: get("mcp_tools", "tokens", int64(0))},
		{K: "claude_md_tokens", V: claudeMD},
		{K: "memory_md_tokens", V: get("memory_md", "tokens", int64(0))},
		{K: "memory_md_lines", V: get("memory_md", "lines", int64(0))},
		{K: "memory_md_scope", V: get("memory_md", "scope", "file")},
		{K: "memory_md_truncated", V: pyx.PtQTruthy(get("memory_md", "truncated", nil))},
	}
	old := sessionstart.MiscGlob(dir, "snap_", ".json")
	sort.Slice(old, func(i, j int) bool { return strings.ToLower(old[i]) < strings.ToLower(old[j]) })
	if len(old) >= 30 {
		for _, p := range old[:len(old)-29] {
			if os.Remove(p) != nil {
				return
			}
		}
	}
	body := strings.ReplaceAll(qualitypkg.JsonDumpsIndent(snap, true), "\n", settings.SsStructFdopenNL)
	_ = os.WriteFile(filepath.Join(dir, "snap_"+now.Format("20060102_150405")+".json"), []byte(body), 0o600)
}
