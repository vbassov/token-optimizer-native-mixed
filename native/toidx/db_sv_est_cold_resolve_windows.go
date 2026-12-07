//go:build windows

package main

// db_sv_est_cold_resolve_windows.go: cold_guard.on_savings_refresh as far as the
// cold_guard_estimated line goes. _dashboard_savings_data runs it after the merged view:
// resolve(facade, now) reconciles the held prompts from transcript evidence (it prunes old
// markers and rewrites changed ones), then the estimate is taken again and that is the
// published line. The merged view (dbSvEstMerged) keeps the value from before.

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// dbSvEstColdRefresh is the cold_guard_estimated value on_savings_refresh leaves in the
// dashboard payload, memoized per build. The merged view must be computed first.
func dbSvEstColdRefresh(c *dbCtx) pyObj {
	merged := dbSvEstMerged(c, dbSvCoreDays, "")
	return c.Memo("db_sv_est.cold_refresh", func() any {
		dbSvEstColdResolve(c)
		handover, _ := pyObjGet(merged, "handover_rerun")
		modFresh, _ := pyObjGet(merged, "mod_fresh_estimated")
		h, _ := handover.(pyObj)
		return dbSvEstColdGuard(c, dbSvCoreDays, "", h, modFresh)
	}).(pyObj)
}

// dbSvEstColdMarkerNames is cold_guard._marker_paths(directory).
func dbSvEstColdMarkerNames(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if dbSvEstColdMarkerRe.MatchString(e.Name()) && e.Type().IsRegular() {
			out = append(out, e.Name())
		}
	}
	return out
}

// dbSvEstColdReadMarker is cold_guard._read_marker(path); missing reports
// FileNotFoundError, ok=false any other OSError / ValueError.
func dbSvEstColdReadMarker(path string) (marker pyObj, missing, ok bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, os.IsNotExist(err), false
	}
	if !utf8.Valid(raw) || strings.HasPrefix(string(raw), "\xef\xbb\xbf") {
		return nil, false, false
	}
	v, jerr := pyJSONLoads(string(raw))
	if jerr == errPyJSONUnsure {
		ptQFail("db_sv_est_cold_marker_json_unsure")
	}
	o, isObj := v.(pyObj)
	if jerr != nil || !isObj {
		return nil, false, false
	}
	return o, false, true
}

// dbSvEstColdLease is cold_guard._marker_lock(facade, directory).
func dbSvEstColdLease(dir string) *ptLease {
	lease := newPtLease(filepath.Join(dir, ".markers.lease"), 0.025, true)
	lease.reclaimReleased = true
	return lease
}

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
	if !lease.acquire() {
		return
	}
	defer lease.release()
	for _, path := range stale {
		if old(path) {
			_ = os.Remove(path)
		}
	}
}

// dbSvEstColdResolve is cold_guard.resolve(facade, now).
func dbSvEstColdResolve(c *dbCtx) {
	now := float64(dbEpoch(c.Now()))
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
		pending := func(b any) (pyObj, bool) {
			o, isObj := b.(pyObj)
			if !isObj {
				return nil, false
			}
			told, isNum := ptQNumOf(ptQGet(o, "told_at", nil))
			choice := ptQGet(o, "choice", nil)
			return o, isNum && pyLE(pyI(dbSvEstColdChoiceWindow), pySubN(pyFl(now), told)) &&
				choice != "continue" && choice != "compact"
		}
		prior, _ := ptQGet(marker, "previous_blocks", []any{}).([]any)
		var at []int
		for i, b := range prior {
			if _, yes := pending(b); yes {
				at = append(at, i)
			}
		}
		if ptQGet(marker, "kind", nil) == "block" {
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
		before := colTailDumpsCompact(marker)
		prior = append([]any(nil), prior...)
		for _, i := range at {
			block := marker
			if i >= 0 {
				block = prior[i].(pyObj)
			}
			var project string
			switch id := ptQGet(block, "project_id", nil).(type) {
			case string:
				project = projects[id]
			case []any, pyObj:
				ptQFail("db_sv_est_cold_project_id") // dict.get(unhashable): TypeError
			}
			outcome := dbSvEstColdChoice(c, project, block)
			var next pyObj
			for _, kv := range block {
				if kv.k == "fresh_session_id" || kv.k == "handover" {
					if _, has := pyObjGet(outcome, kv.k); !has {
						continue
					}
				}
				next = append(next, kv)
			}
			for _, kv := range outcome {
				next = colTailObjSet(next, kv.k, kv.v)
			}
			if i >= 0 {
				prior[i] = next
				marker = colTailObjSet(append(pyObj(nil), marker...), "previous_blocks", prior)
			} else {
				marker = next
			}
		}
		after := colTailDumpsCompact(marker)
		if after != before {
			dbSvEstColdRewrite(dir, path, before, after)
		}
	}
}

