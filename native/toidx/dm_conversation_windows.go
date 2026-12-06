//go:build windows

package main

// dm_conversation_windows.go: `toidx conversation <session-id> --json`, the
// daemon's per-turn breakdown (cli.py "conversation" with
// quality_archive._find_session_jsonl_by_id and sessions.parse_session_turns).
// The turns themselves are turns.go, priced with the collect context. The text
// table and the "current session" form (no id) exit 75: still Python.

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/valyala/fastjson"
)

// dmSafeSessionID is sanitize_session_id ("" for "unknown").
func dmSafeSessionID(sid string) string {
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			return r
		}
		return -1
	}, sid)
	if len(safe) < 6 || safe == "unknown" {
		return ""
	}
	return safe
}

func dmFindSession(claudeDir, sid string) string {
	safe := dmSafeSessionID(sid)
	if safe == "" {
		return ""
	}
	projects := filepath.Join(claudeDir, "projects")
	for _, name := range dmSortedNames(projects) {
		dir := filepath.Join(projects, name)
		if !dmIsDir(dir) {
			continue
		}
		if p := filepath.Join(dir, safe+".jsonl"); ssStructExists(p) {
			return p
		}
	}
	return ""
}

func runConversation(args []string) (code int) {
	sid := ""
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			sid = a
			break
		}
	}
	if sid == "" || !containsStr(args, "--json") {
		return dmExitHandoff
	}
	defer func() {
		if r := recover(); r != nil {
			switch r.(type) {
			case colHandoff, ptQUnsure:
				code = dmExitHandoff
			default:
				panic(r)
			}
		}
	}()
	e, ok := newColEnvLive(time.Now())
	if !ok {
		return dmExitHandoff
	}
	ptPluginRoot = exFindPluginRoot() // pricing/prices.json
	out := ptTextStdout(os.Stdout)
	path := dmFindSession(e.claudeDir, sid)
	if path == "" {
		_, _ = io.WriteString(out, "[Error] Session '"+sid+"' not found.\n")
		return 1
	}
	turns, ok := dmTurns(e, path)
	if !ok {
		return dmExitHandoff
	}
	_, _ = io.WriteString(out, pyDumpsIndent(turns, true)+"\n")
	return 0
}

// dmTurns is parse_session_turns(path) as a JSON value.
func dmTurns(e *colEnv, path string) (any, bool) {
	if e.CacheRoot == "" {
		return nil, false
	}
	colComputeCacheOnce.Do(func() { initComputeCache(e.CacheRoot) })
	job := computeJob{kind: "turns", src: colPathKey(path)}
	var p fastjson.Parser
	changed := 0
	for rounds := 0; rounds < colModelRoundsMax+3; rounds++ {
		line := computeOne(colBuildComputeCtx(e, nil), e.CacheRoot, job, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Reason string   `json:"reason"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			return nil, false
		}
		switch {
		case h.Status == "ok":
			v, err := pyJSONLoads(string(body))
			return v, err == nil
		case h.Status == "need_models":
			colBuildComputeCtx(e, h.Models)
		case (h.Reason == "projection" || h.Reason == "stat") && changed < 2:
			changed++ // a live transcript changed under the projection
		default:
			return nil, false
		}
	}
	return nil, false
}
