package main

// ups_pins.go: the Python sources the native UserPromptSubmit runner
// (ups_*.go) mirrors, as git blob ids of their LF text. A change to any of
// them makes toidx hand every UserPromptSubmit call to Python until the port
// is checked against the new code and the id updated (TestUPSNativePins
// fails meanwhile). measure.py is not pinned (it changes with every
// release): TestUPSMeasureConstants checks the constants this port copies.

var upsNativePins = []struct{ rel, blob string }{
	{"hooks/userpromptsubmit_runner.py", "ea50945f7f5b66bf630ff72195a40cc9518290fb"},
	{"hooks/run.py", "a9e4c5f0a9600eee0d57e6d3656e6e5d8476df21"},
	{"hooks/module_runner.py", "bed573ac89de8111d897a1330b497692d8b0b1d1"},
	{"skills/token-optimizer/scripts/hook_io.py", "b26f3b1d2b36828f3d88cefb11b69c9d33a70ee6"},
	{"skills/token-optimizer/scripts/hook_runtime.py", "165a2b2f307061db2637ea87cbfe34124e8163d1"},
	{"skills/token-optimizer/scripts/plugin_env.py", "2c58ced1fb7dff76e3010dfde2fb95cf579912d4"},
	{"skills/token-optimizer/scripts/runtime_env.py", "c955e317e4ad7112b06820fedfcffe4454d2cf52"},
	{"skills/token-optimizer/scripts/context_pressure.py", "b1f2ed263a485440c2d6997b2a54a460c0f6566f"},
	{"skills/token-optimizer/scripts/checkpoint_state.py", "16a48210be147db95a76a10b58126f1cb809e15a"},
	{"skills/token-optimizer/scripts/session_store.py", "24f2399759c16e32a94780a3f956f0afd1f117eb"},
	{"skills/token-optimizer/scripts/credential_patterns.py", "371c777a094966e8037d52f71fb344feea923bdd"},
	{"skills/token-optimizer/scripts/credential_url_patterns.py", "2bfdae5013612a4503028aab92c56fcafc009515"},
	{"skills/token-optimizer/scripts/_measure/cold_guard.py", "cf80bc7e86ab1e25cd25374afe72cb21a54371a1"},
	{"skills/token-optimizer/scripts/_measure/continuity.py", "85749485f5c1c0a72988b2843f84d2a25fdc45e7"},
	{"skills/token-optimizer/scripts/_measure/pt_resume_cues.py", "bf05cb93b0898ace662448fb32c9e6362a7ec204"},
	{"skills/token-optimizer/scripts/_measure/quality_archive.py", "0da207f6c46fb5ee0c9c5f1eb835cfc76032bfa5"},
	{"skills/token-optimizer/scripts/_measure/quality_checkpoint.py", "4c0bf95d72f9cffc623b110ec5e6c36b6dca1b21"},
	{"skills/token-optimizer/scripts/_measure/quality_continuity.py", "52122fdfb76102741d03ab7557faf78af634d154"},
	{"skills/token-optimizer/scripts/_measure/cache_policy.py", "8a9f62e77d7926d92e6c6e93388673714bde341c"},
	{"skills/token-optimizer/scripts/_measure/runtime.py", "6b592a3d483d3263e453d6fb812ad93cb4f80ee3"},
	{"skills/token-optimizer/scripts/_measure/lifecycle.py", "395d00a69c8337715eb2ab2537fed0eb96506353"},
	{"skills/token-optimizer/scripts/_measure/audit.py", "da44e652744ba8d3b767bf92b92b6c0723fef12c"},
	{"skills/token-optimizer/scripts/_measure/daemon.py", "4ab77703caa19aa4a24b5300a3e107b199a2aa97"},
	{"skills/token-optimizer/scripts/_measure/trends.py", "186095c238ec09f500d571460fdb399eabe5e0d0"},
	{"skills/token-optimizer/scripts/_measure/pricing.py", "f672487a33fa4f9d54217407bcc1b6451b9cc27d"},
	{"skills/token-optimizer/scripts/_measure/config_cache.py", "643bcd75ff028338c5523b7b2023e3aa6c035550"},
	{"skills/token-optimizer/scripts/_measure/checkpoint_direction.py", "82b04e92cb6b8c7c69f3e3cf20d9728c2c44c6ea"},
	{"skills/token-optimizer/scripts/_measure/checkpoint_retention.py", "fab8d112085046eb36de12f86b5d369f1e0a03e3"},
	{"skills/token-optimizer/scripts/_measure/transcript_stream.py", "7082cac5d8fec116c116fda20125e28d0a805d02"},
	{"skills/token-optimizer/scripts/_measure/nudge_followthrough.py", "7b33d17bef6c37af59967653fdb170f0a3d689b0"},
	{"skills/token-optimizer/scripts/_measure/session_store_spool.py", "d3959a6686b8ca83ce06bafe59502c349a977b42"},
	{"skills/token-optimizer/scripts/_measure/subscription_audits.py", "36dce31620b505345be106505ea6302a899c485e"},
	{"skills/token-optimizer/scripts/_measure/keepwarm_safety.py", "c99f6ce57ad62a24acc9863fe7fcca5f1b49acae"},
	{"skills/token-optimizer/scripts/_measure/sessions.py", "ee70a0ca04dfb7efebf59120d80003938851a23e"},
	{"skills/token-optimizer/scripts/_measure/session_activity.py", "88ae90d99ec356d9e3b1bedd13732f1fd277c930"},
}
