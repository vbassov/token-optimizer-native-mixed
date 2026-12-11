// Package checkpoint captures and restores context across compaction: the
// PreCompact capture and dynamic checkpoint, the PostCompact refresh, the
// SessionStart restore, clear and new-session pointer, and the continuity
// hint's text. It also holds what several hooks share below them: the
// pre-read job state, the compaction scan, and the one-answer-per-process
// rule with its deadline.
package checkpoint
