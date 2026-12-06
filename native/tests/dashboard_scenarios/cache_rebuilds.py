"""cache_health with cache rebuilds: pauses past the cache TTL in a 1h-write session, a 5m-write
session (one pause under the observed 1h boundary, one past it), a session without a TTL split
(one rebuild older than the 30-day window, one inside it), the 1h session copied into a second
project directory (deduplicated by request id), a transcript of synthetic turns only, and a
stale cache_health.json with a legacy top-level entry. Keep-warm: a failed headless proof latch
and a tripwire sidecar that switched keep-warm off."""
import json

from . import _lib

DAY = _lib.DAY
PROJECT2 = "C--Users-demo-proj-beta"


def _record(session, kind, at, message, **extra):
    return dict({"type": kind, "sessionId": session, "timestamp": _lib.iso(at), "version": "2.1.0",
                 "cwd": "C:\\Users\\demo\\proj", "isSidechain": False, "message": message}, **extra)


def _usage(inp, read=0, w1h=0, w5m=0, split=True):
    use = {"input_tokens": inp, "output_tokens": 150, "cache_read_input_tokens": read,
           "cache_creation_input_tokens": w1h + w5m}
    if split:
        use["cache_creation"] = {"ephemeral_1h_input_tokens": w1h, "ephemeral_5m_input_tokens": w5m}
    return use


def _transcript(name, model, steps):
    """One user prompt and one assistant reply per step: (epoch of the reply, usage)."""
    session = _lib.sid(name)
    lines = []
    for i, (at, use) in enumerate(steps):
        lines.append(_record(session, "user", at - 20, {"role": "user", "content": f"step {i}"}))
        lines.append(_record(session, "assistant", at, {
            "id": f"msg_{name}_{i}", "role": "assistant", "model": model, "usage": use,
            "content": [{"type": "text", "text": "Done."}]}, requestId=f"req_{name}_{i}"))
    return "".join(json.dumps(line) + "\n" for line in lines)


def _sessions(home, now):
    t = now - 2 * DAY
    alpha = _transcript("cache-alpha", _lib.OPUS, [
        (t, _usage(1000, 0, w1h=150000)),
        (t + 120, _usage(1200, 150000, w1h=2000)),
        (t + 7320, _usage(900, 0, w1h=152000)),  # two hours later: the prefix is rewritten
        (t + 7440, _usage(800, 152000, w1h=1000)),
    ])
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid('cache-alpha')}.jsonl", alpha, t + 7500)
    _lib.put(home, f".claude/projects/{PROJECT2}/{_lib.sid('cache-alpha')}.jsonl", alpha, t + 7600)

    t = now - 3 * DAY
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid('cache-beta')}.jsonl",
             _transcript("cache-beta", _lib.SONNET, [
                 (t, _usage(800, 0, w5m=60000)),
                 (t + 1200, _usage(800, 0, w5m=61000)),  # 20 minutes: under the 1h boundary
                 (t + 6600, _usage(700, 0, w5m=61500)),  # 90 minutes: a rebuild
                 (t + 6720, _usage(700, 61500, w5m=300)),
             ]), t + 6800)

    old, t = now - 40 * DAY, now - 5 * DAY
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid('cache-gamma')}.jsonl",
             _transcript("cache-gamma", _lib.OPUS, [
                 (old, _usage(1000, 0, w1h=120000, split=False)),
                 (old + 4000, _usage(1000, 0, w1h=121000, split=False)),  # before the window
                 (t, _usage(1000, 0, w1h=121500, split=False)),
                 (t + 120, _usage(900, 121500, w1h=500, split=False)),
             ]), t + 200)

    t = now - DAY
    _lib.put(home, f".claude/projects/{_lib.PROJECT}/{_lib.sid('cache-delta')}.jsonl",
             _transcript("cache-delta", "<synthetic>", [(t, _usage(0)), (t + 60, _usage(0))]), t + 100)


def _sidecar(home, now):
    stale = {"available": True, "tier": "opportunity", "period_days": 30, "platform": "claude",
             "engine": 2, "_cached_ts": now - 5000}
    legacy = {"available": False, "tier": "opportunity", "period_days": 7, "platform": "claude",
              "engine": 2, "_cached_ts": now - 100}
    _lib.put(home, "snap/cache_health.json", json.dumps({**legacy, "entries": {"30:claude": stale}}), now - 100)


def seed(home, now):
    _lib.setup(home, now)
    _sessions(home, now)
    _sidecar(home, now)
    _lib.put(home, "snap/keepwarm-headless-unproved", "failed headless-0123", now - DAY)
    _lib.put(home, "snap/keepwarm_tripwire.json", json.dumps({"mode": "off", "strikes": 2}), now - DAY)
    return {"collect": True, "events": []}


SCENARIO = {"seed": seed}
