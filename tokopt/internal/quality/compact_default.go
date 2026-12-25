package quality

// Where Claude Code compacts when the user set no window (issue #396). Since
// 2.1.334 it uses a 400K window on current native 1M models and compacts at
// about 367K; before that, on the 4.6 models and with
// CLAUDE_AUTOCOMPACT_PCT_OVERRIDE set, it counts from the full 1M (967K).
// code.claude.com/docs/en/model-config

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	// PtQCompactWindow1MDefault is where a current 1M model compacts by itself.
	PtQCompactWindow1MDefault = 367_000
	// PtQCompactWindow1MFull is where it compacts when it counts from the full 1M.
	PtQCompactWindow1MFull = 967_000

	compactTunedWindow = 400_000
)

type hostVersion [3]int

func (v hostVersion) before(o hostVersion) bool {
	for i := range v {
		if v[i] != o[i] {
			return v[i] < o[i]
		}
	}
	return false
}

var (
	hostTuned    = hostVersion{2, 1, 334} // first with the 400K default
	hostSuffixes = hostVersion{2, 1, 304} // first that reads "400k" and "1M"

	hostVersionRe    = regexp.MustCompile(`^(\d{1,6})[.-](\d{1,6})[.-](\d{1,6})`)
	hostAgentRe      = regexp.MustCompile(`claude-code[-_](\d.*)$`)
	compactSuffixRe  = regexp.MustCompile(`^\+?(\d{1,12}(?:\.\d{1,12})?)([kKmM])$`)
	compactNative1M  = regexp.MustCompile(`^claude-(?:fable|mythos|opus|sonnet|haiku)(?:-|$)`)
	compactPlain46Re = regexp.MustCompile(`-4-6(?:\D|$)`)
)

func parseHostVersion(s string) (v hostVersion, ok bool) {
	m := hostVersionRe.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

// envHostVersion is the Claude Code version AI_AGENT names.
func envHostVersion(e *platform.Env) (hostVersion, bool) {
	raw, _ := e.Getenv("AI_AGENT")
	if m := hostAgentRe.FindStringSubmatch(raw); m != nil {
		return parseHostVersion(m[1])
	}
	return hostVersion{}, false
}

// envHostBefore: the version is known and older than v (an unknown one counts
// as current).
func envHostBefore(e *platform.Env, v hostVersion) bool {
	have, ok := envHostVersion(e)
	return ok && have.before(v)
}

// CompactWindowDefault is where a 1M model compacts with no window set.
// percent: CLAUDE_AUTOCOMPACT_PCT_OVERRIDE is in force.
func CompactWindowDefault(e *platform.Env, model string, percent bool) int64 {
	if percent || compactPlain46Re.MatchString(ptCanonicalCompactModelID(model)) || envHostBefore(e, hostTuned) {
		return PtQCompactWindow1MFull
	}
	return PtQCompactWindow1MDefault
}

// parseCompactWindowEnv reads CLAUDE_CODE_AUTO_COMPACT_WINDOW (nil: not a window).
func parseCompactWindowEnv(e *platform.Env, raw string, present bool) *big.Int {
	if m := compactSuffixRe.FindStringSubmatch(pyx.StripSpace(raw)); present && m != nil && !envHostBefore(e, hostSuffixes) {
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			return nil
		}
		unit := 1_000.0
		if strings.EqualFold(m[2], "m") {
			unit = 1_000_000
		}
		if n = float64(n * unit); n < 1 {
			return nil
		}
		return ptQBigOfFloat(n)
	}
	return PtParseCompactWindowValue(raw, present)
}

// TunedCompactWindow is Claude Code's own 400K window when the session at
// transcript certainly compacts by it, else 0: an unknown or older version,
// another model, a window the user set, or auto-compaction off. For display
// only: scores and nudges keep the model window.
func TunedCompactWindow(e *platform.Env, model, transcript string, w ptQCompactWindow) int64 {
	canon := ptCanonicalCompactModelID(model)
	if w.UserOverride || w.ModelWindow < 1_000_000 || !compactNative1M.MatchString(canon) || compactPlain46Re.MatchString(canon) {
		return 0
	}
	v, ok := transcriptHostVersion(transcript)
	if !ok {
		v, ok = envHostVersion(e)
	}
	if !ok || v.before(hostTuned) || autoCompactOff(e) {
		return 0
	}
	return compactTunedWindow
}

func autoCompactOff(e *platform.Env) bool {
	for _, name := range []string{"DISABLE_AUTO_COMPACT", "DISABLE_COMPACT"} {
		v, _ := ResolveFeatureEnv(e, name)
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on":
			return true
		}
	}
	v, _ := pyx.DictGet(ReadSettingsJSON(e), "autoCompactEnabled")
	on, isBool := v.(bool)
	return isBool && !on
}

// transcriptHostVersion is the version on the last row that names one, within
// the transcript's last MiB.
func transcriptHostVersion(path string) (hostVersion, bool) {
	f, err := os.Open(path)
	if err != nil {
		return hostVersion{}, false
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return hostVersion{}, false
	}
	const tail = 1 << 20
	data, err := io.ReadAll(io.NewSectionReader(f, max(0, st.Size()-tail), tail))
	if err != nil {
		return hostVersion{}, false
	}
	for len(data) > 0 {
		i := bytes.LastIndexByte(data, '\n')
		line := data[i+1:]
		data = data[:max(i, 0)]
		if !bytes.Contains(line, []byte(`"version"`)) {
			continue
		}
		var row struct {
			Version string `json:"version"`
		}
		if json.Unmarshal(line, &row) != nil {
			continue
		}
		if v, ok := parseHostVersion(row.Version); ok {
			return v, true
		}
	}
	return hostVersion{}, false
}
