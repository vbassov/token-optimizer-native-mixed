package posttool

// pt_holdout.go: holdout (TOKEN_OPTIMIZER_HOLDOUT=<share>, off by default). A
// control session replaces nothing: the Bash hook only logs what compression
// would have removed. holdout_fallback keeps the first assignment in a file
// while trends.db is busy.

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/codemap"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const ptHoldoutSchema = `
CREATE TABLE IF NOT EXISTS holdout_sessions (
    session_uuid TEXT PRIMARY KEY,
    arm TEXT NOT NULL,
    share REAL NOT NULL,
    assigned_at TEXT NOT NULL
);
`

// ptHoldoutShare is share(): 0 (off) for anything unusable.
func ptHoldoutShare() float64 {
	raw := pyx.StripSpace(os.Getenv("TOKEN_OPTIMIZER_HOLDOUT"))
	if strings.ContainsAny(raw, "xX") {
		return 0
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || v <= 0 || v > 1 {
		return 0
	}
	return v
}

type ptHoldoutPick struct {
	arm        string
	share      float64
	assignedAt string
}

func ptHoldoutArmOK(arm string) bool { return arm == "control" || arm == "treatment" }

// ptHoldoutIsControl is is_control(session_id): the arm stored for the session,
// storing the first assignment.
func ptHoldoutIsControl(snap, sid string) bool {
	share := ptHoldoutShare()
	if share <= 0 || pyx.StripSpace(sid) == "" || sid == "unknown" {
		return false
	}
	sum := sha256.Sum256([]byte("holdout:" + sid))
	decided := "treatment"
	if float64(binary.BigEndian.Uint64(sum[:8]))/math.Ldexp(1, 64) < share {
		decided = "control"
	}
	if !codemap.PtIsUUID(strings.ToLower(sid)) {
		return decided == "control"
	}
	arm, ok := ptHoldoutStored(snap, sid, decided, share)
	if !ok {
		arm = decided
		if pending, found := ptHoldoutClaim(snap, sid, decided, share); found {
			arm = pending.arm
		}
	}
	return arm == "control"
}

func ptHoldoutStored(snap, sid, decided string, share float64) (string, bool) {
	if store.MkdirLeafMode(snap, 0o700) != nil {
		return "", false
	}
	db, err := platform.SqlConnect(filepath.Join(snap, "trends.db"), 50*time.Millisecond, false)
	if err != nil {
		return "", false
	}
	defer db.Close()
	if _, err := db.Exec("PRAGMA busy_timeout=50"); err != nil {
		return "", false
	}
	if err := db.Script(ptHoldoutSchema); err != nil {
		return "", false
	}
	const query = "SELECT arm FROM holdout_sessions WHERE session_uuid = ?"
	stored := func() (string, error) {
		row, err := db.QueryRow(query, sid)
		if err != nil || row == nil {
			return "", err
		}
		arm, _ := row[0].(string)
		return arm, nil
	}
	arm, err := stored()
	if err != nil {
		return "", false
	}
	if ptHoldoutArmOK(arm) {
		ptHoldoutSweep(snap, db)
		return arm, true
	}
	assigned := pyx.PtPyNowISO(time.Now())
	if pending, found := ptHoldoutClaim(snap, sid, decided, share); found {
		decided, share, assigned = pending.arm, pending.share, pending.assignedAt
	}
	if _, err := db.Exec("INSERT OR IGNORE INTO holdout_sessions (session_uuid, arm, share, assigned_at) VALUES (?, ?, ?, ?)",
		sid, decided, share, assigned); err != nil {
		return "", false
	}
	if db.Commit() != nil {
		return "", false
	}
	arm, err = stored()
	if err != nil {
		return "", false
	}
	ptHoldoutSweep(snap, db)
	if ptHoldoutArmOK(arm) {
		return arm, true
	}
	return decided, true
}

func ptHoldoutRead(snap, sid string) (ptHoldoutPick, bool) {
	var none ptHoldoutPick
	data, err := os.ReadFile(filepath.Join(snap, ".holdout-pending", sid+".json"))
	if err != nil {
		return none, false
	}
	v, err := pyx.JsonLoads(string(data))
	if err != nil {
		return none, false
	}
	o, ok := v.(pyx.JsonObj)
	if !ok {
		return none, false
	}
	av, _ := pyx.JsonObjGet(o, "arm")
	sv, _ := pyx.JsonObjGet(o, "share")
	tv, hasAt := pyx.JsonObjGet(o, "assigned_at")
	arm, _ := av.(string)
	share, err := strconv.ParseFloat(fmt.Sprint(sv), 64)
	at, isStr := tv.(string)
	if !ptHoldoutArmOK(arm) || err != nil || !(share > 0 && share <= 1) || !hasAt || !isStr {
		return none, false
	}
	return ptHoldoutPick{arm, share, at}, true
}

func ptHoldoutStripe(sid string) string {
	n, _ := strconv.ParseUint(strings.ReplaceAll(sid, "-", "")[:2], 16, 8)
	return fmt.Sprintf(".guard-%x", n&15)
}

func ptHoldoutClaim(snap, sid, arm string, share float64) (ptHoldoutPick, bool) {
	root := filepath.Join(snap, ".holdout-pending")
	if store.MkdirLeafMode(root, 0o700) != nil {
		return ptHoldoutPick{}, false
	}
	held, release := checkpoint.PrrExclusive(filepath.Join(root, ptHoldoutStripe(sid)), 250*time.Millisecond)
	if !held {
		return ptHoldoutRead(snap, sid)
	}
	defer release()
	if found, ok := ptHoldoutRead(snap, sid); ok {
		return found, true
	}
	pick := ptHoldoutPick{arm, share, pyx.PtPyNowISO(time.Now())}
	// The temp keeps the .candidate-<pid>-<hex>.tmp name ptHoldoutSweep knows.
	tmpName := func() string {
		return filepath.Join(root, ".candidate-"+strconv.Itoa(os.Getpid())+"-"+store.PtUUID4Hex()+".tmp")
	}
	body := pyx.JsonDumps(pyx.JsonObj{{K: "arm", V: arm}, {K: "share", V: share}, {K: "assigned_at", V: pick.assignedAt}}, true, false)
	if platform.WriteFileAtomicVia(filepath.Join(root, sid+".json"), tmpName, []byte(body), 0o600, platform.PtSyncStrict) != nil {
		return ptHoldoutPick{}, false
	}
	return pick, true
}

// ptHoldoutSweep reclaims aged candidates already committed to the ledger.
func ptHoldoutSweep(snap string, db *platform.SqlDB) {
	root := filepath.Join(snap, ".holdout-pending")
	if st, err := os.Stat(root); err != nil || !st.IsDir() {
		return
	}
	deadline := time.Now().Add(10 * time.Millisecond)
	held, release := checkpoint.PrrExclusive(filepath.Join(root, ".sweep.guard"), 0)
	if !held {
		return
	}
	defer release()
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !time.Now().Before(deadline) {
			return
		}
		if !e.Type().IsRegular() {
			continue
		}
		name, path := e.Name(), filepath.Join(root, e.Name())
		info, err := e.Info()
		if err != nil {
			continue
		}
		age := time.Since(info.ModTime())
		if strings.HasPrefix(name, ".candidate-") && strings.HasSuffix(name, ".tmp") {
			parts := strings.Split(name[len(".candidate-"):len(name)-4], "-")
			if len(parts) != 2 || len(parts[1]) != 32 || strings.Trim(parts[1], "0123456789abcdef") != "" {
				continue
			}
			pid, err := strconv.ParseInt(parts[0], 10, 64)
			if err == nil && pid >= 0 && age > 24*time.Hour && checkpoint.PrrOwnerIsGone(pid) {
				_ = os.Remove(path)
			}
			continue
		}
		sid, isJSON := strings.CutSuffix(name, ".json")
		if !isJSON || !codemap.PtIsUUID(strings.ToLower(sid)) || age <= 30*24*time.Hour {
			continue
		}
		func() {
			locked, unlock := checkpoint.PrrExclusive(filepath.Join(root, ptHoldoutStripe(sid)), 0)
			if !locked {
				return
			}
			defer unlock()
			row, err := db.QueryRow("SELECT arm FROM holdout_sessions WHERE session_uuid=?", sid)
			current, ok := ptHoldoutRead(snap, sid)
			if err == nil && row != nil && ok && row[0] == any(current.arm) {
				_ = os.Remove(path)
			}
		}()
	}
}

// ptHoldoutShadow is _shadow_bash with coverage_funnel.classify_result: the row
// a control session logs, nil when compression would not have acted. ok=false
// when this port cannot judge the output.
func ptHoldoutShadow(command, stdout string, isError bool, sessionEnv string) (*checkpoint.PtCompressionEvent, bool) {
	if pyx.RuneLen(stdout) < 100 || strings.Contains(stdout, "[Full result archived") || strings.Contains(stdout, "[bash_compress]") {
		return nil, true
	}
	if unsafe, sure := ptUnsafeCompoundOutput(command); !sure {
		return nil, false
	} else if unsafe {
		return nil, true
	}
	compressCommand := command
	isRO, _ := ptIsReadOnlyPipeline(command)
	if !isRO && ptPostRunMode() == "on" {
		eff, ok := ptEligibleEffective(command)
		if !ok {
			return nil, false
		}
		if eff != "" {
			isRO, compressCommand = true, eff
		}
	}
	cleaned := ptStripANSI(stdout)
	var packed string
	feature := "bash_compress_pipeline"
	if !isRO {
		if len(pyx.SplitLines(cleaned)) < 25 {
			return nil, true
		}
		if !ptBuildClassify(command) {
			shape, ok := ptClassifyByShape(cleaned, command)
			if !ok {
				return nil, false
			}
			if !shape {
				return nil, true
			}
		}
		out, ok := ptBuildCompress(command, cleaned)
		if !ok {
			return nil, false
		}
		packed, feature = out, "build_output_compress"
	} else {
		if isError || ptStdoutHasErrorPatterns(cleaned, false) {
			return nil, true
		}
		var zero int64
		out, ok := ptCompressBash(compressCommand, cleaned, &zero, false, "")
		if !ok {
			return nil, false
		}
		packed = out
	}
	before, after := ptTokensOf(cleaned), ptTokensOf(packed)
	if packed == "" || packed == cleaned || before == 0 || 1.0-float64(after)/float64(before) < 0.10 {
		return nil, true
	}
	red, ok := redact.RedactCredentials(command, false)
	if !ok || !quality.PtCompressionLogSure() {
		return nil, false
	}
	tokens := ptTokensOf(stdout)
	return &checkpoint.PtCompressionEvent{Feature: feature, SessionID: sessionEnv, CommandPattern: pyx.RuneHead(red, 100), Tier: "opportunity",
		Detail: "holdout_control", OriginalTokens: tokens, CompressedTokens: max(0, tokens-max(0, before-after)),
		QualityPreserved: true}, true
}
