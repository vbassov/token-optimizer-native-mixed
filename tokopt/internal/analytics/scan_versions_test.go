//go:build windows

package analytics

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/valyala/fastjson"
)

// scanGolden is, per cached scan, the version it had and the digest of what it
// returned for scanFixture at that version. TestScanVersionsPinned fails when a
// scan's output changes and its version in scan_versions.go was not bumped: a
// cached entry from an older release would otherwise be served as if the new
// code had computed it. When it fails, bump the scan's version, then record the
// version and the digest the failure prints here.
var scanGolden = map[string]struct {
	version int64
	digest  string
}{
	// Literal numbers, never the constants: the test compares the two.
	"session":              {1, "fa956ebb5b2bbe9a2e313218"},
	"turns":                {1, "222c147bf0d1db8868d384b4"},
	"product":              {1, "2947d31296f33fa429d33d66"},
	"counted":              {1, "ae07b47838ee90d525cf9a07"},
	"gap-lean-compactions": {1, "f1eacfb70ab6940c1d94ef95"},
	"product-extract":      {1, "db2548b5e5490f30062301f9"},
}

// scanFixture is one synthetic Claude Code transcript that walks the paths the
// scans read: usage with and without a TTL split, two models, tools (Read,
// Bash, Skill, Task, an MCP server), a tool result, a compaction, an initial
// skill listing and the deferred-tools / MCP-instructions deltas.
var scanFixture = strings.Join([]string{
	`{"type":"user","uuid":"u1","parentUuid":null,"sessionId":"s1","timestamp":"2026-11-02T10:00:00.000Z","cwd":"C:\\proj","version":"2.1.30","gitBranch":"main","message":{"role":"user","content":"fix the parser bug in a.go"}}`,
	`{"type":"attachment","uuid":"at1","parentUuid":"u1","sessionId":"s1","timestamp":"2026-11-02T10:00:00.500Z","attachment":{"type":"skill_listing","isInitial":true,"skillCount":2,"content":"- review: reviews code\n- plan: plans work"}}`,
	`{"type":"attachment","uuid":"at2","parentUuid":"at1","sessionId":"s1","timestamp":"2026-11-02T10:00:00.600Z","attachment":{"type":"deferred_tools_delta","addedNames":["mcp__docs__search"],"addedLines":["mcp__docs__search: search the docs"],"removedNames":[]}}`,
	`{"type":"attachment","uuid":"at3","parentUuid":"at2","sessionId":"s1","timestamp":"2026-11-02T10:00:00.700Z","attachment":{"type":"mcp_instructions_delta","addedNames":["docs"],"addedBlocks":["Use docs for library questions."],"removedNames":[]}}`,
	`{"type":"assistant","uuid":"a1","parentUuid":"at3","sessionId":"s1","timestamp":"2026-11-02T10:00:05.000Z","requestId":"req_1","message":{"id":"msg_1","model":"claude-sonnet-4-5","role":"assistant","type":"message","content":[{"type":"text","text":"Reading the file."},{"type":"tool_use","id":"toolu_1","name":"Read","input":{"file_path":"C:\\proj\\a.go"}}],"usage":{"input_tokens":120,"output_tokens":40,"cache_read_input_tokens":15000,"cache_creation_input_tokens":3000,"cache_creation":{"ephemeral_1h_input_tokens":1000,"ephemeral_5m_input_tokens":2000},"service_tier":"standard"}}}`,
	`{"type":"user","uuid":"u2","parentUuid":"a1","sessionId":"s1","timestamp":"2026-11-02T10:00:06.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"package main\n\nfunc parse() {}\n"}]},"toolUseResult":{"type":"text","file":{"filePath":"C:\\proj\\a.go","content":"package main\n","numLines":3}}}`,
	`{"type":"assistant","uuid":"a2","parentUuid":"u2","sessionId":"s1","timestamp":"2026-11-02T10:00:09.000Z","requestId":"req_2","message":{"id":"msg_2","model":"claude-sonnet-4-5","role":"assistant","type":"message","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{"command":"go test ./..."}},{"type":"tool_use","id":"toolu_3","name":"Skill","input":{"skill":"review"}},{"type":"tool_use","id":"toolu_4","name":"mcp__docs__search","input":{"q":"parser"}}],"usage":{"input_tokens":80,"output_tokens":60,"cache_read_input_tokens":18000,"cache_creation_input_tokens":500}}}`,
	`{"type":"user","uuid":"u3","parentUuid":"a2","sessionId":"s1","timestamp":"2026-11-02T10:00:12.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_2","content":"ok"},{"type":"tool_result","tool_use_id":"toolu_3","content":"Launching skill: review"},{"type":"tool_result","tool_use_id":"toolu_4","content":"found 3 results"}]}}`,
	`{"type":"assistant","uuid":"a3","parentUuid":"u3","sessionId":"s1","timestamp":"2026-11-02T10:01:00.000Z","requestId":"req_3","message":{"id":"msg_3","model":"claude-sonnet-4-5","role":"assistant","type":"message","content":[{"type":"tool_use","id":"toolu_5","name":"Task","input":{"subagent_type":"general-purpose","description":"check tests","prompt":"run the tests"}}],"usage":{"input_tokens":50,"output_tokens":30,"cache_read_input_tokens":19000,"cache_creation_input_tokens":200}}}`,
	`{"type":"user","uuid":"u4","parentUuid":"a3","sessionId":"s1","timestamp":"2026-11-02T10:03:00.000Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_5","content":[{"type":"text","text":"all tests pass"}]}]},"toolUseResult":{"status":"completed","totalTokens":12000,"totalDurationMs":90000,"totalToolUseCount":4}}`,
	`{"type":"system","subtype":"compact_boundary","uuid":"c1","parentUuid":"u4","sessionId":"s1","timestamp":"2026-11-02T11:00:00.000Z","content":"Conversation compacted","compactMetadata":{"trigger":"auto","preTokens":150000}}`,
	`{"type":"user","uuid":"u5","parentUuid":"c1","sessionId":"s1","timestamp":"2026-11-02T11:00:01.000Z","isCompactSummary":true,"isVisibleInTranscriptOnly":true,"message":{"role":"user","content":"This session is being continued from a previous conversation."}}`,
	`{"type":"user","uuid":"u6","parentUuid":"u5","sessionId":"s1","timestamp":"2026-11-03T09:00:00.000Z","message":{"role":"user","content":"now write the docs"}}`,
	`{"type":"assistant","uuid":"a4","parentUuid":"u6","sessionId":"s1","timestamp":"2026-11-03T09:00:20.000Z","requestId":"req_4","message":{"id":"msg_4","model":"claude-opus-4-1","role":"assistant","type":"message","content":[{"type":"text","text":"Done."}],"usage":{"input_tokens":3000,"output_tokens":900,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
	`{"type":"assistant","uuid":"a4b","parentUuid":"u6","sessionId":"s1","timestamp":"2026-11-03T09:00:21.000Z","requestId":"req_4","message":{"id":"msg_4","model":"claude-opus-4-1","role":"assistant","type":"message","content":[{"type":"text","text":"Done, really."}],"usage":{"input_tokens":3000,"output_tokens":950,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`,
}, "\n") + "\n"

func scanFixtureCtx() *transcript.ComputeCtx {
	card := func(in, out float64) *transcript.PriceCard {
		return &transcript.PriceCard{Kind: "claude", Priced: true, Rates: map[string]float64{
			"input": in, "output": out, "cache_read": in / 10, "cache_write": in * 1.25, "cache_write_1h": in * 2}}
	}
	c := &transcript.ComputeCtx{V: 2, Models: map[string]*transcript.PriceCard{
		"claude-sonnet-4-5": card(3, 15), "claude-opus-4-1": card(15, 75), "unknown": transcript.NoneCard, "<synthetic>": transcript.NoneCard}}
	c.Skills.OK = true
	c.Skills.Names = []string{"review", "plan"}
	c.Skills.NameToDir = map[string]string{}
	c.TZ = [][2]int64{{0, -3 * 3600}}
	c.TZMax = 1 << 40
	c.Prepare()
	return c
}

// scanOutputs runs every cached scan over the fixture; compute kinds must
// answer "ok", or the fixture no longer reaches the scan's code.
func scanOutputs(t *testing.T) map[string][]byte {
	t.Helper()
	saved := transcript.ComputeDB
	transcript.ComputeDB = nil // no cache: every scan runs
	t.Cleanup(func() { transcript.ComputeDB = saved })
	path := filepath.Join(t.TempDir(), "11111111-2222-3333-4444-555555555555.jsonl")
	if err := os.WriteFile(path, []byte(scanFixture), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := scanFixtureCtx()
	out := map[string][]byte{}
	var p fastjson.Parser
	compute := func(kind, reason, ws, we string) []byte {
		line := transcript.ComputeOne(ctx, transcript.ComputeJob{Kind: kind, Src: path, Reason: reason, Ws: ws, We: we}, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(head, &h); err != nil || h.Status != "ok" {
			t.Fatalf("%s: %s (the fixture must reach the scan)", kind, head)
		}
		return body
	}
	out["session"] = bytes.Join([][]byte{
		compute("session", "", "", ""),
		compute("session", "", "2026-11-03T00:00:00+00:00", "2026-11-04T00:00:00+00:00"),
	}, []byte{0})
	out["turns"] = compute("turns", "", "", "")
	out["product"] = compute("product", "", "", "")
	out["counted"] = bytes.Join([][]byte{compute("counted", "0", "", ""), compute("counted", "1", "", "")}, []byte{0})
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	direct := transcript.ComputeCounted(f, false, &p)
	f.Close()
	if !bytes.Equal(direct, bytes.Split(out["counted"], []byte{0})[0]) {
		t.Fatal("the dashboard's counted entry and compute kind counted differ: give them separate versions")
	}
	gl, ok := dbGapLeanScanCompactions(path)
	if !ok {
		t.Fatal("gap-lean-compactions: scan failed")
	}
	// %#v names the type's package; the digest was recorded when it was "main".
	out["gap-lean-compactions"] = []byte(strings.ReplaceAll(fmt.Sprintf("%#v", gl), "analytics.", "main."))
	x, _ := dbPlanProductExtract(path, &p, nil)
	if !x.OK || len(x.Recs) == 0 {
		t.Fatalf("product-extract: %+v (the fixture must reach the scan)", x)
	}
	b, err := json.Marshal(x)
	if err != nil {
		t.Fatal(err)
	}
	out["product-extract"] = b
	return out
}

func TestScanVersionsPinned(t *testing.T) {
	for name, data := range scanOutputs(t) {
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:12])
		g, ok := scanGolden[name]
		if !ok {
			t.Errorf("%s: no scanGolden entry", name)
			continue
		}
		cur := map[string]int64{"session": transcript.ScanVerSession, "turns": transcript.ScanVerTurns, "product": transcript.ScanVerProduct,
			"counted": transcript.ScanVerCounted, "gap-lean-compactions": transcript.ScanVerGapLean, "product-extract": dbPlanProductXVersion}[name]
		switch {
		case got == g.digest && cur == g.version:
		case cur == g.version:
			t.Errorf("%s: its output changed (digest %s, recorded %q) but its version is still %d: "+
				"bump it in scan_versions.go, then set scanGolden[%q] = {%d, %q}", name, got, g.digest, cur, name, cur+1, got)
		default:
			t.Errorf("%s: version %d: set scanGolden[%q] = {%d, %q}", name, cur, name, cur, got)
		}
	}
}
