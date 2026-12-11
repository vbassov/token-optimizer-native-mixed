//go:build windows

package analytics

// db_sv_est_cold_resolve_windows.go: cold_guard.on_savings_refresh as far as the
// cold_guard_estimated line goes. _dashboard_savings_data runs it after the merged view:
// resolve(facade, now) reconciles the held prompts from transcript evidence (it prunes old
// markers and rewrites changed ones), then the estimate is taken again and that is the
// published line. The merged view (DbSvEstMerged) keeps the value from before.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/collect"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/dbcore"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// DbSvEstColdRefresh is the cold_guard_estimated value on_savings_refresh leaves in the
// dashboard payload, memoized per build. The merged view must be computed first.
func DbSvEstColdRefresh(c *dbcore.DbCtx) pyx.JsonObj {
	merged := DbSvEstMerged(c, c.SavingsDays(), "")
	return c.Memo("db_sv_est.cold_refresh", func() any {
		DbSvEstColdResolve(c)
		handover, _ := pyx.JsonObjGet(merged, "handover_rerun")
		modFresh, _ := pyx.JsonObjGet(merged, "mod_fresh_estimated")
		h, _ := handover.(pyx.JsonObj)
		return dbSvEstColdGuard(c, c.SavingsDays(), "", h, modFresh)
	}).(pyx.JsonObj)
}

// dbSvEstColdMarkerNames is cold_guard._marker_paths(directory).
func dbSvEstColdMarkerNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if dbSvEstColdMarkerRe().MatchString(e.Name()) && e.Type().IsRegular() {
			out = append(out, e.Name())
		}
	}
	return out
}

// dbSvEstColdReadMarker is cold_guard._read_marker(path); missing reports
// FileNotFoundError, ok=false any other OSError / ValueError.
func dbSvEstColdReadMarker(path string) (marker pyx.JsonObj, missing, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, os.IsNotExist(err), false
	}
	if !utf8.Valid(raw) || strings.HasPrefix(string(raw), "\xef\xbb\xbf") {
		return nil, false, false
	}
	v, jerr := pyx.JsonLoads(string(raw))
	if jerr == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("db_sv_est_cold_marker_json_unsure")
	}
	o, isObj := v.(pyx.JsonObj)
	if jerr != nil || !isObj {
		return nil, false, false
	}
	return o, false, true
}

// dbSvEstColdLease is cold_guard._marker_lock(facade, directory).
func dbSvEstColdLease(dir string) *platform.PtLease { return PtColdMarkersLease(dir) }

// dbSvEstColdPrune is cold_guard._prune(facade, directory, now).
func dbSvEstColdPrune(dir string, now float64) {
	cutoff := now - 14*86400
	old := func(path string) bool {
		info, err := os.Stat(path)
		return err == nil && float64(info.ModTime().UnixNano())/1e9 < cutoff
	}
	var stale []string
	for _, name := range dbSvEstColdMarkerNames(dir) {
		if path := filepath.Join(dir, name); old(path) {
			stale = append(stale, path)
		}
		if len(stale) == 50 {
			break
		}
	}
	if len(stale) == 0 {
		return
	}
	lease := dbSvEstColdLease(dir)
	if !lease.Acquire() {
		return
	}
	defer lease.Release()
	for _, path := range stale {
		if old(path) {
			_ = os.Remove(path)
		}
	}
}

