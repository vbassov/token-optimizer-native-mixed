//go:build windows

package main

// av_detc_windows.go: placeholder until deterministic_candidates.py is ported.

// avDetcData is _deterministic_candidates_data(days, budget_s, max_sessions,
// use_cache, progress); a nil progress is None.
func avDetcData(x *avCtx, days int, budgetS float64, maxSessions int, useCache bool, progress func(string)) pyObj {
	ptQFail("deterministic candidates are not ported")
	return nil
}

// avDetcSummary is data.get("summary") or deterministic_candidates.summary_line(data).
func avDetcSummary(data pyObj) string {
	ptQFail("deterministic candidates are not ported")
	return ""
}