// dbSvEstColdRewrite writes the resolved marker under the lease, unless it changed
// meanwhile (cold_guard._write_marker; its OSError / ValueError are swallowed).
func dbSvEstColdRewrite(dir, path, before, after string) {
	lease := dbSvEstColdLease(dir)
	if !lease.acquire() {
		return
	}
	defer lease.release()
	current, missing, ok := dbSvEstColdReadMarker(path)
	if !ok && !missing {
		return
	}
	if colTailDumpsCompact(current) != before {
		return
	}
	tmp, err := os.CreateTemp(dir, ".marker-")
	if err != nil {
		return
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(after)
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil && closeErr == nil {
		_ = os.Rename(tmp.Name(), path)
	}
}

// dbSvEstColdProjects maps _project_id(p) to every real directory under projects/.
func dbSvEstColdProjects(c *dbCtx) map[string]string {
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
func dbSvEstColdRows(c *dbCtx, path string, yield func(stamp float64, row pyObj) bool) error {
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
				ptQFail("db_sv_est_cold_transcript_bytes") // errors="replace"
			}
			if strings.HasPrefix(line, "\xef\xbb\xbf") {
				continue
			}
			v, jerr := pyJSONLoads(line)
			if jerr == errPyJSONUnsure {
				ptQFail("db_sv_est_cold_transcript_json")
			}
			row, isObj := v.(pyObj)
			if jerr != nil || !isObj || ptQTruthy(ptQGet(row, "isSidechain", nil)) ||
				ptQTruthy(ptQGet(row, "agentId", nil)) || ptQTruthy(ptQGet(row, "teamName", nil)) {
				continue
			}
			stamp := c.Env.keepwarmEpoch(upsPyOr(ptQGet(row, "timestamp", nil), ptQGet(row, "ts", nil)))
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
func dbSvEstColdUsage(row pyObj) (usage pyObj, model any, ok bool) {
	msg, isMsg := ptQGet(row, "message", nil).(pyObj)
	if ptQGet(row, "type", nil) != "assistant" || !isMsg {
		return nil, nil, false
	}
	usage, isUsage := ptQGet(msg, "usage", nil).(pyObj)
	model = upsPyOr(ptQGet(msg, "model", nil), ptQGet(row, "model", nil))
	return usage, model, isUsage && len(usage) > 0 && model != "<synthetic>"
}

// dbSvEstColdUserText is cold_guard._user_text(row); ok=false is None.
func dbSvEstColdUserText(row pyObj) (string, bool) {
	msg, isMsg := ptQGet(row, "message", nil).(pyObj)
	if ptQGet(row, "type", nil) != "user" || ptQTruthy(ptQGet(row, "isMeta", nil)) ||
		ptQTruthy(ptQGet(row, "isCompactSummary", nil)) || !isMsg || ptQGet(msg, "role", nil) != "user" {
		return "", false
	}
	switch content := ptQGet(msg, "content", nil).(type) {
	case string:
		head := pyLstrip(content)
		if strings.HasPrefix(head, "<command-name>") || strings.HasPrefix(head, "<local-command-stdout>") {
			return "", false
		}
		return content, true
	case []any:
		texts := make([]string, 0, len(content))
		for _, part := range content {
			o, isObj := part.(pyObj)
			if !isObj || ptQGet(o, "type", nil) != "text" {
				return "", true
			}
			text, isStr := ptQGet(o, "text", nil).(string)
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
func dbSvEstColdHandover(usage pyObj, model any) pyObj {
	splits, _ := ptQGet(usage, "cache_creation", nil).(pyObj)
	count := func(key string) int64 {
		return max(0, ptQSafeInt(upsPyOr(ptQGet(splits, key, nil), ptQGet(usage, key, nil))))
	}
	hour, short := count("ephemeral_1h_input_tokens"), count("ephemeral_5m_input_tokens")
	total := ptQSafeInt(ptQGet(usage, "cache_creation_input_tokens", nil))
	var id any // _model_id(model)
	if s, isStr := model.(string); isStr && upsColdModelRe.MatchString(s) {
		id = s
	}
	return pyObj{
		{"model", id},
		{"context", ptQContextTokenCount(usage)},
		{"write_1h", hour},
		{"write_5m", short},
		{"write_unknown", max(0, total-hour-short)},
	}
}

// dbSvEstColdFresh is cold_guard._fresh_session(facade, project, old, block): the one new
// session that re-sent the held prompt inside the choice window, nil for none or two.
func dbSvEstColdFresh(c *dbCtx, project, old string, block pyObj) pyObj {
	fingerprint, isStr := ptQGet(block, "prompt_fingerprint", nil).(string)
	if !isStr || !dbSvEstColdFingerprintRe.MatchString(fingerprint) {
		return nil
	}
	salt, _, _ := strings.Cut(fingerprint, ":")
	key, err := hex.DecodeString(salt)
	if err != nil {
		return nil
	}
	told, _ := ptQNumOf(ptQGet(block, "told_at", nil))
	until := pyAddN(told, pyI(dbSvEstColdChoiceWindow))
	inWindow := func(stamp float64) bool { return pyLE(told, pyFl(stamp)) && pyLE(pyFl(stamp), until) }
	entries, err := os.ReadDir(project)
	if err != nil {
		return nil
	}
	var candidate pyObj
	for _, e := range entries {
		name := e.Name()
		stem, isLog := strings.CutSuffix(strings.ToLower(name), ".jsonl")
		if !isLog || strings.EqualFold(name, old) || e.Type()&os.ModeSymlink != 0 || !upsSessionIDRe.MatchString(stem) {
			continue
		}
		stem = name[:len(stem)]
		path := filepath.Join(project, name)
		info, err := os.Stat(path)
		if err != nil || pyLT(pyFl(float64(info.ModTime().UnixNano())/1e9), told) {
			continue
		}
		matched, twice := false, false
		var handover pyObj
		readErr := dbSvEstColdRows(c, path, func(stamp float64, row pyObj) bool {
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
			digest := colBlake2bKeyed([]byte(pyStrip(prompt)), key, 32)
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
			candidate = pyObj{{"fresh_session_id", stem}}
			if handover != nil && readErr == nil {
				candidate = append(candidate, pyKV{"handover", handover})
			}
		}
	}
	return candidate
}

// dbSvEstColdChoice is cold_guard._choice(facade, project, block); project "" is None.
func dbSvEstColdChoice(c *dbCtx, project string, block pyObj) pyObj {
	unknown := pyObj{{"choice", "unknown"}}
	sid, isStr := ptQGet(block, "session_id", nil).(string)
	if project == "" || !isStr || !upsSessionIDRe.MatchString(sid) {
		return unknown
	}
	old := filepath.Join(project, sid+".jsonl")
	if info, err := os.Lstat(old); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return unknown
	}
	told, _ := ptQNumOf(ptQGet(block, "told_at", nil))
	until := pyAddN(told, pyI(dbSvEstColdChoiceWindow))
	compact, answered := false, false
	err := dbSvEstColdRows(c, old, func(stamp float64, row pyObj) bool {
		if !pyLE(told, pyFl(stamp)) || !pyLE(pyFl(stamp), until) {
			return true
		}
		if ptQGet(row, "type", nil) == "system" && ptQGet(row, "subtype", nil) == "compact_boundary" {
			compact = true
		}
		_, _, answered = dbSvEstColdUsage(row)
		return !answered
	})
	switch {
	case answered && compact:
		return pyObj{{"choice", "compact"}}
	case answered:
		return pyObj{{"choice", "continue"}}
	case err != nil:
		return unknown
	}
	if fresh := dbSvEstColdFresh(c, project, sid+".jsonl", block); fresh != nil {
		return append(pyObj{{"choice", "fresh"}}, fresh...)
	}
	return unknown
}
