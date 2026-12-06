"""The quality card on a newest transcript (in a second project) with two
compactions, decisions, a stale read (Read, Edit, Read again of one file), a
system reminder and an Agent dispatch, next to the base history."""
import json

from . import _lib

PROJECT = "C--Users-demo-proj-beta"


def _transcript(session, start):
    lines = []

    def rec(kind, at, message=None, **extra):
        row = {"type": kind, "sessionId": session, "timestamp": _lib.iso(at), "version": "2.1.0",
               "cwd": "C:\\Users\\demo\\beta", "isSidechain": False, "uuid": f"u-{len(lines)}"}
        if message is not None:
            row["message"] = message
        row.update(extra)
        lines.append(row)

    def turn(at, i, text, tool, tool_input, result):
        tid = f"toolu_beta_{i}"
        rec("user", at, {"role": "user", "content": text})
        rec("assistant", at + 20, {
            "id": f"msg_beta_{i}", "role": "assistant", "model": _lib.OPUS,
            "usage": _lib.usage(1200 + 50 * i, 300, 20000 + 9000 * i, w5m=400),
            "content": [{"type": "text", "text": "We decided to use sqlite because it is simpler than a server, "
                                                 "and we went with WAL mode instead of rollback journals here."},
                        {"type": "tool_use", "id": tid, "name": tool, "input": tool_input}]},
            requestId=f"req_beta_{i}")
        rec("user", at + 40, {"role": "user", "content": [
            {"type": "tool_result", "tool_use_id": tid, "content": result}]})

    t = start
    big = "row,value\n" * 3000
    turn(t, 0, "Read the schema and explain the tables in detail, please, I want every column covered.",
         "Read", {"file_path": "C:/Users/demo/beta/schema.sql"}, big)
    turn(t + 120, 1, "Edit the schema to add an index", "Edit",
         {"file_path": "C:/Users/demo/beta/schema.sql", "old_string": "a", "new_string": "b"}, "ok")
    rec("system", t + 200, subtype="compact_boundary", content="Conversation compacted",
        compactMetadata={"trigger": "auto", "preTokens": 151000})
    rec("user", t + 210, {"role": "user", "content": "<system-reminder>The file changed.</system-reminder>"},
        isMeta=True)
    turn(t + 300, 2, "Read the schema again", "Read", {"file_path": "C:/Users/demo/beta/schema.sql"}, big)
    turn(t + 420, 3, "Dispatch an agent to review the migration plan end to end", "Agent",
         {"prompt": "Review the migration plan " * 40, "subagent_type": "general-purpose"}, "Looks fine. " * 50)
    rec("system", t + 500, subtype="compact_boundary", content="Conversation compacted",
        compactMetadata={"trigger": "manual", "preTokens": 98000, "postTokens": 12000})
    turn(t + 600, 4, "Let's use the new index for the report query", "Bash",
         {"command": "go test ./..."}, "ok\n" * 20)
    return "".join(json.dumps(line) + "\n" for line in lines)


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    start = now - 3 * 3600
    _lib.put(home, f".claude/projects/{PROJECT}/{_lib.sid('beta')}.jsonl",
             _transcript(_lib.sid("beta"), start), start + 700)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}
