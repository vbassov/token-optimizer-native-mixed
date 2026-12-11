// Package redact hides credentials before anything is stored or shown: the
// built-in patterns, the user's custom patterns (with their ReDoS lint and
// probe cache), path privacy and the redaction status file. When it cannot be
// sure, it fails closed: the caller stores nothing.
package redact
