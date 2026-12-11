// Package platform is the OS layer: paths and the plugin-data and snapshot
// dirs, the process environment (Env), atomic writes, leases and OS locks,
// SQLite access, log rotation, the hook process's I/O and deadline, the
// hand-off logs, Windows time zones and processes, the source digest a
// release binary is matched against, and the legacy binary name (legacy.go).
// It imports only pyx.
package platform
