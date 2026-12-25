//go:build windows

package report

// rp_usage_windows.go: the usage text cli.main prints in its final else
// (_measure/cli.py), which `snapshot` without a label reaches. Exit 0.

const rpUsageText = `Usage:
  python3 measure.py quick               # Quick scan: overhead, degradation risk, top offenders
  python3 measure.py quick --json         # Machine-readable quick scan
  python3 measure.py route --task "..."    # Model + reasoning-effort advice for one task
  python3 measure.py route --task "..." --json  # Machine-readable recommendation
  python3 measure.py doctor               # Health check: verify all components installed
  python3 measure.py doctor --json        # Machine-readable doctor output
  python3 measure.py drift              # Drift report: compare against last snapshot
  python3 measure.py drift --json          # Machine-readable drift output
  python3 measure.py report              # Full report
  python3 measure.py snapshot before      # Save pre-optimization snapshot
  python3 measure.py snapshot after       # Save post-optimization snapshot
  python3 measure.py compare              # Compare before vs after
  python3 measure.py dashboard                           # Standalone dashboard (Trends + Health)
  python3 measure.py dashboard --coord-path PATH         # Full dashboard (after audit)
  python3 measure.py dashboard --serve [--port 8080]     # Serve over HTTP (headless)
  python3 measure.py dashboard --serve --host 0.0.0.0   # Listen on all interfaces (the page opens only at localhost; a network proxy can still forward it)
  python3 measure.py dashboard --quiet                   # Regenerate silently (for hooks)
  python3 measure.py health               # Check running session health
  python3 measure.py trends               # Usage trends (last 30 days)
  python3 measure.py trends --days 7      # Usage trends (last 7 days)
  python3 measure.py trends --json        # Machine-readable output
  python3 measure.py savings              # Savings report (last 30 days)
  python3 measure.py savings --days 7     # Savings report (last 7 days)
  python3 measure.py savings --json       # Machine-readable savings output
  python3 measure.py pilot-report          # Weekly pilot report for Slack
  python3 measure.py pilot-report --json   # Machine-readable pilot report
  python3 measure.py structure-proof      # Replay local sessions for structure-map proof
  python3 measure.py structure-proof --json
  python3 measure.py structure-proof --torture
  python3 measure.py coach                # Interactive coaching data
  python3 measure.py coach --json         # Coaching data as JSON
  python3 measure.py coach --focus skills  # Focus on skill optimization
  python3 measure.py coach --focus agentic # Focus on multi-agent patterns
  python3 measure.py quality              # Context quality of most recent session
  python3 measure.py quality current      # Context quality of current session
  python3 measure.py quality SESSION_ID   # Context quality of specific session
  python3 measure.py quality --json       # Machine-readable quality output
  python3 measure.py collect              # Collect sessions into SQLite DB
  python3 measure.py collect --quiet      # Silent mode (for hooks)
  python3 measure.py check-hook           # Check if SessionEnd hook is installed
  python3 measure.py setup-hook           # Install SessionEnd hook
  python3 measure.py setup-hook --dry-run # Show what would be installed
  python3 measure.py setup-hook --uninstall  # Remove Token Optimizer's SessionEnd hook
  python3 measure.py compact-capture          # Capture session state checkpoint
  python3 measure.py compact-capture --budget-seconds N  # Allow up to N s (default 14, max 60)
  python3 measure.py checkpoint-trigger --milestone pre-fanout  # Milestone checkpoint with guards
  python3 measure.py compact-restore          # Restore context from checkpoint
  python3 measure.py continue-last            # Restore context from the last session's checkpoint
  TOKEN_OPTIMIZER_CHECKPOINT_TELEMETRY=1 python3 measure.py checkpoint-stats --days 7  # Local checkpoint telemetry summary
  python3 measure.py compact-instructions      # Generate project-specific Compact Instructions
  python3 measure.py git-context              # Suggest files based on git state
  python3 measure.py git-context --json       # Machine-readable git context
  python3 measure.py read-cache-clear         # Clear read cache (all sessions)
  python3 measure.py read-cache-stats --session ID  # Read cache stats for session
  python3 measure.py compact-instructions --json
  python3 measure.py compact-instructions --install     # Write directly to settings.json
  python3 measure.py compact-instructions --install --dry-run
  python3 measure.py list-checkpoints          # Show saved session checkpoints
  python3 measure.py setup-smart-compact              # Install Smart Compaction hooks
  python3 measure.py setup-smart-compact --dry-run    # Preview what would be installed
  python3 measure.py setup-smart-compact --status     # Check which hooks are installed
  python3 measure.py setup-smart-compact --uninstall  # Remove Smart Compaction hooks
  python3 measure.py quality-cache                    # Update quality cache (for status line)
  python3 measure.py status-bar --session ID --json   # Desktop status band data (status-bar --help)
  python3 measure.py quality-cache --warn             # Update cache + warn Claude if low
  python3 measure.py quality-cache --quiet            # Silent mode (for hooks)
  python3 measure.py setup-quality-bar                # Install quality bar (status line + hook)
  python3 measure.py setup-quality-bar --dry-run      # Preview what would be installed
  python3 measure.py setup-quality-bar --status       # Check installation status
  python3 measure.py setup-quality-bar --uninstall    # Remove quality bar
  python3 measure.py skill archive SKILL_NAME        # Archive a skill (move to backups)
  python3 measure.py skill restore SKILL_NAME        # Restore an archived skill
  python3 measure.py mcp disable SERVER_NAME         # Disable an MCP server
  python3 measure.py mcp enable SERVER_NAME          # Re-enable a disabled MCP server
  python3 measure.py jsonl-inspect [ID|PATH]         # Inspect JSONL session stats
  python3 measure.py jsonl-inspect --json             # Machine-readable inspect output
  python3 measure.py jsonl-trim                       # Dry-run: find trimmable tool results
  python3 measure.py jsonl-trim --apply               # Trim large tool results (backup + sidecar)
  python3 measure.py jsonl-trim --threshold 8000      # Custom char threshold (default 4000)
  python3 measure.py jsonl-dedup                      # Dry-run: find duplicate system reminders
  python3 measure.py jsonl-dedup --apply              # Remove duplicate system reminders
  python3 measure.py attention-score                   # Score CLAUDE.md against attention curve
  python3 measure.py attention-score FILE              # Score any markdown file
  python3 measure.py attention-score --json            # Machine-readable attention score
  python3 measure.py attention-optimize                # Dry-run: propose section reordering
  python3 measure.py attention-optimize FILE           # Optimize a specific file
  python3 measure.py attention-optimize --apply        # Apply reordering (backup + write)
  python3 measure.py archive-result                        # PostToolUse hook: archive large tool results
  python3 measure.py archive-result --quiet                 # Silent mode (suppress stderr)
  python3 measure.py session-cost garden --date yesterday   # What a session cost, in your words (read-only)
  python3 measure.py session-cost --id UUID --json          # One session by id, machine-readable
  python3 measure.py expand TOOL_USE_ID                     # Retrieve archived tool result
  python3 measure.py expand TOOL_USE_ID --session SID       # Retrieve from specific session
  python3 measure.py expand TOOL_USE_ID --lines A:B         # Bounded window: lines A-B (1-based)
  python3 measure.py expand TOOL_USE_ID --start N --chars M # Bounded window: M chars at offset N
  python3 measure.py expand TOOL_USE_ID --match TEXT        # Context windows around matches
  python3 measure.py expand --search QUERY                  # Search archived results
  python3 measure.py expand --list                          # List all archived results
  python3 measure.py expand --list --session SID            # List archived results for session
  python3 measure.py archive-cleanup                        # Clean archives older than 7 days
  python3 measure.py archive-cleanup SESSION_ID             # Clean specific session archive
  python3 measure.py purge                       # Dry-run: list all Token Optimizer data
  python3 measure.py purge --confirm             # Delete all Token Optimizer data (compliance/uninstall)
  python3 measure.py purge --confirm --force     # Also stop daemon automatically
  python3 measure.py setup-daemon            # Install persistent dashboard server (macOS)
  python3 measure.py setup-daemon --dry-run  # Show what would be installed
  python3 measure.py setup-daemon --uninstall # Remove dashboard daemon
  python3 measure.py consent                  # Show enterprise consent status
  python3 measure.py consent --grant          # Grant consent manually
  python3 measure.py consent --reset          # Reset consent (will re-show data notice)
  python3 measure.py security-report          # Enterprise security self-assessment
  python3 measure.py security-report --json   # Machine-readable security report

  Global flags:
    --context-size N   Override context window size (e.g., --context-size 1000000)
`