// DbSvEstColdResolve is cold_guard.resolve(facade, now).
func DbSvEstColdResolve(c *dbcore.DbCtx) {
	now := float64(dbcore.DbEpoch(c.Now()))
	dir := filepath.Join(c.SnapshotDir, "cold-guard")
	dbSvEstColdPrune(dir, now)
	var projects map[string]string
	for _, name := range dbSvEstColdMarkerNames(dir) {
		path := filepath.Join(dir, name)
		marker, _, ok := dbSvEstColdReadMarker(path)
		if !ok {
			continue
		}
		// The pending blocks, by position: previous_blocks[i], or -1 for the marker itself.
		pending := func(b any) (pyx.JsonObj, bool) {
			o, isObj := b.(pyx.JsonObj)
			if !isObj {
				return nil, false
			}
			told, isNum := pyx.PtQNumOf(pyx.PtQGet(o, "told_at", nil))
			choice := pyx.PtQGet(o, "choice", nil)
			return o, isNum && pyx.LE(pyx.I(dbSvEstColdChoiceWindow), pyx.SubN(pyx.Fl(now), told)) &&
				choice != "continue" && choice != "compact"
		}
		prior, _ := pyx.PtQGet(marker, "previous_blocks", []any{}).([]any)
		var at []int
		for i, b := range prior {
			if _, yes := pending(b); yes {
				at = append(at, i)
			}
		}
		if pyx.PtQGet(marker, "kind", nil) == "block" {
			if _, yes := pending(marker); yes {
				at = append(at, -1)
			}
		}
		if len(at) == 0 {
			continue
		}
		if projects == nil {
			projects = dbSvEstColdProjects(c)
		}
		before := collect.ColTailDumpsCompact(marker)
		prior = append([]any(nil), prior...)
		for _, i := range at {
			block := marker
			if i >= 0 {
				block = prior[i].(pyx.JsonObj)
			}
			var project string
			switch id := pyx.PtQGet(block, "project_id", nil).(type) {
			case string:
				project = projects[id]
			case []any, pyx.JsonObj:
				pyx.PtQFail("db_sv_est_cold_project_id") // dict.get(unhashable): TypeError
			}
			outcome := dbSvEstColdChoice(c, project, block)
			var next pyx.JsonObj
			for _, kv := range block {
				if kv.K == "fresh_session_id" || kv.K == "handover" {
					if _, has := pyx.JsonObjGet(outcome, kv.K); !has {
						continue
					}
				}
				next = append(next, kv)
			}
			for _, kv := range outcome {
				next = collect.ColTailObjSet(next, kv.K, kv.V)
			}
			if i >= 0 {
				prior[i] = next
				marker = collect.ColTailObjSet(append(pyx.JsonObj(nil), marker...), "previous_blocks", prior)
			} else {
				marker = next
			}
		}
		after := collect.ColTailDumpsCompact(marker)
		if after != before {
			dbSvEstColdRewrite(dir, path, before, after)
		}
	}
}

// dbSvEstColdRewrite writes the resolved marker under the lease, unless it changed
// meanwhile (cold_guard._write_marker; its OSError / ValueError are swallowed).
func dbSvEstColdRewrite(dir, path, before, after string) {
	lease := dbSvEstColdLease(dir)
	if !lease.Acquire() {
		return
	}
	defer lease.Release()
	current, missing, ok := dbSvEstColdReadMarker(path)
	if !ok && !missing {
		return
	}
	if collect.ColTailDumpsCompact(current) != before {
		return
	}
	_ = platform.WriteFileAtomicSync(path, []byte(after), 0o600)
}

// dbSvEstColdProjects maps _project_id(p) to every real directory under projects/.
func dbSvEstColdProjects(c *dbcore.DbCtx) map[string]string {
	out := map[string]string{}
	root := filepath.Join(c.ClaudeDir, "projects")
	entries, err := os.ReadDir(root)
	if err != nil {
		return out
	}
	for _, e := range entries {
		path := filepath.Join(root, e.Name())
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			sum := sha256.Sum256([]byte(e.Name()))
			out[hex.EncodeToString(sum[:])] = path
		}
	}
	return out
}

// dbSvEstColdRows is cold_guard._rows(facade, path): the main-session rows that carry a
// timestamp, until yield returns false. An error is the OSError of the read.
func dbSvEstColdRows(c *dbcore.DbCtx, path string, yield func(stamp float64, row pyx.JsonObj) bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := bufio.NewReader(f)
	for {
		chunk, err := r.ReadString('\n')
		if err != nil && err != io.EOF {
			return err
		}
		// Text mode: "\r\n" and a lone "\r" end a line too.
		for _, line := range strings.Split(strings.TrimSuffix(strings.TrimSuffix(chunk, "\n"), "\r"), "\r") {
			if !utf8.ValidString(line) {
				pyx.PtQFail("db_sv_est_cold_transcript_bytes") // errors="replace"
			}
			if strings.HasPrefix(line, "\xef\xbb\xbf") {
				continue
			}
			v, jerr := pyx.JsonLoads(line)
			if jerr == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("db_sv_est_cold_transcript_json")
			}
			row, isObj := v.(pyx.JsonObj)
			if jerr != nil || !isObj || pyx.PtQTruthy(pyx.PtQGet(row, "isSidechain", nil)) ||
				pyx.PtQTruthy(pyx.PtQGet(row, "agentId", nil)) || pyx.PtQTruthy(pyx.PtQGet(row, "teamName", nil)) {
				continue
			}
			stamp := quality.KeepwarmEpoch(c.Env, UpsPyOr(pyx.PtQGet(row, "timestamp", nil), pyx.PtQGet(row, "ts", nil)))
			if stamp != nil && !yield(*stamp, row) {
				return nil
			}
		}
		if err == io.EOF {
			return nil
		}
	}
}

