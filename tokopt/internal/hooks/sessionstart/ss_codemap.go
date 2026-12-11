package sessionstart

// ss_codemap.go: the SessionStart "codemap cleanup" and "codemap hint" steps
// (hooks/sessionstart_runner.py _sub_codemap_cleanup / _sub_codemap_hint ->
// codemap_hint.cleanup_old_indexes_daily / session_text) in Go.
//
// cleanup_old_indexes_daily imports fcntl inside its try; on Windows that
// raises ImportError, which it swallows: the step does nothing at all (no
// output, no stderr, no file). Elsewhere it hands off.
//
// session_text reuses the SubagentStart port (ch_hint.go: codemap.ChHintEnabled,
// codemap.ChProjectRoot, codemap.ChIndexComplete, codemap.ChHintText, codemap.ChCleanHints) and adds what that
// port hands off: warm_index's detached index build (`tokopt codemap refresh`,
// the native codemap.py) when the index is missing or incomplete and no fresh
// .building lock exists.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ssCodemapSpawn starts the detached index build (spawn_detached); tests
// replace it.
var ssCodemapSpawn = analytics.StSpawnDetached

func init() {
	ssStepCodemapCleanup = ssCodemapCleanup
	ssStepCodemapHint = ssCodemapHint
}

// ssCodemapCleanup is codemap_hint.cleanup_old_indexes_daily().
func ssCodemapCleanup(c *settings.SsCtx) {
	// Windows: `import fcntl` raises ImportError inside the try -> pass.
}

// ssCodemapHint is _sub_codemap_hint: print the hint when there is one.
func ssCodemapHint(c *settings.SsCtx) {
	if text := ssCodemapSessionText(c); text != "" {
		c.Print(text)
	}
}

// ssCodemapSessionText is codemap_hint.session_text(hook_input). Whatever the
// ch_hint helpers refuse hands off with their reason.
func ssCodemapSessionText(c *settings.SsCtx) string {
	saved := platform.PtWhy
	platform.PtWhy = ""
	defer func() { platform.PtWhy = saved }()
	fail := func(reason string) {
		platform.PtHandOff(reason)
		pyx.PtQFail("codemap_" + platform.PtHandOffReason("plan"))
	}

	enabled, ok := codemap.ChHintEnabled()
	if !ok {
		fail("flags")
	}
	if !enabled {
		return ""
	}
	cwd, exact := pyx.StrOrEmpty(c.In, "cwd")
	if !exact {
		fail("payload")
	}
	root, found, ok := codemap.ChProjectRoot(cwd)
	if !ok {
		fail("cwd")
	}
	if !found {
		return ""
	}
	snap, ok := platform.PtSnapshotDir()
	if !ok {
		fail("snap_dir")
	}
	sum := sha256.Sum256([]byte(root))
	dbDir := filepath.Join(snap, "codemap")
	db := filepath.Join(dbDir, hex.EncodeToString(sum[:])[:16]+"-bounded-v1.db")

	// warm_index(root)
	complete, ok := codemap.ChIndexComplete(db)
	if !ok {
		fail("index")
	}
	if !complete {
		if !ssCodemapWarm(c, root, db) {
			return ""
		}
		// session_text re-reads the index without the schema test.
		done, ok := ssCodemapCompleteAny(db)
		if !ok {
			fail("index_after_warm")
		}
		if !done {
			return ""
		}
	}

	sid, exact := pyx.StrOrEmpty(c.In, "session_id")
	if !exact {
		fail("payload")
	}
	if sid == "" {
		return ""
	}
	agentID, exact := pyx.StrOrEmpty(c.In, "agent_id")
	if !exact {
		fail("payload")
	}
	if agentID != "" {
		sid += ":" + agentID
	}
	hint, ok := codemap.ChHintText(db)
	if !ok {
		fail("hint_text")
	}
	// The marker below makes the hint once-only: a hand-off after it would
	// lose the hint, so the later routing-default step is planned first (its
	// plan only reads files this step does not touch).
	ssRoutingPlanFor(c)

	codemap.ChCleanHints(dbDir, c.Now)
	sh := sha256.Sum256([]byte(sid))
	marker := filepath.Join(dbDir, "hint-"+hex.EncodeToString(sh[:]))
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "" // FileExistsError (any OSError is caught too): no hint
	}
	_ = f.Close()
	return hint
}

// ssCodemapWarm is the rest of warm_index(root) once the index is known not
// to be complete: a fresh .building lock means a build is running (False);
// otherwise write the lock and start the detached build (its result). Every
// failure is False (warm_index catches Exception).
func ssCodemapWarm(c *settings.SsCtx, root, db string) bool {
	lock := strings.TrimSuffix(db, ".db") + ".building"
	if st, err := os.Stat(lock); err == nil {
		if time.Since(st.ModTime()).Seconds() < codemap.ChLockFreshS {
			return false
		}
	} else if !os.IsNotExist(err) {
		return false // Path.exists() raises
	}
	// The build is this binary's `codemap refresh` (cm_cmd.go), the native
	// codemap.py, as the SubagentStart hook starts it (cmWarmIndex).
	self, err := os.Executable()
	if err != nil {
		pyx.PtQFail("codemap_self_path")
	}
	// Under `go test` the executable is the test binary: starting it would run
	// the whole suite again in the background.
	if name := strings.ToLower(filepath.Base(self)); strings.HasSuffix(name, ".test") || strings.HasSuffix(name, ".test.exe") {
		return false
	}
	if os.MkdirAll(filepath.Dir(lock), 0o777) != nil {
		return false
	}
	if os.WriteFile(lock, []byte(strconv.Itoa(os.Getpid())), 0o666) != nil {
		return false
	}
	argv := []string{self, "codemap", "refresh", "--root", root, "--budget", "120", "--quiet", "--background"}
	var env []string
	if c.Plan.Env != nil {
		env = platform.SetEnv(append([]string(nil), c.Plan.Env...), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	}
	cwd, _ := os.Getwd()
	return ssCodemapSpawn(argv, env, cwd)
}

// ssCodemapCompleteAny is session_text's own check after warm_index:
// SELECT v FROM meta WHERE k='complete' through a read-only connection. A
// missing index cannot be opened read-only: "" (not complete). ok=false: the
// port is not sure.
func ssCodemapCompleteAny(db string) (complete, ok bool) {
	if _, err := os.Stat(db); err != nil {
		return false, os.IsNotExist(err)
	}
	conn, opened := platform.SqlConnectRO(db, time.Second)
	if !opened {
		return false, false
	}
	defer conn.Close()
	row, err := conn.QueryRow("SELECT v FROM meta WHERE k='complete'")
	if err != nil {
		return false, false
	}
	if row == nil {
		return false, true
	}
	v, _ := row[0].(string)
	return v == "1", true
}
