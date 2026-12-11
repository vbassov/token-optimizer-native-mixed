package prompt

// ups_text.go: the Python text primitives the continuity hint needs
// (continuity.py _topic_tokens / _topic_token_kept, _safe_recovered_scalar,
// _recover_item_tokens, repr of a str). Case rules and Unicode classes follow
// Go's tables (hook_text.go).

import (
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/checkpoint"
)

// ---- the topic tokenizer ---------------------------------------------------------

// upsRecoverTokens is _recover_item_tokens(text): [a-zA-Z0-9_./:-]+ over the
// lowercased text, longer than 3, minus the resume stopwords and the cue words.
func upsRecoverTokens(text string) map[string]bool {
	out := map[string]bool{}
	var cur []byte
	flush := func() {
		if len(cur) > 3 {
			w := string(cur)
			if !checkpoint.UpsResumeTopicStopwords[w] && w != "continue" && w != "resume" {
				out[w] = true
			}
		}
		cur = cur[:0]
	}
	for _, r := range checkpoint.UpsLower(text) {
		if r < 0x80 && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '.' || r == '/' || r == ':' || r == '-') {
			cur = append(cur, byte(r))
			continue
		}
		flush()
	}
	flush()
	return out
}

// ---- repr / scalars ------------------------------------------------------------------
