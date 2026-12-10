package main

// ss_config.go: lifecycle._read_config_flag / _write_config_flag for the
// SessionStart blocks (any JSON value, not only the int the daemon pulse
// writes; the quality tick's version is pt_quality_daemon_windows.go).

import (
	"os"
	"path/filepath"
	"strings"
)

// ssConfigLockTimeout is _CONFIG_LOCK_TIMEOUT_S (the same 75 ms as the quality
// tick's ptQConfigLockTimeout, which lives in a Windows-only file).
const ssConfigLockTimeout = 0.075

// readConfigFlag is _read_config_flag(key, default) on a local host.
func (c *ssCtx) readConfigFlag(key string, def any) any {
	return c.env.readConfigFlag(key, def)
}

// ssHookProcess marks a `tokopt hook` run; every other process is a command.
var ssHookProcess bool

// ssConfigLease is the lock around a config.json write. A hook gives up after
// 75 ms and keeps other hooks out for the reuse window. A command was asked for
// by the user, so it waits and takes over a released lease: giving up would
// drop the setting without a word.
func ssConfigLease(path string) *ptLease {
	if ssHookProcess {
		return newPtLease(path, ssConfigLockTimeout, true)
	}
	l := newPtLease(path, 2.0, false)
	l.reclaimReleased = true
	return l
}

// writeConfigFlag is _write_config_flag(key, value): merge one flag into
// config.json under the config lease, via a temp file and os.replace
// (text-mode newlines: CRLF on Windows). Non-fatal on I/O errors; the result
// says whether the flag reached config.json, for the callers that must not
// report a dropped write as done.
func (c *ssCtx) writeConfigFlag(key string, value any) bool {
	cfgPath := c.env.configPath()
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return false
	}
	l := ssConfigLease(filepath.Join(dir, ".config.lease"))
	if c.dl != nil {
		l.deadline = ptLeaseDeadline(c.dl.remaining)
	}
	if !l.acquire() {
		return false
	}
	defer l.release()
	cfg := pyObj{}
	f := ptQReadJSON(cfgPath, false)
	if f.state == ptQFileOK {
		if o, ok := f.v.(pyObj); ok {
			cfg = o
		}
	} else if f.state == ptQFileBadUTF8 {
		// UnicodeDecodeError is not caught there: it unwinds into the caller's except, which a silent return
		// cannot reproduce (a caller that stamps after the write would stamp here and not in Python).
		ptQFail("config_not_utf8")
	}
	cfg = pyObjSet(cfg, key, value)
	tmp, err := os.CreateTemp(dir, ".config-*.json")
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(pyDumpsIndent(cfg, true), "\n", "\r\n") + "\r\n")
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		_ = os.Remove(name)
		return false
	}
	if err := os.Rename(name, cfgPath); err != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}
