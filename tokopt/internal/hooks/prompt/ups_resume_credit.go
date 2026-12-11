package prompt

// ups_resume_credit.go: continuity._log_resume_lean_savings, the savings a lean
// resume books (event "resume_lean": the cold `--resume` reload the lean
// block replaced). Python books it while the block is built, before the
// once-per-session dedup, and it never raises.
//
// Native: the decisions that write nothing. The target was credited before
// (one credit per target session, ever) or the avoided context is not larger
// than the shared prefix plus the block. A credit that must be written
// (rate card of the exact model, the INSERT) is ups_resume_book.go's job.

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	upsResumeSharedPrefix = 30000 // _RESUME_LEAN_SHARED_PREFIX_TOKENS
	upsResumeTailBytes    = 4_000_000
)

// upsResumeAlreadyCredited is _resume_lean_already_credited(sid_safe): a
// resume_lean row of the target exists. A trends.db that does not exist yet
// answers False, and so does an _init_trends_db that raises (its except
// (sqlite3.Error, OSError)).
func upsResumeAlreadyCredited(e *platform.Env, sidSafe string) (credited, haveDB bool) {
	path, ok := e.TrendsDB()
	if !ok {
		pyx.PtQFail("snapshot dir this port cannot resolve")
	}
	if !quality.PtQExists(path) {
		return false, false
	}
	if !store.TrendsReadyOr(e, "trends.db that _init_trends_db would still migrate", store.TrendsSQLite|store.TrendsOSError) {
		return false, true
	}
	db, ok := platform.SqlConnectRO(path, 5*time.Second)
	if !ok {
		pyx.PtQFail("trends.db this port cannot open")
	}
	defer db.Close()
	row, err := db.QueryRow("SELECT 1 FROM savings_events WHERE event_type='resume_lean' "+
		"AND (session_id = ? OR session_uuid = ?) LIMIT 1", sidSafe, sidSafe)
	if err != nil {
		return false, true // sqlite3.Error: False
	}
	return row != nil, true
}

