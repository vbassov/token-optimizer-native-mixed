# Security Policy

Token Optimizer is a local-first developer tool that optimizes AI coding assistant context windows. This document describes its security architecture, data handling practices, and known limitations.

## Architecture Overview

Token Optimizer **runs on your machine** and has no server (see PRIVACY.md for its network use). It is one Go binary, `tokopt`, invoked by Claude Code (CLI, VS Code, desktop app) on Windows during normal tool call lifecycle events. Commands written as `tokopt <command>` mean `tokopt\bin\tokopt.exe` in the installed plugin folder.

- **The data it collects stays on the machine.** No telemetry, no analytics, no crash reporting, no phone-home. The one download is the binary itself, checked against the SHA-256 in `tokopt/tokopt.lock.json`; an open dashboard asks GitHub for the repository's star count, and the fleet dashboard loads Google Fonts.
- **Zero runtime dependencies.** One static binary. No packages, no node_modules.
- **Single-user.** Designed for individual developer workstations, not multi-tenant servers.

Data flow: `Host platform tool call -> Hook event -> tokopt -> Local file write (SQLite / JSON / markdown)`

No data leaves the machine at any point in this flow.

---

## Data Handling

### What Token Optimizer Reads

- Host platform session transcripts (JSONL files) for trend analysis
- `settings.json`, `CLAUDE.md`, `MEMORY.md` for audit measurements
- Skill and MCP server directories for token inventory
- Tool call inputs/outputs passed via hook stdin

### What Token Optimizer Writes

| Store | Contents | Retention | Path Pattern |
|-------|----------|-----------|--------------|
| trends.db (SQLite) | Per-session aggregates: token counts, model usage, cost estimates, session UUIDs | Configurable (`TOKEN_OPTIMIZER_TRENDS_RETENTION_DAYS`, default: unlimited) | `<plugin-data>/data/trends.db` |
| Session stores (SQLite) | File read records, content hashes, cached file content (up to 50KB/file, credential-redacted), activity log | Auto-deleted after 48 hours | `<plugin-data>/data/session-store/<id>.db` |
| Checkpoints (markdown) | Truncated conversation context (up to 300 chars of last user/assistant message), extracted decisions, error snippets | Configurable (`TOKEN_OPTIMIZER_CHECKPOINT_RETENTION_DAYS`, default: 7 days, max 50 files) | `~/.claude/token-optimizer/checkpoints/` |
| Tool archives (JSON) | Credential-redacted tool output for retrieval | Configurable (`TOKEN_OPTIMIZER_ARCHIVE_RETENTION_HOURS`, default: 168 hours, 7 days); aggregate caps: 1,000 files / 100 MiB | `<plugin-data>/data/tool-archive/` |
| Quality cache (JSON) | Per-session quality score snapshots | Configurable (`TOKEN_OPTIMIZER_QUALITY_CACHE_RETENTION_DAYS`, default: 7 days) | `~/.claude/token-optimizer/quality-cache-*.json` |
| Config (JSON) | Feature flags, consent status, pricing tier | Persistent until purge | `~/.claude/token-optimizer/config.json` |
| Dashboard (HTML) | Generated visualization | Regenerated on demand | `<plugin-data>/data/dashboard.html` |

### What Token Optimizer Never Does

- Transmit your data over the network
- Access browser data, SSH keys, Keychain, or credentials outside the host platform directory
- Modify source code files or project content
- Execute user code or eval any content from transcripts

---

## Access Controls

### File Permissions

Windows has no POSIX file modes, so the stores inherit the access rules of your user profile folder, which by default grants access only to your account, Administrators, and SYSTEM.

### Dashboard API Security

The optional dashboard HTTP server:

- Binds to `127.0.0.1` / `[::1]` only (loopback, never externally accessible)
- Requires `X-TO-Token` header with a per-install 32-byte cryptographically random secret for all state-mutating POST endpoints
- Token comparison is constant-time (prevents timing attacks)
- Token file stored at `<plugin-data>/data/daemon-token`
- Origin header must be a localhost prefix (DNS rebinding guard)
- Host header must be a localhost form
- POST body capped at 64KB
- Response headers: `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer`, `Content-Security-Policy` set
- JSONL path access restricted to `~/.claude/projects/` subtree

### Consent Gate

First-run data collection requires acknowledgment. Hooks exit early (fail-open, no data collection) until the consent notice has been shown during initial session startup. Existing users who already saw the v5 welcome are automatically backfilled. Consent status can be checked and reset via `tokopt consent --show` / `--reset`.

---

## Input Validation

- **No shell:** hook input is never passed to a shell
- **Session IDs sanitized** to `[a-zA-Z0-9_-]` only with UUID fallback for invalid inputs
- **Path traversal guards:** All plugin data directory paths are verified to resolve inside the runtime home. Symlinks are rejected.
- **Marketplace name validation:** Must match `[A-Za-z0-9._-]+`

