package main

// ex_debit.go: what a recovery read writes to trends.db
// (quality_archive._log_reexpand_debit, savings_story.record_full_bash_fetch).
// Not ported yet: both give up, so the whole command goes to Python.

func exPlanDebit(sdName, id string, t *exText, toolName string, ranges [][2]int, bounded bool) []func() {
	ptQFail("expand debit is not native yet")
	return nil
}

func exPlanFullFetch(sdName, id, response string) func() {
	ptQFail("expand full-fetch row is not native yet")
	return nil
}
