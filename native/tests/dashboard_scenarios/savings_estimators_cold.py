"""savings-estimators: held cold-session prompts that the savings refresh still has to resolve.

One held session was answered by a /clear successor that re-sent the same prompt (choice
"fresh", priced from its first reply), one was continued although its marker still claims a
fresh start, one was compacted, and one marker is past retention and gets pruned."""
import hashlib
import json

from . import _lib

DAY = _lib.DAY
PROMPT = "carry on with the parser, café"
SALT = "0123456789abcdef" * 2


def _row(kind, session, at, message=None, **extra):
    row = {"type": kind, "sessionId": session, "timestamp": _lib.iso(at), "isSidechain": False, **extra}
    if message is not None:
        row["message"] = message
    return json.dumps(row) + "\n"


def _user(session, at, text):
    return _row("user", session, at, {"role": "user", "content": text})


def _reply(session, at, model):
    return _row("assistant", session, at, {"id": f"msg_{session[:8]}_{int(at)}", "role": "assistant", "model": model,
                                           "usage": _lib.usage(900, 120, 0, w5m=38000),
                                           "content": [{"type": "text", "text": "Done."}]})


def _session(home, session, rows, mtime):
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{session}.jsonl", "".join(rows), mtime)


def _marker(home, session, told_at, mtime, **extra):
    digest = hashlib.blake2b(PROMPT.encode("utf-8"), key=bytes.fromhex(SALT), digest_size=32).hexdigest()
    state = {"gap_key": "g", "told_at": told_at, "kind": "block", "context": 420000, "model": _lib.OPUS,
             "ttl": "1h", "session_id": session,
             "project_id": hashlib.sha256(_lib.PROJECT.encode("utf-8")).hexdigest(),
             "prompt_fingerprint": f"{SALT}:{digest}", **extra}
    name = hashlib.sha256(session.encode("utf-8")).hexdigest() + ".json"
    _lib.put(home, f"snap/cold-guard/{name}", json.dumps(state, separators=(",", ":")), mtime)


def seed(home, now):
    _lib.setup(home, now)
    held, successor, kept, squeezed = (_lib.sid(n) for n in ("held", "successor", "kept", "squeezed"))
    told = now - 2 * DAY
    for session in (held, kept, squeezed):
        before = [_user(session, told - 7200, "start"), _reply(session, told - 7190, _lib.OPUS)]
        if session == kept:
            before += [_user(session, told + 20, PROMPT), _reply(session, told + 40, _lib.OPUS)]
        if session == squeezed:
            before += [_row("system", session, told + 20, subtype="compact_boundary"),
                       _reply(session, told + 40, _lib.OPUS)]
        _session(home, session, before, told + 60)
    _session(home, successor, [_row("system", successor, told + 25),
                               _user(successor, told + 30, f"  {PROMPT}\n"),
                               _reply(successor, told + 50, _lib.SONNET)], told + 60)
    _marker(home, held, told + 0.5, told)
    _marker(home, kept, told, told, choice="fresh", fresh_session_id=successor,
            handover={"model": _lib.SONNET, "context": 42000, "write_1h": 0, "write_5m": 38000, "write_unknown": 0})
    _marker(home, squeezed, told, told)
    _marker(home, _lib.sid("ancient"), now - 20 * DAY, now - 20 * DAY)
    return {"collect": True, "events": []}


SCENARIO = {"seed": seed}
