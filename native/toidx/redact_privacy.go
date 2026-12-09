package main

// redact_privacy.go: path_privacy.py (upstream 302555b5). File paths and other
// texts on their way OUT of a lookup key: stored for display, shown or
// injected. Key columns (file_reads, cached_content, hint_serves, ...) keep the
// raw path, or a re-read would stop matching. Every redaction here is
// redactCredentials'.

const rdPathWithheld = "[path withheld]" // path_privacy.WITHHELD

// rdRedacted is path_privacy.redacted(text): the redacted copy, ok=false when
// the redactor refuses (Python: None).
func rdRedacted(text string) (string, bool) {
	return redactCredentials(text, false)
}

// rdSafePath is path_privacy.safe_path(text): the redacted copy for display,
// never the raw text.
func rdSafePath(text string) string {
	if safe, ok := rdRedacted(text); ok {
		return safe
	}
	return rdPathWithheld
}

// rdShownList is path_privacy.shown_list(paths).
func rdShownList(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = rdSafePath(p)
	}
	return out
}
