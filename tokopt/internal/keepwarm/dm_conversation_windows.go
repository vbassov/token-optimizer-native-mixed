//go:build windows

package keepwarm

import (
	"bytes"
	"encoding/json"
	"os"

	"github.com/valyala/fastjson"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"
)

// DmTurns is parse_session_turns(path) as a JSON value.
func DmTurns(e *store.ColEnv, path string) (any, bool) { return ColTurns(e, path) }

// dmTurnsLarge is parse_session_turns(path) for a transcript over
// LARGE_BYTES: native_compute.turns misses, so Python reads it through
// transcript_stream.open_transcript (one pass of the transcript index, which
// it advances). The indexed lines are projected with the "turns" profile into
// a temporary file and transcript.ComputeTurns runs over that (no cache: the index may
// still be catching up). What the index reader refuses is ok=false.
func dmTurnsLarge(e *store.ColEnv, path string) (v any, ok bool) {
	if _, handed := platform.CatchAs[store.ColHandoff](func() { v, ok = dmTurnsLargeRaw(e, path) }); handed {
		return nil, false
	}
	return v, ok
}

func dmTurnsLargeRaw(e *store.ColEnv, path string) (v any, ok bool) {
	r, err := quality.ColTSOpenIndexed(path)
	if err != nil {
		return []any{}, true // except (PermissionError, OSError): no turns
	}
	proj := ColProjectTemp(r, transcript.ProjectTurns)
	defer os.Remove(proj)
	job := transcript.ComputeJob{Kind: "turns", Src: ColPathKey(path)}
	var p fastjson.Parser
	for rounds := 0; rounds < ColModelRoundsMax; rounds++ {
		line := ColComputeProjFile(ColBuildComputeCtx(e, nil), job, proj, &p)
		head, body, _ := bytes.Cut(line, []byte{'\t'})
		var h struct {
			Status string   `json:"status"`
			Models []string `json:"models"`
		}
		if json.Unmarshal(head, &h) != nil {
			return nil, false
		}
		switch h.Status {
		case "ok":
			v, err := pyx.JsonLoads(string(body))
			return v, err == nil
		case "need_models":
			ColBuildComputeCtx(e, h.Models)
		default:
			return nil, false
		}
	}
	return nil, false
}
