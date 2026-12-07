"""coach: the Coach tab's patterns and history beyond the base install.

18 installed skills that are never used (Many Unused Skills), one description over the
1,536-char cap and three over 200 chars, a SessionEnd hook (earned), an @import of a large
file (Import Avalanche), seven unscoped rule files, six verbosity_steer savings rows with no
outputStyle (the output-style audit), a large shadow (opportunity tier) compression row next to
a small measured one (Compression Opportunity Gap), a session with ten WebSearch calls (Web
Search Overhead) and a heavy opus subagent under a haiku session (subagent_costs, costly
prompts)."""
import json

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old = now - 10 * _lib.DAY

    _lib.put(home, ".claude/CLAUDE.md",
             "# Rules\n\nNEVER commit secrets.\n@notes/guide.md\n" + "Keep answers short.\n" * 40, old)
    _lib.put(home, ".claude/notes/guide.md",
             "".join(f"Guide line {i}: run the full test suite before every release tag.\n" for i in range(120)), old)
    for i in range(18):
        desc = f"Helper {i} for the release workflow."
        if i == 0:
            desc = "Explains every release step in detail, with examples. " * 32
        elif i < 4:
            desc = "Walks through the deployment checklist and its edge cases. " * 5
        _lib.put(home, f".claude/skills/helper{i:02d}/SKILL.md",
                 f"---\nname: helper{i:02d}\ndescription: {desc}\n---\nBody.\n", old)
    for i in range(7):
        _lib.put(home, f".claude/rules/area{i}.md", "Follow the house style for this area. " * 10 + "\n", old)
    _lib.put(home, ".claude/settings.json", json.dumps({
        "env": {"MAX_THINKING_TOKENS": "10000"},
        "hooks": {
            "PostToolUse": [{"matcher": "Bash", "hooks": [{"type": "command", "command": "echo ok"}]}],
            "SessionEnd": [{"hooks": [{"type": "command", "command": "echo end"}]}],
        },
        "permissions": {"deny": ["Read(./node_modules/**)"]},
    }, indent=2), old)

    web = _lib.sid("coach-web")
    start = now - 2 * _lib.DAY
    text = _lib.transcript(web, start, 30, _lib.HAIKU).replace('"name": "Read"', '"name": "WebSearch"')
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{web}.jsonl", text, start + 30 * 120)
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{web}/subagents/agent-c1.jsonl",
             _lib.transcript(web, start + 200, 25, _lib.OPUS, sidechain=True), start + 200 + 25 * 120)

    events = _lib.events()
    for i in range(6):
        events.append({"kind": "savings", "ago": (i + 1) * 3600, "args": {
            "event_type": "verbosity_steer", "tokens_saved": 0, "session_id": web, "model": _lib.HAIKU}})
    events.append({"kind": "compression", "ago": 2 * _lib.DAY, "args": {
        "feature": "first_read_skeleton", "original_text": "def handler(request): return respond(request)\n" * 16000,
        "compressed_text": "def handler(request): ...\n", "session_id": web, "tier": "opportunity"}})
    events.append({"kind": "compression", "ago": _lib.DAY, "args": {
        "feature": "bash_compress", "original_text": "ok line\n" * 300, "compressed_text": "300 ok lines\n",
        "session_id": web, "command_pattern": "go test", "tier": "measured"}})
    return {"collect": True, "events": events}


SCENARIO = {"seed": seed}
