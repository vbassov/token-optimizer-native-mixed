package dbcore

import (
	"strings"
)

// ssRoutingBody is pricing.generate_model_routing_block(trends={}) for the
// only runtime there is (runtime_env.detect_runtime() == "claude"):
// routing_advisor.ROUTING_TABLES["claude"] and baseline() of each
// significance; trends={} adds no "last 30 days" line.
var ssRoutingBody = strings.Join([]string{
	"## Model & Effort Routing (by Token Optimizer)",
	"For each task pick both a model and an effort level. Effort (low to max) sets how much the model thinks and spends on the task.",
	"- Easy (typo, rename, format, grep, single-file): haiku at low effort.",
	"- Standard (a bounded feature or fix): sonnet at medium effort.",
	"- Hard (security, migrations, concurrency, architecture): opus at high effort.",
	"- The cheapest models (haiku) and the lowest efforts are for easy work only. Never route a significant task there.",
	"- For a specific task, run: `measure.py route --task \"...\"`.",
}, "\n")

// SsRoutingText is ssRoutingBody for the plugin at root. It goes into
// CLAUDE.md, so it names `tokopt` and not a versioned path.
func SsRoutingText(root string) string {
	if !RpScriptGone(root, "measure.py") {
		return ssRoutingBody
	}
	return strings.ReplaceAll(ssRoutingBody, "measure.py", "tokopt")
}
