package settings

// ss_config.go: lifecycle._read_config_flag / _write_config_flag for the
// SessionStart blocks (any JSON value, not only the int the daemon pulse
// writes; the quality tick's version is pt_quality_daemon_windows.go).

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssConfigLockTimeout is _CONFIG_LOCK_TIMEOUT_S (the same 75 ms as the quality
// tick's ptQConfigLockTimeout, which lives in a Windows-only file).
const ssConfigLockTimeout = 0.075

// ConfigNotWritten is why a command could not store its setting.
const ConfigNotWritten = "config.json is busy, damaged or not writable."

// quality.ReadConfigFlag is _read_config_flag(key, default) on a local host.
func (c *SsCtx) ReadConfigFlag(key string, def any) any {
	return quality.ReadConfigFlag(c.Env, key, def)
}

// SsHookProcess marks a `tokopt hook` run; every other process is a command.
var SsHookProcess bool

// ssConfigLease is the lock around a config.json write. A hook gives up after
// 75 ms and keeps other hooks out for the reuse window. A command was asked for
// by the user, so it waits and takes over a released lease: giving up would
// drop the setting without a word.
func ssConfigLease(path string) *platform.Lease {
	if SsHookProcess {
		return platform.NewPtLeaseOS(path, ssConfigLockTimeout, true)
	}
	l := platform.NewPtLeaseOS(path, 2.0, false)
	l.ReclaimReleased = true
	return l
}

// writeConfigFlag is _write_config_flag(key, value): merge one flag into
// config.json under the config lease, via a temp file and os.replace
// (text-mode newlines: CRLF on Windows). A config.json that exists but cannot
// be read as an object is left as it is. Non-fatal on I/O errors; the result
// says whether the flag reached config.json, for the callers that must not
// report a dropped write as done (ConfigNotWritten is what they say).
func (c *SsCtx) WriteConfigFlag(key string, value any) bool {
	cfgPath := quality.ConfigPath(c.Env)
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false
	}
	if ssConfigUnchanged(cfgPath, key, value) {
		return true
	}
	l := ssConfigLease(filepath.Join(dir, ".config.lease"))
	if c.Dl != nil {
		l.Deadline = platform.LeaseDeadline(c.Dl.Remaining)
	}
	if !l.Acquire() {
		return false
	}
	defer l.Release()
	cfg, raw, ok := quality.ConfigForWrite(cfgPath)
	if !ok {
		return false
	}
	body := ssConfigText(quality.JsonObjSet(cfg, key, value))
	if raw != nil && string(raw) == body {
		return true // the file already holds these bytes: the flag is there
	}
	return platform.WriteStringAtomic(cfgPath, body, 0o600) == nil
}

// ssConfigText is config.json as _write_config_flag writes it.
func ssConfigText(cfg pyx.Dict) string {
	return strings.ReplaceAll(quality.JsonDumpsIndent(cfg, true), "\n", "\r\n") + "\r\n"
}

// ssConfigUnchanged is the compare-before-write above done before the lease:
// when config.json already holds, byte for byte, what writing key=value would
// leave there, the lease (~18 ms a prompt for quality_bar_disabled=false) is
// not taken either. Any other state takes the lease and re-reads under it,
// so a file the reader refuses is judged only there.
func ssConfigUnchanged(cfgPath, key string, value any) bool {
	f := platform.ReadJSONQuiet(cfgPath, false)
	if f.State != platform.JsonFileOK {
		return false
	}
	cfg, ok := f.V.(pyx.Dict)
	return ok && ssConfigText(quality.JsonObjSet(cfg, key, value)) == string(f.Raw)
}
