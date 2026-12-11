package pyx

// models.go: model names: lower-casing, provider prefixes and the model
// group (opus, sonnet, haiku, ...).

import (
	"strings"

	"github.com/dlclark/regexp2"
)

// PtQLower is str.lower().
func PtQLower(s string) string {
	return PtQPyLower(s)
}

var ptQKnownProviderPrefixes = map[string]bool{
	"anthropic": true, "openai": true, "google": true, "gemini": true, "vertex": true, "bedrock": true,
	"openrouter": true, "gateway": true, "litellm": true, "azure": true, "aws": true,
}

var ptQDottedProviderTokens = map[string]bool{
	"anthropic": true, "openai": true, "google": true, "gemini": true, "vertex": true, "bedrock": true,
	"openrouter": true, "gateway": true, "litellm": true, "azure": true, "aws": true,
	"amazon": true, "us": true, "us-gov": true, "eu": true, "ap": true, "apac": true, "au": true, "ca": true,
	"cn": true, "global": true, "jp": true, "sa": true, "me": true, "af": true, "il": true,
}

// PtQGroup is m.group(n) ("" and false for None).
func PtQGroup(m *regexp2.Match, n int) (string, bool) {
	s, _, _, ok := PyreGroup(m, n)
	return s, ok
}

// PtStripProviderPrefixes is pricing._strip_provider_prefixes.
func PtStripProviderPrefixes(model string) string {
	value := PtQLower(StripSpace(model))
	for {
		// _DOTTED_PROVIDER_PREFIX_RE: a chain of "<token>." with known tokens.
		// A token holds no dot, so each step has exactly one candidate.
		if i := strings.IndexByte(value, '.'); i >= 0 && ptQDottedProviderTokens[value[:i]] {
			value = value[i+1:]
			continue
		}
		slash := strings.IndexByte(value, '/')
		colon := strings.IndexByte(value, ':')
		if slash == -1 && colon == -1 {
			return value
		}
		idx, delim := colon, byte(':')
		if slash != -1 && (colon == -1 || slash < colon) {
			idx, delim = slash, '/'
		}
		prefix, rest := value[:idx], value[idx+1:]
		if rest == "" || strings.IndexFunc(rest, func(r rune) bool { return r >= 'a' && r <= 'z' }) < 0 {
			return value
		}
		if delim == '/' || ptQKnownProviderPrefixes[prefix] {
			value = rest
			continue
		}
		return value
	}
}
