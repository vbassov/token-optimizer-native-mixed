"""Hook wire contract regressions, planted back by scripts/check_regression_guards.py.

Every entry re-introduces a bug that reached users on the path
manifest command -> sh -> bash -> python-launcher.sh -> run.py -> handler -> stdout,
and names the tests in tests/test_hook_wire_contract.py (which fire the literal
shipped command strings) that must turn red.

Shape: (name, [test node ids], file_relpath, [(old, new), ...]).
"""

WIRE = "tests/test_hook_wire_contract.py"
EVERY_ENTRY = WIRE + "::test_every_manifest_entry_runs_its_handler_and_honours_the_output_contract"

UPS_RUNNER = "hooks/userpromptsubmit_runner.py"
SS_RUNNER = "hooks/sessionstart_runner.py"
STOP_RUNNER = "hooks/stop_runner.py"
LAUNCHER = "hooks/python-launcher.sh"
MEASURE = "skills/token-optimizer/scripts/measure.py"
CLOUD_KIT = "skills/token-optimizer/scripts/cloud_kit.py"

MUTATIONS = [
    ("#177 UserPromptSubmit output stamped hookEventName 'SessionStart'",
     [WIRE + "::test_resume_prompt_injects_context_under_the_userpromptsubmit_event[claude]"],
     UPS_RUNNER,
     [('        measure._emit_hook_stdout_envelope,\n        combined,\n        "UserPromptSubmit",',
       '        measure._emit_hook_stdout_envelope,\n        combined,\n        "SessionStart",')]),
    ("#162 SessionStart in a remote session stamped 'UserPromptSubmit' (event from env, not stdin)",
     [WIRE + "::test_session_start_speaks_valid_json_under_its_own_event[compact-cloud-kit]"],
     SS_RUNNER,
     [('    return "SessionStart" if event != "SessionStart" else event',
       '    return "UserPromptSubmit" if os.environ.get("CLAUDE_CODE_REMOTE") else "SessionStart"')]),
    ("#81 SessionStart prints plain '[Token Optimizer] ...' text instead of one JSON object",
     [WIRE + "::test_session_start_speaks_valid_json_under_its_own_event[startup-claude]"],
     SS_RUNNER,
     [("        measure._emit_hook_stdout_envelope,\n        combined,\n        _envelope_event(hook_input),",
       "        lambda text, _event: print(text),\n        combined,\n        _envelope_event(hook_input),")]),
    ("#76 Stop hook exits 0 but prints a plain line",
     [WIRE + "::test_stop_after_real_work_keeps_stdout_host_valid[claude]"],
     STOP_RUNNER,
     [("        for buf in _stdout_bufs:\n            sys.stdout.write(buf)",
       "        sys.stdout.write('[Token Optimizer] checkpoint saved\\n')\n"
       "        for buf in _stdout_bufs:\n            sys.stdout.write(buf)")]),
    ("#80 class in the cloud kit: settings hook execs bare `sh` (stripped PATH -> exit 127)",
     [WIRE + "::test_hooks_run_when_path_has_no_bash[cloud-kit]"],
     CLOUD_KIT,
     [('return "[ -r %s ] || exit 0; exec /bin/sh %s %s" % (r, r, " ".join(args))',
       'return "[ -r %s ] || exit 0; exec sh %s %s" % (r, r, " ".join(args))')]),
    ("#80 class in the cloud kit: run.sh execs bare `bash`",
     [WIRE + "::test_hooks_run_when_path_has_no_bash[cloud-kit]"],
     CLOUD_KIT,
     [('for b in bash /bin/bash /usr/bin/bash /usr/local/bin/bash; do\n  command -v "$b" >/dev/null 2>&1 || continue\n'
       '  exec "$b" "$L" "$R/hooks/run.py" "$@"\ndone\nexit 0\n',
       'exec bash "$L" "$R/hooks/run.py" "$@"\n')]),
    ("cloud: settings hooks lean on ${CLAUDE_PLUGIN_ROOT}, which cloud VMs leave unset (P4)",
     [WIRE + "::test_settings_level_hooks_run_without_plugin_root[cloud-kit]"],
     CLOUD_KIT,
     [('return "[ -r %s ] || exit 0; exec /bin/sh %s %s" % (r, r, " ".join(args))',
       'return \'L="${CLAUDE_PLUGIN_ROOT}/hooks/python-launcher.sh"; [ -r "$L" ] || exit 0; '
       'exec /bin/sh %s %s\' % (r, " ".join(args))')]),
    ("#145 launcher rejects a user-owned version-manager python shim (mise)",
     [WIRE + "::test_version_manager_python_shim_is_the_interpreter_used[claude]"],
     LAUNCHER,
     [('        _to_owned_unwritable "$binpath" && return 0', "        :")]),
    ("#53 the foreign-status-line advisory is re-injected on every prompt",
     [WIRE + "::test_prompts_do_not_reinject_the_same_advisory_every_turn"],
     UPS_RUNNER,
     [("                not _is_plugin\n                and not _qb_disabled", "                not _qb_disabled"),
      ("                    measure.setup_quality_bar(quiet=True)", "                    measure.setup_quality_bar()")]),
]
