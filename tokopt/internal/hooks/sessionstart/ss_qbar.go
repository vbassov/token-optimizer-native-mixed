package sessionstart

// ss_qbar.go: lifecycle.setup_quality_bar (3866) for the automatic callers
// (quiet=True; force=True for the clobber recovery) and the helpers it runs
// (skills/token-optimizer/scripts/_measure/lifecycle.py):
//
//	_cloud_kit_owns_hooks (2163)             ssQBarCloudKitOwnsHooks
//	_is_quality_bar_installed (3270)         settings.SsQBarInstalled
//	_set_quality_bar_disabled(False) (3316)  settings.SsQBarClearDisabled
//	run_ensure_health quality_bar block      ssQBarEHPlugin / ssQBarEHRestore / ssQBarEHSetup
//
// Every native caller passes quiet=True, so nothing is printed to stdout and
// the foreign-statusLine advisory only decides whether the opt-out flag is
// cleared. The interactive modes (dry_run, uninstall, status_only, the
// quiet=False chatter) have no native caller and are not ported.
//
// The quiet guard's _remote_lean_profile() and is_claude_code_cloud() are
// False here: ssRun only runs on a local host (platform.PtLocalHost), and that also
// rules out a non-blank TOKEN_OPTIMIZER_CLOUD_KIT_VERSION (a whitespace-only
// value is still truthy for os.environ.get and is checked below).
//
// Python mutates the settings dict it read; here the payload is built from
// copies so the snapshot _read_settings_for_write recorded stays the base.
// An exception setup_quality_bar lets escape comes back as an error (the
// ensure-health block prints it, the quality-cache self-heal swallows it).

const (
	ssQBarSource = "setup_quality_bar"
)

// SsWhyScriptInstall: why setup-hook writes nothing outside a plugin install.
const SsWhyScriptInstall = "script installs are not supported; install the plugin"

// ---- run_ensure_health's quality_bar block ------------------------------------------
