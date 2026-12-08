//go:build windows

package main

// pg_reconcile_windows.go: install_reconcile.reconcile_uninstall(CLAUDE_DIR,
// dry_run, remove=True, daemon_already_stopped=True), the manifest step of
// cleanup: our STALE token-optimizer@* keys in installed_plugins.json and our
// stale marketplace entries in known_marketplaces.json, each file backed up
// before it is rewritten. Other plugins' entries are written back as parsed
// (order kept). pgReconcilePlan only reads; pgReconcileApply writes.

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	pgPluginName       = "token-optimizer"
	pgMaxManifestBytes = 1_048_576
)

type pgRecReport struct {
	file, key string
	stale     bool
}

type pgReconcile struct {
	home                       string
	installedPath, marketsPath string
	registry, markets          pyObj
	reported                   []pgRecReport
	rmInstalled, rmMarkets     []string
	// results
	removed  []string
	warnings []string
	backup   string
}

// pgLoadManifest is _load_installed_plugins / _load_known_marketplaces: the
// parsed dict, or {} on any failure.
func pgLoadManifest(path string) pyObj {
	if !isFileFollow(path) {
		return pyObj{}
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() > pgMaxManifestBytes {
		return pyObj{}
	}
	data, err := os.ReadFile(path)
	if err != nil || !utf8.Valid(data) {
		return pyObj{}
	}
	v, err := pyJSONLoads(ssPyText(data))
	if err == errPyJSONUnsure {
		ptQFail("manifest JSON this port cannot decode")
	}
	o, isObj := v.(pyObj)
	if err != nil || !isObj {
		return pyObj{}
	}
	return o
}

// pgPyStrPath is str(v) for a manifest path value.
func pgPyStrPath(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case nil:
		return "None"
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	ptQFail("manifest path that is not a string")
	return ""
}

// pgEntryIsStale is _entry_is_stale(install_path).
func pgEntryIsStale(p string) bool { return p == "" || !isDirFollow(p) }

// pgPathSegmentsLower is {seg.lower() for seg in Path(loc).parts} minus the drive/root part.
func pgPathSegmentsLower(loc string) map[string]bool {
	rest := loc[len(filepath.VolumeName(loc)):]
	out := map[string]bool{}
	for _, s := range strings.FieldsFunc(rest, func(r rune) bool { return r == '/' || r == '\\' }) {
		if s != "." {
			out[ssHHealPyLower(s)] = true
		}
	}
	return out
}

func pgReconcilePlan(home string) *pgReconcile {
	r := &pgReconcile{home: home,
		installedPath: filepath.Join(home, "plugins", "installed_plugins.json"),
		marketsPath:   filepath.Join(home, "plugins", "known_marketplaces.json")}
	r.registry = pgLoadManifest(r.installedPath)
	plugins, _ := ptQGet(r.registry, "plugins", pyObj{}).(pyObj)
	var ourKeys []string
	for _, kv := range plugins {
		if strings.HasPrefix(kv.k, pgPluginName+"@") {
			ourKeys = append(ourKeys, kv.k)
		}
	}
	sort.Strings(ourKeys)
	for _, key := range ourKeys {
		installs, isList := ptQGet(plugins, key, []any{}).([]any)
		if !isList || len(installs) == 0 {
			r.rmInstalled = append(r.rmInstalled, key) // stale, not reported
			continue
		}
		allGone, anyDict := true, false
		for _, inst := range installs {
			o, isObj := inst.(pyObj)
			if !isObj {
				continue
			}
			anyDict = true
			if !pgEntryIsStale(pgPyStrPath(ptQGet(o, "installPath", ""))) {
				allGone = false
			}
		}
		allGone = allGone || !anyDict
		if allGone {
			r.rmInstalled = append(r.rmInstalled, key)
		}
		r.reported = append(r.reported, pgRecReport{r.installedPath, key, allGone})
	}

	r.markets = pgLoadManifest(r.marketsPath)
	ourNames := map[string]bool{}
	for _, key := range ourKeys {
		if _, suffix, _ := strings.Cut(key, "@"); suffix != "" {
			ourNames[suffix] = true
		}
	}
	var mktKeys []string
	for _, kv := range r.markets {
		if ourNames[kv.k] {
			mktKeys = append(mktKeys, kv.k)
			continue
		}
		if e, isObj := kv.v.(pyObj); isObj {
			if loc, isStr := ptQGet(e, "installLocation", "").(string); isStr && loc != "" {
				if pgPathSegmentsLower(loc)[pgPluginName] {
					mktKeys = append(mktKeys, kv.k)
				}
			}
		}
	}
	sort.Strings(mktKeys)
	for _, key := range mktKeys {
		entry := ptQGet(r.markets, key, pyObj{})
		var loc any = ""
		e, isObj := entry.(pyObj)
		if isObj {
			loc = ptQGet(e, "installLocation", "")
		}
		stale := false
		if ptQTruthy(loc) {
			s, isStr := loc.(string)
			if !isStr {
				ptQFail("installLocation that is not a string") // Path(loc) raises
			}
			stale = !isDirFollow(s)
		}
		r.reported = append(r.reported, pgRecReport{r.marketsPath, key, stale})
		if isObj && pgEntryIsStale(pgPyStrPath(ptQGet(e, "installLocation", ""))) {
			r.rmMarkets = append(r.rmMarkets, key)
		}
	}
	return r
}

// pgTimestamp is install_reconcile._timestamp(): %Y%m%d-%H%M%S-%f, local time.
func pgTimestamp(c *ssCtx) string {
	t := c.env.localNaive(time.Now())
	us := itoa64(int64(t.Nanosecond() / 1000))
	return t.Format("20060102-150405") + "-" + strings.Repeat("0", 6-len(us)) + us
}

// pgBackupDirWritable is _backup_dir_writable(backup_root).
func pgBackupDirWritable(c *ssCtx, root string) bool {
	existed := ptQExists(root)
	defer func() {
		if !existed {
			_ = ssDmn2Rmdir(root) // only succeeds while still empty
		}
	}()
	if os.MkdirAll(root, 0o777) != nil {
		return false
	}
	probe := filepath.Join(root, ".write-probe-"+pgTimestamp(c))
	if os.WriteFile(probe, []byte("probe"), 0o666) != nil {
		return false
	}
	return os.Remove(probe) == nil
}

// pgCopy2 is shutil.copy2(src, dest): bytes, modification time, read-only bit.
func pgCopy2(src, dest string) bool {
	st, err := os.Stat(src)
	if err != nil {
		return false
	}
	data, err := os.ReadFile(src)
	if err != nil || os.WriteFile(dest, data, 0o666) != nil {
		return false
	}
	_ = os.Chtimes(dest, st.ModTime(), st.ModTime())
	if st.Mode().Perm()&0o200 == 0 {
		_ = os.Chmod(dest, 0o444)
	}
	return true
}

// pgBackupFile is install_reconcile._backup_file(src, parent): "" is None.
func pgBackupFile(src, parent string) string {
	name := filepath.Base(src)
	dest := filepath.Join(parent, name)
	for i := 1; ptQExists(dest); i++ {
		dest = filepath.Join(parent, name+"-"+itoa64(int64(i)))
	}
	if !pgCopy2(src, dest) {
		return ""
	}
	return dest
}

// pgAtomicWriteJSON is _atomic_write_json(path, data): json.dump(indent=2,
// ensure_ascii=False) and "\n" in text mode (CRLF), via a temp file.
func pgAtomicWriteJSON(path string, data pyObj) bool {
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o777) != nil {
		return false
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*.json")
	if err != nil {
		return false
	}
	name := tmp.Name()
	_, werr := tmp.WriteString(strings.ReplaceAll(pyDumpsIndent(data, false)+"\n", "\n", "\r\n"))
	if cerr := tmp.Close(); werr != nil || cerr != nil {
		_ = os.Remove(name)
		return false
	}
	if os.Rename(name, path) != nil {
		_ = os.Remove(name)
		return false
	}
	return true
}

// pgReconcileApply is the removal tail of reconcile_uninstall(remove=True).
// Its ABORT / WARNING lines go to stderr and into r.warnings, as in Python.
func pgReconcileApply(c *ssCtx, r *pgReconcile, dry bool) {
	if len(r.rmInstalled) == 0 && len(r.rmMarkets) == 0 {
		return
	}
	if dry {
		for _, k := range r.rmInstalled {
			r.removed = append(r.removed, r.installedPath+"::"+k)
		}
		for _, k := range r.rmMarkets {
			r.removed = append(r.removed, r.marketsPath+"::"+k)
		}
		return
	}
	warn := func(msg string) {
		r.warnings = append(r.warnings, msg)
		c.Warn(msg + "\n") // print(msg, file=sys.stderr)
	}
	backupRoot := filepath.Join(r.home, "_backups", pgPluginName)
	if !pgBackupDirWritable(c, backupRoot) {
		warn("[Token Optimizer] ABORT: backup dir " + backupRoot + " not writable; manifest entries left in place.")
		return
	}
	dest := filepath.Join(backupRoot, pgTimestamp(c))
	if os.MkdirAll(backupRoot, 0o777) != nil || os.Mkdir(dest, 0o777) != nil {
		warn("[Token Optimizer] ABORT: could not create backup dir " + dest + "; manifest entries left in place.")
		return
	}
	r.backup = dest

	if len(r.rmInstalled) > 0 && isFileFollow(r.installedPath) {
		if pgBackupFile(r.installedPath, dest) == "" {
			warn("[Token Optimizer] ABORT: could not back up " + r.installedPath + "; installed_plugins entries left in place.")
		} else {
			plugins, _ := ptQGet(r.registry, "plugins", pyObj{}).(pyObj)
			for _, k := range r.rmInstalled {
				plugins = ssObjDel(plugins, k)
				r.removed = append(r.removed, r.installedPath+"::"+k)
			}
			if _, has := pyObjGet(r.registry, "plugins"); has {
				r.registry = pyObjSet(r.registry, "plugins", plugins)
			}
			if !pgAtomicWriteJSON(r.installedPath, r.registry) {
				warn("[Token Optimizer] WARNING: failed to write " + r.installedPath + "; entries may remain.")
			}
		}
	}
	if len(r.rmMarkets) > 0 && isFileFollow(r.marketsPath) {
		if pgBackupFile(r.marketsPath, dest) == "" {
			warn("[Token Optimizer] ABORT: could not back up " + r.marketsPath + "; known_marketplaces entries left in place.")
		} else {
			for _, k := range r.rmMarkets {
				r.markets = ssObjDel(r.markets, k)
				r.removed = append(r.removed, r.marketsPath+"::"+k)
			}
			if !pgAtomicWriteJSON(r.marketsPath, r.markets) {
				warn("[Token Optimizer] WARNING: failed to write " + r.marketsPath + "; entries may remain.")
			}
		}
	}
}
