//go:build windows

package analytics

type SsV5Feature struct {
	Name, EnvVar, ConfigKey, Label, What, Risk string
	def, Recommended                           bool
	envTruthy                                  string // env_truthy_value ("" = none)
}

// SsV5Features is measure.V5_FEATURES in its dict order, without keepwarm.
var SsV5Features = []SsV5Feature{
	{"quality_nudges", "TOKEN_OPTIMIZER_QUALITY_NUDGES", "v5_quality_nudges", "Quality Nudges",
		"Warns you when your context quality drops suddenly (e.g., from 85 to 60).",
		"None. Only adds a short warning to context, never removes anything.", true, true, ""},
	{"context_size_advisory", "TOKEN_OPTIMIZER_CONTEXT_ADVISORY", "v5_context_size_advisory", "Context-Size Advisory",
		"Once a session passes ~350K live-context tokens, gently notes that a checkpoint exists and compaction is an option at a safe pause.",
		"None. Adds one short advisory at most once per session.", true, true, ""},
	{"loop_detection", "TOKEN_OPTIMIZER_LOOP_DETECTION", "v5_loop_detection", "Loop Detection",
		"Detects when the AI is stuck retrying the same thing and warns you.",
		"None. Only adds a short warning to context, never removes anything.", true, true, ""},
	{"delta_mode", "TOKEN_OPTIMIZER_READ_CACHE_DELTA", "v5_delta_mode", "Delta Mode (Smart Re-reads)",
		"When the AI re-reads a file after editing it, shows only what changed instead of the whole file.",
		"Low. If the AI needed the full file to understand the change in context, the diff alone might not be enough. This is why we fall back to full re-read on large changes (>1500 chars) and big files (>2000 lines).",
		true, true, ""},
	{"structure_map_beta", "TOKEN_OPTIMIZER_STRUCTURE_MAP", "v5_structure_map_beta", "Structure Map Measurement",
		"Logs compression events when structure map fires, so you can track actual savings via compression-stats.",
		"None. Local SQLite writes only. The actual substitution is controlled by the read-cache mode, not this flag.",
		true, true, "beta"},
	{"bash_compress", "TOKEN_OPTIMIZER_BASH_COMPRESS", "v5_bash_compress", "Bash Output Compression",
		"Rewrites 'git status', 'pytest', 'npm install' etc. to return compressed summaries instead of verbose output.",
		"Low. Compression is lossy by design: 'git diff' truncates to 30 lines on large diffs, 'pytest' shows pass/fail counts but strips individual passing tests, 'git log' drops merge commit details. For routine checks this is fine. For careful diff review or debugging specific test failures, set TOKEN_OPTIMIZER_BASH_COMPRESS=0 to disable temporarily.",
		true, true, ""},
	{"first_read_shadow", "TOKEN_OPTIMIZER_FIRST_READ_SHADOW", "v5_first_read_shadow", "First-Read Skeleton (master switch)",
		"Master switch for the first-read skeleton feature. Off disables BOTH the active skeleton serving and the shadow measurement -- first reads pass through untouched.",
		"Low. The full file is always one `expand <key>`, ranged Read, or direct Edit away, and the original is archived before any substitution (fail-open: if archiving fails, the full file is served).",
		true, true, ""},
	{"first_read_active", "TOKEN_OPTIMIZER_FIRST_READ_ACTIVE", "v5_first_read_active", "First-Read Skeleton (serve, not just measure)",
		"When on, validated CODE cohorts are served a structural skeleton (signatures/imports) on first read instead of the full file. When off, those cohorts are measured only and served full.",
		"Low. Code skeletons preserve structure; the full file is always recoverable. Set TOKEN_OPTIMIZER_FIRST_READ_ACTIVE=0 (or toggle here) to serve full content while keeping measurement.",
		true, true, ""},
}
