package codemap

// ch_hint.go: SubagentStart code-map hint (skills/token-optimizer/scripts/
// codemap_hint.py, hooks.json: `run.py ...codemap_hint.py` on SubagentStart)
// in Go.
//
// The hook prints either nothing or one JSON line
//
//	{"hookSpecificOutput": {"hookEventName": "SubagentStart", "additionalContext": "[Token Optimizer] Code map: ..."}}
//
// and exits 0. It is silent unless TOKEN_OPTIMIZER_CODEMAP_HINT / v5_codemap_hint
// is on (default off), the agent type explores code, the cwd is a project
// directory with Python/JS/TS sources, a complete code-map index exists for
// its root, and this (session, agent) pair has not been hinted yet. The one
// write is the empty marker <snap>/codemap/hint-<sha256(sid[:agent])> (plus
// the removal of markers older than a week).
//
// The SessionStart runner shares chSessionText (session_text() in Python).
//
// Skipped, with the reason in codemap-handoffs-<day>.log: a cwd or home this
// port cannot resolve exactly, a project tree of more than 400 entries whose
// code probe depends on the OS's listing order, a corrupt index, links in the
// probed tree. A missing or incomplete index starts a detached `tokopt codemap
// refresh` and says nothing.

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	chScriptRel   = "skills/token-optimizer/scripts/codemap_hint.py"
	chStdinCap    = 1_048_576
	chProbeMax    = 400 // PROBE_MAX_ENTRIES
	ChLockFreshS  = 300.0
	chHintMaxAgeS = 7 * 86400
	chSchema      = "2" // codemap_index.SCHEMA_VERSION
)

var chSkipAgents = map[string]bool{"statusline-setup": true, "claude-code-guide": true, "web-fetch": true}

// codemap_index.SKIP_DIRS
var chSkipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true, "node_modules": true, "__pycache__": true, ".venv": true, "venv": true,
	"env": true, ".tox": true, ".nox": true, ".mypy_cache": true, ".pytest_cache": true, ".ruff_cache": true,
	"dist": true, "build": true, "out": true, "target": true, ".next": true, ".nuxt": true, "coverage": true,
	"site-packages": true, "vendor": true, "bower_components": true, ".cache": true, ".idea": true, ".vscode": true,
	".gradle": true, "Pods": true,
}

// codemap_index.ROOT_MARKERS
var chRootMarkers = []string{".git", "pyproject.toml", "package.json", "setup.py", "setup.cfg", "go.mod", "Cargo.toml"}

// codemap_index.SUPPORTED_SUFFIXES
var chSuffixes = map[string]bool{".py": true, ".js": true, ".jsx": true, ".ts": true, ".tsx": true, ".mjs": true,
	".cjs": true, ".mts": true, ".cts": true}

func ChEligible(scriptRel string, scriptArgs []string) bool {
	return scriptRel == chScriptRel && len(scriptArgs) == 0
}

// RunCodemap is the hook for codemap_hint.py.
func RunCodemap(plan settings.HookPlan, _ []string) int {
	now := time.Now()
	in := RgNativeStdin(chStdinCap)
	if in == nil {
		return RgSkip("codemap", "no_stdin", now)
	}
	platform.PtWhy = ""
	if !in.Eof {
		return RgSkip("codemap", "stdin", now)
	}
	if RgSafe(func() bool { return chNativeTo(in.Buf, now, checkpoint.PtTextStdout(os.Stdout)) }) {
		HookTrace("codemap-native")
		return 0
	}
	return RgSkip("codemap", platform.PtHandOffReason("plan"), now)
}

// chNativeTo answers one payload; false = hand off (nothing was written).
func chNativeTo(data []byte, now time.Time, stdout io.Writer) bool {
	in, ok := platform.PtParsePayload(data)
	if !ok {
		platform.PtHandOff("payload")
		return false
	}
	text, run, ok := chPlan(in, now)
	if !ok {
		return false
	}
	if run != nil {
		text = run() // the marker: only the call that creates it prints
	}
	if text == "" {
		return true
	}
	out := pyx.JsonDumps(pyx.JsonObj{{K: "hookSpecificOutput", V: pyx.JsonObj{
		{K: "hookEventName", V: "SubagentStart"},
		{K: "additionalContext", V: text},
	}}}, true, false)
	_, _ = io.WriteString(stdout, out+"\n")
	return true
}

