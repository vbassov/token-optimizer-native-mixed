package prompt

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
)

const fdConsentLogName = "consent_diagnostics.log"

const fdConsentLogCap = 256 * 1024

// fdConsentDiag is _consent_log_diagnostics for an unexpected error (best
// effort; the file lives in the snapshot dir, capped like run.py's).
func fdConsentDiag(why string) {
	snap, ok := platform.PtSnapshotDir()
	if !ok || snap == "" {
		return
	}
	p := filepath.Join(snap, fdConsentLogName)
	if os.MkdirAll(filepath.Dir(p), 0o777) != nil {
		return
	}
	_ = platform.PtAppendLog(p, []byte("[Token Optimizer] _check_consent unexpected error, failing open: "+why+"\n"),
		0o666, fdConsentLogCap) // rotated at the cap (pt_logrotate.go)
}

// FdConsent is run.py's _check_consent: false only for an explicit opt-out.
// It also performs the backfill run.py does: a v5 welcome without the
// enterprise flag writes enterprise_consent_shown=true into config.json.
func FdConsent() (allowed bool) {
	defer func() {
		if r := recover(); r != nil {
			fdConsentDiag("panic")
			allowed = true
		}
	}()
	home, ok := platform.UserHome()
	if !ok {
		fdConsentDiag("no home directory")
		return true
	}
	configPath := ""
	if pd := os.Getenv("CLAUDE_PLUGIN_DATA"); pd != "" {
		if !strings.HasPrefix(platform.ResolveLoose(pd), home) {
			return true // outside home: skip (fail open)
		}
		// Python imports plugin_env from the plugin tree; here the resolver is
		// always present, so a foreign value always falls to the legacy chain.
		if ch, ok := platform.ClaudeHome(); ok {
			if id := analytics.FdPluginDataIdentity(ch); id != "" {
				configPath = filepath.Join(id, "config", "config.json")
			}
		}
	}
	if configPath == "" {
		dir, err := platform.ClaudeConfigDir()
		if errors.Is(err, platform.ErrConfigDirUnexpandable) {
			fdConsentDiag("CLAUDE_CONFIG_DIR could not be expanded")
			return true
		}
		if dir != "" {
			configPath = filepath.Join(dir, "token-optimizer", "config.json")
		} else {
			configPath = filepath.Join(home, ".claude", "token-optimizer", "config.json")
		}
	}
	if !platform.IsFileFollow(configPath) && !platform.IsDirFollow(configPath) {
		return true // missing
	}
	if platform.IsSymlink(configPath) {
		return true
	}
	st, err := os.Stat(configPath)
	if err != nil || !st.Mode().IsRegular() {
		return true // open() raises OSError
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		return true
	}
	if !utf8.Valid(data) {
		fdConsentDiag("config.json is not UTF-8")
		return true
	}
	v, err := pyx.JsonLoads(string(data))
	if err != nil {
		return true // JSONDecodeError (and anything deeper) fails open
	}
	cfg, isObj := v.(pyx.JsonObj)
	if !isObj {
		fdConsentDiag("config.json is not an object")
		return true
	}
	ent, hasEnt := pyx.JsonObjGet(cfg, "enterprise_consent_shown")
	if hasEnt && pyx.TruthyAny(ent) {
		return true
	}
	v5, hasV5 := pyx.JsonObjGet(cfg, "v5_welcome_shown")
	if hasV5 && pyx.TruthyAny(v5) && !hasEnt {
		// Backfill: existing users who saw the v5 welcome consented implicitly.
		cfg = quality.JsonObjSet(cfg, "enterprise_consent_shown", true)
		fdWriteConsentBackfill(configPath, cfg)
		return true
	}
	if !hasEnt && !hasV5 {
		return true // flags absent: the SessionStart race window, not an opt-out
	}
	return false
}

// fdWriteConsentBackfill is run.py's atomic json.dump(config, indent=2) +
// os.replace (text mode on Windows: CRLF, no trailing newline). Never fails.
func fdWriteConsentBackfill(configPath string, cfg pyx.JsonObj) {
	_ = platform.WriteStringAtomic(configPath, strings.ReplaceAll(quality.JsonDumpsIndent(cfg, true), "\n", "\r\n"), 0o600)
}