// dbSvEstColdUsage is cold_guard._assistant_usage(row).
func dbSvEstColdUsage(row pyx.JsonObj) (usage pyx.JsonObj, model any, ok bool) {
	msg, isMsg := pyx.PtQGet(row, "message", nil).(pyx.JsonObj)
	if pyx.PtQGet(row, "type", nil) != "assistant" || !isMsg {
		return nil, nil, false
	}
	usage, isUsage := pyx.PtQGet(msg, "usage", nil).(pyx.JsonObj)
	model = UpsPyOr(pyx.PtQGet(msg, "model", nil), pyx.PtQGet(row, "model", nil))
	return usage, model, isUsage && len(usage) > 0 && model != "<synthetic>"
}

// dbSvEstColdUserText is cold_guard._user_text(row); ok=false is None.
func dbSvEstColdUserText(row pyx.JsonObj) (string, bool) {
	msg, isMsg := pyx.PtQGet(row, "message", nil).(pyx.JsonObj)
	if pyx.PtQGet(row, "type", nil) != "user" || pyx.PtQTruthy(pyx.PtQGet(row, "isMeta", nil)) ||
		pyx.PtQTruthy(pyx.PtQGet(row, "isCompactSummary", nil)) || !isMsg || pyx.PtQGet(msg, "role", nil) != "user" {
		return "", false
	}
	switch content := pyx.PtQGet(msg, "content", nil).(type) {
	case string:
		head := pyx.StripSpaceLeft(content)
		if strings.HasPrefix(head, "<command-name>") || strings.HasPrefix(head, "<local-command-stdout>") {
			return "", false
		}
		return content, true
	case []any:
		texts := make([]string, 0, len(content))
		for _, part := range content {
			o, isObj := part.(pyx.JsonObj)
			if !isObj || pyx.PtQGet(o, "type", nil) != "text" {
				return "", true
			}
			text, isStr := pyx.PtQGet(o, "text", nil).(string)
			if !isStr {
				return "", true
			}
			texts = append(texts, text)
		}
		return strings.Join(texts, "\n"), true
	}
	return "", true
}

// dbSvEstColdHandover is cold_guard._handover(facade, usage, model).
func dbSvEstColdHandover(usage pyx.JsonObj, model any) pyx.JsonObj {
	splits, _ := pyx.PtQGet(usage, "cache_creation", nil).(pyx.JsonObj)
	count := func(key string) int64 {
		return max(0, pyx.PtQSafeInt(UpsPyOr(pyx.PtQGet(splits, key, nil), pyx.PtQGet(usage, key, nil))))
	}
	hour, short := count("ephemeral_1h_input_tokens"), count("ephemeral_5m_input_tokens")
	total := pyx.PtQSafeInt(pyx.PtQGet(usage, "cache_creation_input_tokens", nil))
	var id any // _model_id(model)
	if s, isStr := model.(string); isStr && UpsColdModelRe().MatchString(s) {
		id = s
	}
	return pyx.JsonObj{
		{K: "model", V: id},
		{K: "context", V: quality.PtQContextTokenCount(usage)},
		{K: "write_1h", V: hour},
		{K: "write_5m", V: short},
		{K: "write_unknown", V: max(0, total-hour-short)},
	}
}