// chPlan is subagent_payload(hook_input) up to its output: the hint text when
// nothing has to be written, or run, which creates the marker and returns the
// text (or "" when the marker already exists). ok=false hands off.
func chPlan(in map[string]any, now time.Time) (text string, run func() string, ok bool) {
	if len(in) == 0 {
		return "", nil, true
	}
	agentType, exact := pyx.StrOrEmpty(in, "agent_type")
	if !exact {
		platform.PtHandOff("payload")
		return "", nil, false
	}
	if chSkipAgents[agentType] {
		return "", nil, true
	}
	return chSessionPlan(in, now)
}

// chSessionPlan is session_text(hook_input) (SessionStart shares it).
func chSessionPlan(in map[string]any, now time.Time) (string, func() string, bool) {
	if !platform.PtLocalHost() {
		platform.PtHandOff("not_local")
		return "", nil, false
	}
	enabled, ok := ChHintEnabled()
	if !ok {
		platform.PtHandOff("flags")
		return "", nil, false
	}
	if !enabled {
		return "", nil, true
	}
	cwd, exact := pyx.StrOrEmpty(in, "cwd")
	if !exact {
		platform.PtHandOff("payload")
		return "", nil, false
	}
	root, found, ok := ChProjectRoot(cwd)
	if !ok {
		return "", nil, false
	}
	if !found {
		return "", nil, true
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		platform.PtHandOff("snap_dir")
		return "", nil, false
	}
	sum := sha256.Sum256([]byte(root))
	dbDir := filepath.Join(snap, "codemap")
	db := filepath.Join(dbDir, hex.EncodeToString(sum[:])[:16]+"-bounded-v1.db")
	complete, ok := ChIndexComplete(db)
	if !ok {
		return "", nil, false
	}
	if !complete {
		// warm_index: start a detached build unless one is running; either way
		// there is no hint until the index is complete (cm_cmd.go).
		return "", func() string {
			cmWarmIndex(root, db, now)
			return ""
		}, true
	}
	sid, exact := pyx.StrOrEmpty(in, "session_id")
	if !exact {
		platform.PtHandOff("payload")
		return "", nil, false
	}
	if sid == "" {
		return "", nil, true
	}
	agentID, exact := pyx.StrOrEmpty(in, "agent_id")
	if !exact {
		platform.PtHandOff("payload")
		return "", nil, false
	}
	if agentID != "" {
		sid += ":" + agentID
	}
	hint, ok := ChHintText(db)
	if !ok {
		return "", nil, false
	}
	sh := sha256.Sum256([]byte(sid))
	marker := filepath.Join(dbDir, "hint-"+hex.EncodeToString(sh[:]))
	return "", func() string {
		ChCleanHints(dbDir, now)
		f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		if err != nil {
			return "" // FileExistsError (or any OSError): no hint
		}
		_ = f.Close()
		return hint
	}, true
}

// ChHintEnabled is codemap_index.codemap_hint_enabled().
func ChHintEnabled() (bool, bool) {
	on, ok := PtV5Flag("v5_codemap", "TOKEN_OPTIMIZER_CODEMAP", true)
	if !ok || !on {
		return false, ok
	}
	return PtV5Flag("v5_codemap_hint", "TOKEN_OPTIMIZER_CODEMAP_HINT", false)
}

// ChProjectRoot is _project_root(cwd): the root, whether there is one (a code
// project), and whether this port is sure.
func ChProjectRoot(cwd string) (string, bool, bool) {
	if cwd == "" {
		return "", false, true
	}
	if strings.HasPrefix(cwd, "~") || !filepath.IsAbs(cwd) {
		platform.PtHandOff("cwd")
		return "", false, false
	}
	st, err := os.Stat(cwd)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, true // not a directory
		}
		platform.PtHandOff("cwd")
		return "", false, false
	}
	if !st.IsDir() {
		return "", false, true
	}
	p, ok := platform.ResolveExisting(cwd)
	if !ok {
		platform.PtHandOff("cwd")
		return "", false, false
	}
	homeRaw, ok := platform.UserHome()
	if !ok {
		platform.PtHandOff("home")
		return "", false, false
	}
	home, ok := platform.ResolveExisting(homeRaw)
	if !ok {
		platform.PtHandOff("home")
		return "", false, false
	}
	if platform.SamePath(p, home) || filepath.Dir(p) == p {
		return "", false, true
	}
	// find_project_root
	root := p
	cur := p
	for i := 0; i < 40; i++ {
		if platform.SamePath(cur, home) || filepath.Dir(cur) == cur {
			break
		}
		for _, m := range chRootMarkers {
			if _, err := os.Stat(filepath.Join(cur, m)); err == nil {
				root = cur
				goto rooted
			}
		}
		cur = filepath.Dir(cur)
	}
