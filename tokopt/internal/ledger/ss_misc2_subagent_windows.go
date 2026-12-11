//go:build windows

package ledger

import (
	"strconv"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

// SsMisc2CCFloor is _SUBAGENT_CACHE_CC_FLOOR.
var SsMisc2CCFloor = [3]int64{2, 1, 243}

// SsMisc2ClaudeVersion is _subagent_cache_claude_code_version(): the
// (major, minor, patch) of `claude --version`, ok=false for None. Tests
// replace it.
var SsMisc2ClaudeVersion = ssMisc2ProbeClaudeVersion

var ssMisc2SemverRe = pyx.LazyRe(`[0-9]+\.[0-9]+\.[0-9]+`)

func ssMisc2ProbeClaudeVersion(c *settings.SsCtx) ([3]int64, bool) {
	raw := ""
	if exe, found := keepwarm.SsMisc2CreateProcessPath(c, ssMisc2ResolveRuntimeBin(c, "claude")); found {
		r, err := SsMisc2Exec([]string{exe, "--version"}, SsMiscBaseEnv(c), 3*time.Second)
		if err == nil && r.Rc == 0 {
			out, ok := SsMisc2Text(c, r.Stdout)
			if !ok {
				SsMiscAbortNow() // result.stdout is None: .strip() raises AttributeError
			}
			raw = pyx.StripSpace(out)
		}
	}
	if !pyx.PtASCII(raw) {
		pyx.PtQFail("claude --version output with non-ASCII text") // \d and int() take Unicode digits
	}
	m := ssMisc2SemverRe().FindString(raw)
	if m == "" {
		return [3]int64{}, false
	}
	var v [3]int64
	for i, part := range strings.SplitN(m, ".", 3) {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			pyx.PtQFail("claude version part outside int64")
		}
		v[i] = n
	}
	return v, true
}

// SsMisc2Less is tuple a < b.
func SsMisc2Less(a, b [3]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}
