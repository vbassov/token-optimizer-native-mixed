package posttool

// pt_recovery.go: recovery_output.is_expand_command:
// is a Bash/PowerShell command this installation's own `tokopt expand`?
// (false, false) = "not sure": the call is skipped.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var ptExpandValueFlags = map[string]bool{"--session": true, "--lines": true, "--start": true, "--chars": true,
	"--match": true, "--context": true, "--skip": true}

// PtExpandWord is re.fullmatch(r'[a-zA-Z0-9_-]+', s).
func PtExpandWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// ptExpandTailOK is _expand_tail_ok: <key> then --flag value pairs, with one
// optional trailing ']' on the key or the last value.
func ptExpandTailOK(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	key := strings.TrimSuffix(tokens[0], "]")
	if strings.HasPrefix(key, "-") || !PtExpandWord(key) {
		return false
	}
	rest := append([]string(nil), tokens[1:]...)
	if n := len(rest); n > 0 {
		rest[n-1] = strings.TrimSuffix(rest[n-1], "]")
	}
	for i := 0; i < len(rest); i += 2 {
		flag := rest[i]
		if !ptExpandValueFlags[flag] || i+1 >= len(rest) {
			return false
		}
		value := rest[i+1]
		if flag == "--session" {
			if !PtExpandWord(value) {
				return false
			}
		} else if strings.ContainsAny(value, "$`") {
			return false
		}
	}
	return true
}

// ptIsExpandCommand is recovery_output.is_expand_command(command).
func ptIsExpandCommand(command string) (isExpand, sure bool) {
	if pyx.RuneLen(command) > 16_384 {
		return false, true
	}
	return exIsBinExpand(command) // ex_pointer.go
}