---

## Credential Protection

Token Optimizer scans for and redacts 23 credential patterns before writing content to disk:

AWS keys (`AKIA...`), OpenAI/Anthropic keys (`sk-...`), GitHub PATs (all 5 prefix types + fine-grained), npm tokens, Slack tokens (bot/user/app), Stripe keys (live/restricted), HuggingFace tokens, Bearer headers, Google API keys, Google OAuth tokens, JWTs, PEM private key headers, database URIs with embedded passwords, HTTP basic auth URLs, and credentials passed as URL query/fragment parameters (`?token=`, `?api_key=`, `#access_token=`, and similar — value redacted, parameter name preserved).

Credentials are replaced with `[CREDENTIAL REDACTED: <type>]` in:
- Read cache (session store SQLite)
- Tool archives (JSON)

Bash compression output preserves credential-containing lines verbatim (not redacted) to ensure compressed output doesn't mangle secrets that appear in command output.

---

## Encryption

**At rest:** Token Optimizer does not encrypt local data stores. Data protection relies on the user profile folder's access rules. For environments requiring encryption at rest, enable BitLocker.

**In transit:** No data is transmitted. The dashboard server uses plain HTTP but is bound to loopback only (`127.0.0.1`), so traffic never leaves the network stack.

---

## Data Retention and Deletion

Each data store has a configurable retention period (see Data Handling table above). Retention enforcement runs at session end and during smart compaction.

To delete all Token Optimizer data:
```
tokopt purge            # dry-run: shows what would be deleted
tokopt purge --confirm  # actually delete
```

The purge command does NOT delete host platform data (transcripts, settings.json).

---

## Change Management

- All releases are git-tagged with semantic versioning
- Plugin distributed via Claude Code marketplace with automatic updates
- Release binaries are pinned by SHA-256 in `tokopt/tokopt.lock.json`
- No hot-patching: all changes require a version bump and release

---

## Incident Response

**Email:** me@alexgreenshpun.com

- Acknowledgment within 48 hours
- Fix or mitigation within 7 days for critical issues
- Only the latest release is supported with security updates

---

## Supply Chain

- **Zero runtime dependencies** across all components (Go binary, desktop status bar module). No runtime npm packages.
- **No evaluation** of any content derived from user transcripts or tool output
- **No dynamic code loading** from external sources

---

## Known Scanner Findings

Security scanners (including repo-forensics) will flag the following patterns. These are documented here for transparency:

### "Config write request: modify auto-executed file" (HIGH)

Token Optimizer's skills instruct the AI assistant to modify `CLAUDE.md` and `settings.json` as part of optimization workflows (e.g., adding model routing instructions, configuring compaction settings). This is the tool's intended behavior. All such modifications go through the host platform's permission system, which requires user approval before any file write.

### "Tainted data reaches sink" (CRITICAL, false positive)

A dataflow scanner can flag environment values flowing into process starts. The binary starts programs with **argument lists**; no user-controlled input reaches a shell interpreter.

### "Potential data exfiltration" (CRITICAL, false positive)

The correlation engine flags files that read environment variables AND contain network-related code. The "network code" is the localhost-only dashboard HTTP server bound to `127.0.0.1`. The only outbound connection is the binary download.

### "Hook installation directive" (HIGH)

Token Optimizer installs hooks into the host platform's `settings.json` via the `ensure-health` command. This is part of the standard plugin installation lifecycle. Hooks are registered in the JSON hooks array, not as executable files.

---

## Limitations and Transparency

| Limitation | Mitigation |
|-----------|------------|
| No encryption at rest | Stores inherit the user profile folder's access rules (your account, Administrators, SYSTEM by default). Use BitLocker for encryption at rest. |
| No admin policy enforcement / MDM | Single-user local tool. Config is per-user, no org-wide lockdown. |
| No structured audit log | Functional telemetry (checkpoint events, compression events) provides partial coverage. |
| No TLS on dashboard | Loopback-only binding. Traffic never leaves the machine. |
| settings.json is user-writable | Hook registrations have no integrity verification. A local attacker with filesystem access could modify hook configuration. |
| Transcript preservation | Token Optimizer sets `cleanupPeriodDays=99999` in settings.json to preserve transcripts for trend analysis. This is intentional and documented. Users can override this setting. Transcripts are the host platform's data, not Token Optimizer's. |

---

## Security Self-Assessment

Enterprise IT can generate a machine-readable security report:
```
tokopt security-report         # human-readable
tokopt security-report --json  # machine-readable
```

The report covers: runtime environment, data stores inventory with permissions, consent status, retention configuration, hook configuration, credential scanning coverage, dashboard security, and version information.