rooted:
	has, sure := chHasCode(root)
	if !sure {
		platform.PtHandOff("probe")
		return "", false, false
	}
	return root, has, true
}

// chHasCode is _has_code(root) (os.walk, 400 entries, 0.25 s). The listing
// order of os.walk is the file system's, so only a tree that is read to its
// end within the limit, or a decision made by the root directory alone, is
// answered here.
func chHasCode(root string) (found, sure bool) {
	seen := 0
	anyCode := false
	var walk func(dir string, top bool) (rootDecided, ok bool)
	walk = func(dir string, top bool) (bool, bool) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false, true // os.walk ignores an unreadable directory
		}
		var dirs []string
		var files []string
		for _, e := range entries {
			if e.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
				return false, false
			}
			if e.IsDir() {
				if !chSkipDirs[e.Name()] && !strings.HasPrefix(e.Name(), ".") {
					dirs = append(dirs, e.Name())
				}
			} else {
				files = append(files, e.Name())
			}
		}
		seen += 1 + len(dirs)
		code := false
		for _, fn := range files {
			seen++
			if chSupported(fn) {
				code = true
			}
		}
		if top && code {
			anyCode = true
			return true, true // the root's own files come first: True whatever the count
		}
		if top && seen > chProbeMax {
			return true, true // False, decided by the root alone
		}
		anyCode = anyCode || code
		if seen > chProbeMax {
			return false, false // below the root the walk order decides
		}
		for _, d := range dirs {
			if decided, ok := walk(filepath.Join(dir, d), false); !ok {
				return false, false
			} else if decided {
				return true, true
			}
		}
		return false, true
	}
	decided, ok := walk(root, true)
	if !ok {
		return false, false
	}
	_ = decided // true: the root's own files or count decided; false: the whole tree fits in the limit
	return anyCode, true
}

// chSupported: Path(fn).suffix.lower() in SUPPORTED_SUFFIXES.
func chSupported(name string) bool {
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return false
	}
	ext := name[i:]
	for _, r := range ext {
		if r > 0x7e {
			return false
		}
	}
	return chSuffixes[strings.ToLower(ext)]
}

// ChIndexComplete is the existing-index test of warm_index: the index file is
// complete and of this schema. A missing file is "not complete"; a database
// that cannot be read hands off.
func ChIndexComplete(db string) (complete, ok bool) {
	if _, err := os.Stat(db); err != nil {
		if os.IsNotExist(err) {
			return false, true
		}
		platform.PtHandOff("index_stat")
		return false, false
	}
	conn, opened := platform.SqlConnectRO(db, time.Second)
	if !opened {
		platform.PtHandOff("index_open")
		return false, false
	}
	defer conn.Close()
	row, err := conn.QueryRow("SELECT v FROM meta WHERE k='complete' AND (SELECT v FROM meta WHERE k='schema')=?", chSchema)
	if err != nil {
		platform.PtHandOff("index_query")
		return false, false
	}
	if row == nil {
		return false, true
	}
	v, _ := row[0].(string)
	return v == "1", true
}

var chShlexUnsafe = pyx.LazyRe(`[^A-Za-z0-9_@%+=:,./-]`)

// ChShlexQuote is shlex.quote.
func ChShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !chShlexUnsafe().MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// ChHintText is hint_text(root): "" when the index lists no file. The command it
// names is this binary's `codemap outline`.
func ChHintText(db string) (string, bool) {
	self, err := os.Executable()
	if err != nil {
		platform.PtHandOff("script_path")
		return "", false
	}
	conn, opened := platform.SqlConnectRO(db, time.Second)
	if !opened {
		platform.PtHandOff("index_open")
		return "", false
	}
	defer conn.Close()
	row, err := conn.QueryRow("SELECT path FROM files ORDER BY path LIMIT 1")
	if err != nil {
		platform.PtHandOff("index_query")
		return "", false
	}
	if row == nil {
		return "", true
	}
	path, isStr := row[0].(string)
	if !isStr {
		platform.PtHandOff("index_row")
		return "", false
	}
	return "[Token Optimizer] Code map: inspect a file with `" + ChShlexQuote(self) + " codemap outline " +
		ChShlexQuote(path) + "`.", true
}

// ChCleanHints removes hint-* markers untouched for a week.
func ChCleanHints(dir string, now time.Time) {
	matches, _ := filepath.Glob(filepath.Join(dir, "hint-*"))
	for _, m := range matches {
		if st, err := os.Stat(m); err == nil && now.Sub(st.ModTime()).Seconds() > chHintMaxAgeS {
			_ = os.Remove(m)
		}
	}
}