// dbSvEstColdFresh is cold_guard._fresh_session(facade, project, old, block): the one new
// session that re-sent the held prompt inside the choice window, nil for none or two.
func dbSvEstColdFresh(c *dbcore.DbCtx, project, old string, block pyx.JsonObj) pyx.JsonObj {
	fingerprint, isStr := pyx.PtQGet(block, "prompt_fingerprint", nil).(string)
	if !isStr || !dbSvEstColdFingerprintRe().MatchString(fingerprint) {
		return nil
	}
	salt, _, _ := strings.Cut(fingerprint, ":")
	key, err := hex.DecodeString(salt)
	if err != nil {
		return nil
	}
	told, _ := pyx.PtQNumOf(pyx.PtQGet(block, "told_at", nil))
	until := pyx.AddN(told, pyx.I(dbSvEstColdChoiceWindow))
	inWindow := func(stamp float64) bool { return pyx.LE(told, pyx.Fl(stamp)) && pyx.LE(pyx.Fl(stamp), until) }
	entries, err := os.ReadDir(project)
	if err != nil {
		return nil
	}
	var candidate pyx.JsonObj
	for _, e := range entries {
		name := e.Name()
		stem, isLog := strings.CutSuffix(strings.ToLower(name), ".jsonl")
		if !isLog || strings.EqualFold(name, old) || e.Type()&os.ModeSymlink != 0 || !UpsSessionIDRe().MatchString(stem) {
			continue
		}
		stem = name[:len(stem)]
		path := filepath.Join(project, name)
		info, err := os.Stat(path)
		if err != nil || pyx.LT(pyx.Fl(float64(info.ModTime().UnixNano())/1e9), told) {
			continue
		}
		matched, twice := false, false
		var handover pyx.JsonObj
		readErr := dbSvEstColdRows(c, path, func(stamp float64, row pyx.JsonObj) bool {
			usage, model, isReply := dbSvEstColdUsage(row)
			if matched { // the first reply after the re-sent prompt prices the handover
				if isReply {
					handover = dbSvEstColdHandover(usage, model)
					return false
				}
				return true
			}
			if !inWindow(stamp) || isReply {
				return false
			}
			prompt, isPrompt := dbSvEstColdUserText(row)
			if !isPrompt {
				return true
			}
			digest := collect.ColBlake2bKeyed([]byte(pyx.StripSpace(prompt)), key, 32)
			if salt+":"+hex.EncodeToString(digest) != fingerprint {
				return false
			}
			matched, twice = true, candidate != nil
			return !twice
		})
		if twice {
			return nil // two sessions re-sent the same held prompt
		}
		if matched {
			// A read error while looking for the reply keeps the candidate without one.
			candidate = pyx.JsonObj{{K: "fresh_session_id", V: stem}}
			if handover != nil && readErr == nil {
				candidate = append(candidate, pyx.JsonKV{K: "handover", V: handover})
			}
		}
	}
	return candidate
}

// dbSvEstColdChoice is cold_guard._choice(facade, project, block); project "" is None.
func dbSvEstColdChoice(c *dbcore.DbCtx, project string, block pyx.JsonObj) pyx.JsonObj {
	unknown := pyx.JsonObj{{K: "choice", V: "unknown"}}
	sid, isStr := pyx.PtQGet(block, "session_id", nil).(string)
	if project == "" || !isStr || !UpsSessionIDRe().MatchString(sid) {
		return unknown
	}
	old := filepath.Join(project, sid+".jsonl")
	if info, err := os.Lstat(old); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return unknown
	}
	told, _ := pyx.PtQNumOf(pyx.PtQGet(block, "told_at", nil))
	until := pyx.AddN(told, pyx.I(dbSvEstColdChoiceWindow))
	compact, answered := false, false
	err := dbSvEstColdRows(c, old, func(stamp float64, row pyx.JsonObj) bool {
		if !pyx.LE(told, pyx.Fl(stamp)) || !pyx.LE(pyx.Fl(stamp), until) {
			return true
		}
		if pyx.PtQGet(row, "type", nil) == "system" && pyx.PtQGet(row, "subtype", nil) == "compact_boundary" {
			compact = true
		}
		_, _, answered = dbSvEstColdUsage(row)
		return !answered
	})
	switch {
	case answered && compact:
		return pyx.JsonObj{{K: "choice", V: "compact"}}
	case answered:
		return pyx.JsonObj{{K: "choice", V: "continue"}}
	case err != nil:
		return unknown
	}
	if fresh := dbSvEstColdFresh(c, project, sid+".jsonl", block); fresh != nil {
		return append(pyx.JsonObj{{K: "choice", V: "fresh"}}, fresh...)
	}
	return unknown
}
