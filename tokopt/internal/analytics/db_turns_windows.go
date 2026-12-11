package analytics

// db_turns_windows.go: the session-turns unit (dashboard-contract.md, unit
// "session-turns"): session_turns, the per-turn rows preloaded for the static dashboard's
// default 7-day table.
//
// Mirrors (skills/token-optimizer/scripts/_measure/):
//
//	dashboard.generate_standalone_dashboard, the preload loop (dashboard.py:1403-1455)  dbTurnsBuild
//	dashboard._daemon_is_running                                                       DbTurnsDaemonRunning
//	quality_archive._int_env                                                           dbTurnsIntEnv
//
// Each transcript's turns come from the native "turns" compute (parse_session_turns), as in
// db_detect_sessions_windows.go.

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func init() {
	dbcore.DbRegister(dbcore.DbUnit{ID: "session-turns", Keys: []string{"session_turns"}, Deps: []string{"trends"}, Build: dbTurnsBuild})
}

func dbTurnsBuild(c *dbcore.DbCtx) (pyx.JsonObj, error) {
	r, err := c.Result("trends")
	if err != nil {
		return nil, err
	}
	trends, _ := dbcore.DbGet(r, "trends")
	td, _ := trends.(pyx.JsonObj) // (trends or {})
	daily, _ := pyx.JsonObjGet(td, "daily")

	budgetDefault := int64(40)
	if pyx.StripSpace(c.Getenv("TOKEN_OPTIMIZER_TURN_PRELOAD_MAX")) == "" && pyx.PtQTruthy(daily) {
		if DbTurnsDaemonRunning() {
			budgetDefault = 0
		}
	}
	budget := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_TURN_PRELOAD_MAX", budgetDefault)
	maxBytes := dbTurnsIntEnv(c, "TOKEN_OPTIMIZER_TURN_PRELOAD_MAX_BYTES", 8_000_000)

	out := pyx.JsonObj{}
	// try: ... except Exception: pass -- whatever raises ends the loop, keeping what was loaded.
	dbTrendsTry(func() {
		days, ok := daily.([]any)
		if daily != nil && !ok {
			pyx.PtQFail("db_turns_daily_not_list")
		}
		if len(days) > 7 {
			days = days[:7]
		}
		e := dbDetectColEnv(c)
		for _, day := range days {
			if int64(len(out)) >= budget {
				break
			}
			details, has := pyx.JsonObjGet(dbTrendsDict(day), "session_details")
			list, ok := details.([]any)
			if has && !ok {
				pyx.PtQFail("db_turns_details_not_list")
			}
			for _, s := range list {
				if int64(len(out)) >= budget {
					break
				}
				session := dbTrendsDict(s)
				key := settings.SsStructObjVal(session, "session_key")
				path := settings.SsStructObjVal(session, "jsonl_path")
				if !pyx.PtQTruthy(key) || !pyx.PtQTruthy(path) {
					continue
				}
				ks, ok := key.(string)
				if !ok {
					pyx.PtQFail("db_turns_session_key_not_str")
				}
				if _, seen := pyx.JsonObjGet(out, ks); seen {
					continue
				}
				p, ok := path.(string)
				if !ok {
					dbTrendsThrow("AttributeError") // jsonl_path.startswith
				}
				if p[0] == '~' {
					pyx.PtQFail("db_turns_tilde_path")
				}
				st, err := os.Stat(p)
				if err != nil {
					continue // os.path.exists
				}
				if st.IsDir() {
					pyx.PtQFail("db_turns_path_is_dir") // getsize of a directory, then a parse that raises
				}
				if st.Size() > maxBytes {
					continue
				}
				turns, ok := keepwarm.ColTurns(e, p)
				if !ok {
					pyx.PtQFail("db_turns_turns_unavailable") // Python parses the transcript itself
				}
				if pyx.PtQTruthy(turns) {
					out = quality.JsonObjSet(out, ks, turns)
				}
			}
		}
	})
	return pyx.JsonObj{{K: "session_turns", V: out}}, nil
}

// dbTurnsIntEnv is quality_archive._int_env(key, default).
func dbTurnsIntEnv(c *dbcore.DbCtx, key string, def int64) int64 {
	raw := pyx.StripSpace(c.Getenv(key))
	if raw == "" {
		return def
	}
	n, valid, sure := pyx.IntStr(raw)
	if !sure {
		pyx.PtQFail("db_turns_int_env_unsure")
	}
	if !valid {
		c.Warn("[Token Optimizer] Warning: invalid " + key + "=" + pyx.ReprStr(raw) + ", using default " + strconv.FormatInt(def, 10))
		return def
	}
	return n
}

// DbTurnsDaemonRunning is dashboard._daemon_is_running(): the identity probe of the dashboard
// daemon on 127.0.0.1 and [::1] (0.5 s each). A seam for the scenarios.
var DbTurnsDaemonRunning = func() bool {
	magic := []byte(quality.PtQDaemonMagic)
	client := &http.Client{
		Timeout:   500 * time.Millisecond,
		Transport: &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 500 * time.Millisecond}).DialContext},
	}
	defer client.CloseIdleConnections()
	for _, host := range []string{"127.0.0.1", "[::1]"} {
		resp, err := client.Get("http://" + host + ":" + strconv.Itoa(quality.PtQDaemonPort) + "/__to_ping")
		if err != nil {
			continue
		}
		body, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(magic)+8)))
		resp.Body.Close()
		if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			continue // urllib raises HTTPError for a non-2xx answer
		}
		if bytes.Equal(bytes.Trim(body, " \t\n\r\x0b\x0c"), magic) {
			return true
		}
	}
	return false
}
