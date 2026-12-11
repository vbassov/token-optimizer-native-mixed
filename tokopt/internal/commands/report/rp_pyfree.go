package report

// rp_pyfree.go: what tokopt uses in place of the plugin's Python files once
// they are deleted (CUTOVER-PLAN.md steps 3-4, in git history:
// `git show dc0a5264:docs/archive/native/CUTOVER-PLAN.md`). While a file
// ships, every caller keeps the output that matches Python; once it is missing
// the binary's form takes over (decision 3 for the expand pointer).

import (
	"path/filepath"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/preread"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/prompt"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// RpHookScriptPath is run.py's resolved script path for a hook command
// (`tokopt hook --root <root> <scriptRel> ...`). While the script ships it
// must be a file below the root, as run.py requires. Once it is gone, a
// script that tokopt serves natively keeps its place: its resolved directory
// joined with its name. ok=false: nothing to dispatch.
func RpHookScriptPath(root, scriptRel string, scriptArgs []string) (string, bool) {
	candidate := filepath.Join(root, scriptRel)
	if platform.IsFileFollow(candidate) {
		p, err := platform.ResolveStrict(candidate)
		if err != nil || !platform.IsRelativeTo(p, root) {
			return "", false
		}
		return p, true
	}
	if !quality.RpGone(candidate) || !rpServedNatively(scriptRel, scriptArgs) {
		return "", false
	}
	dir, err := platform.ResolveStrict(filepath.Dir(candidate))
	if err != nil {
		return "", false
	}
	p := filepath.Join(dir, filepath.Base(candidate))
	if !platform.IsRelativeTo(p, root) {
		return "", false
	}
	return p, true
}

// rpServedNatively reports whether fdRunHook has a Go handler for the hook.
func rpServedNatively(scriptRel string, scriptArgs []string) bool {
	return posttool.PostToolEligible(scriptRel, scriptArgs) || preread.PrrEligible(scriptRel, scriptArgs) ||
		prompt.UpsEligible(scriptRel, scriptArgs) || NativeHookFor(scriptRel, scriptArgs) != nil
}
