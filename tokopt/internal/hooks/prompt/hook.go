package prompt

// CheckConsent is run.py's _check_consent, which the Python SessionStart and
// UserPromptSubmit runners import and call themselves (backfill write
// included). sure is always true now: every case FdConsent meets is decided.
func CheckConsent() (allowed, sure bool) {
	return FdConsent(), true
}