// upsSplitLines is bytes.splitlines(): \n, \r and \r\n end a line.
func upsSplitLines(data []byte) [][]byte {
	var out [][]byte
	start := 0
	for i := 0; i < len(data); i++ {
		switch data[i] {
		case '\n':
			out = append(out, data[start:i])
			start = i + 1
		case '\r':
			out = append(out, data[start:i])
			if i+1 < len(data) && data[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(data) {
		out = append(out, data[start:])
	}
	return out
}

// upsLastTurn is _transcript_last_turn(sid_safe)'s (context_tokens, model, age_seconds).
type upsLastTurn struct {
	ctx     int64
	model   string // _normalize_model_name(message.model), "" for None
	age     float64
	haveAge bool
}

var upsTurnTimeRe = pyx.LazyPy(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}$`, 0)

// upsLastTurnOf is _transcript_last_turn(sid_safe): the last non-sidechain
// assistant row of the transcript's final 4 MB with a positive context.
// ok=false is Python's None (no transcript, no such row, an OSError).
func upsLastTurnOf(e *platform.Env, sidSafe string) (upsLastTurn, bool) {
	path := upsSessionTranscript(e, sidSafe)
	if path == "" {
		return upsLastTurn{}, false
	}
	f, err := os.Open(path)
	if err != nil {
		return upsLastTurn{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return upsLastTurn{}, false
	}
	size := st.Size()
	var data []byte
	buf := make([]byte, 0, min(size, upsResumeTailBytes))
	if size > upsResumeTailBytes {
		if _, err := f.Seek(size-upsResumeTailBytes, 0); err != nil {
			return upsLastTurn{}, false
		}
	}
	rd := make([]byte, 1<<16)
	for {
		n, err := f.Read(rd)
		buf = append(buf, rd[:n]...)
		if err != nil {
			break
		}
	}
	data = buf
	if size > upsResumeTailBytes { // f.readline(): drop the partial line at the seek point
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		} else {
			data = nil
		}
	}
	lines := upsSplitLines(data)
	for i := len(lines) - 1; i >= 0; i-- {
		raw := lines[i]
		if !bytes.Contains(raw, []byte(`"usage"`)) || !bytes.Contains(raw, []byte(`"assistant"`)) {
			continue
		}
		if !quality.Utf8Valid(raw) || bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) || bytes.IndexByte(raw, 0) >= 0 {
			pyx.PtQFail("transcript line json.loads(bytes) may decode differently")
		}
		v, err := pyx.JsonLoads(string(raw))
		if err == pyx.ErrPyJSONUnsure {
			pyx.PtQFail("transcript JSON this port cannot judge")
		}
		if err != nil {
			continue
		}
		d, isObj := v.(pyx.JsonObj)
		if !isObj || pyx.PtQGet(d, "type", nil) != "assistant" || pyx.PtQTruthy(pyx.PtQGet(d, "isSidechain", nil)) {
			continue
		}
		var msg pyx.JsonObj
		if m := pyx.PtQGet(d, "message", nil); pyx.PtQTruthy(m) {
			o, isO := m.(pyx.JsonObj)
			if !isO {
				continue
			}
			msg = o
		}
		var usage pyx.JsonObj
		if u := pyx.PtQGet(msg, "usage", nil); pyx.PtQTruthy(u) {
			o, isO := u.(pyx.JsonObj)
			if !isO {
				continue
			}
			usage = o
		}
		ctx := quality.PtQContextTokenCount(quality.PtQContextUsage(usage))
		if ctx <= 0 {
			continue
		}
		turn := upsLastTurn{ctx: ctx}
		if mv := pyx.PtQGet(msg, "model", nil); mv != nil {
			if _, isStr := mv.(string); !isStr {
				pyx.PtQFail("message.model of an unusual type")
			}
			turn.model = quality.PtQNormalizeModelName(mv)
		}
		if ts := pyx.PtQGet(d, "timestamp", nil); pyx.PtQTruthy(ts) {
			s, isStr := ts.(string)
			if !isStr {
				pyx.PtQFail("timestamp of an unusual type")
			}
			if len(s) >= 19 && pyx.PtQASCII(s[:19]) {
				head := s[:19]
				if pyx.ReMatch(upsTurnTimeRe(), head) == nil {
					pyx.PtQFail("timestamp shape strptime may read differently")
				}
				// Transcript timestamps are UTC; an impossible date is a ValueError (no age).
				if at, err := time.Parse("2006-01-02T15:04:05", head); err == nil {
					turn.age = max(0.0, e.Now.UTC().Sub(at).Seconds())
					turn.haveAge = true
				}
			} else if !pyx.PtQASCII(s) {
				pyx.PtQFail("timestamp with non-ASCII characters")
			}
		}
		return turn, true
	}
	return upsLastTurn{}, false
}

// upsCheckResumeCredit plans _log_resume_lean_savings(target, block, receiver):
// nil when Python writes nothing, the row it books otherwise.
func upsCheckResumeCredit(e *platform.Env, target, block, receiver string) *upsResumeBook {
	sidSafe := pyx.PtSanitizeSessionID(target)
	if sidSafe == "" {
		return nil
	}
	if credited, _ := upsResumeAlreadyCredited(e, sidSafe); credited {
		return nil
	}
	leanTokens := pyx.PtEstimateTokens(block)
	turn, ok := upsLastTurnOf(e, sidSafe)
	if !ok {
		// Transcript unavailable: the checkpoint working set a resume would
		// re-read (_checkpoint_restore_recovery_tokens(sid, floor=0)), priced at
		// cache_read. SessionStore(sid) creates or migrates the store first,
		// which the run phase repeats.
		active := upsStoreActiveReadTokens(e, sidSafe)
		b := &upsResumeBook{storeSid: sidSafe, noRow: true}
		saved := active - leanTokens
		if saved > 0 {
			b = upsPlanResumeBook(e, sidSafe, receiver, saved, "", "cache_read", "working-set fallback, cache-read")
			b.storeSid = sidSafe
		}
		return b
	}
	saved := turn.ctx - upsResumeSharedPrefix - leanTokens
	if saved <= 0 {
		return nil
	}
	rateKey, basis := "cache_write_1h", "cold 1h cache-write"
	if turn.haveAge && turn.age < 3600 { // _RESUME_LEAN_WARM_WINDOW_SECONDS
		rateKey, basis = "cache_read", "warm cache-read"
	}
	return upsPlanResumeBook(e, sidSafe, receiver, saved, turn.model, rateKey, basis)
}

// upsStoreActiveReadTokens is _checkpoint_restore_recovery_tokens(sid, 0)
// read-only: a store that does not exist yet is created empty by Python (0);
// one that exists is read as SessionStore.get_active_read_tokens does.
func upsStoreActiveReadTokens(e *platform.Env, sidSafe string) int64 {
	if !store.PtSessionIDOK(sidSafe) {
		pyx.PtQFail("session store id Python would replace")
	}
	path := filepath.Join(quality.SnapshotDir(e), "session-store", sidSafe+".db")
	if _, err := os.Lstat(path); err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			pyx.PtQFail("session store that cannot be inspected")
		}
		return 0
	}
	db, ok := platform.SqlConnectRO(path, time.Second)
	if !ok {
		pyx.PtQFail("session store this port cannot open")
	}
	defer db.Close()
	return checkpoint.SsActiveReadTokens(db)
}
