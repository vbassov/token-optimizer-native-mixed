"""cache_policy.keepwarm_detect_realized as headline_pool runs it: armed keep-warm records that
book. An old pause (past the max age, so it classifies resumed) with a warm resumed turn and its
ping outcome books a realized marker and a savings row; a recent pause with no owner whose
transcript changed books a loss from a cold resumed turn; a pause without pings, one already
booked, one whose ping failed, and one whose pings_fired is not a list (the logged except)
book nothing."""
import json

from . import _lib

DAY = _lib.DAY
PREFIX = 100000


def _turn(session, at, read, w5m, tag):
    return json.dumps({
        "type": "assistant", "sessionId": session, "timestamp": _lib.iso(at), "version": "2.1.0",
        "cwd": "C:\\Users\\demo\\proj", "isSidechain": False, "requestId": f"req_kw_{tag}",
        "message": {"id": f"msg_kw_{tag}", "role": "assistant", "model": _lib.OPUS,
                    "usage": _lib.usage(40, 300, read, w5m=w5m),
                    "content": [{"type": "text", "text": "Back."}]}}) + "\n"


def _paused(home, name, arm, read, w5m):
    """A transcript that paused before `arm` and resumed an hour after it."""
    session = _lib.sid(name)
    rel = f".claude/projects/{_lib.PROJECT}/{session}.jsonl"
    before = _lib.transcript(session, arm - 900, 3)
    after = _turn(session, arm + 3600, read, w5m, name)
    _lib.put(home, rel, before + after, arm + 3600)
    return session, str(home / rel), len(before.encode("utf-8"))


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    old_arm = now - 20 * DAY
    new_arm = now - 2 * 3600
    warm_sid, warm_path, warm_size = _paused(home, "kw-warm", old_arm, PREFIX - 5000, 1000)
    cold_sid, cold_path, cold_size = _paused(home, "kw-cold", new_arm - 3000, 1000, PREFIX - 4000)
    cold_arm = new_arm - 3000

    def arm(session, ts, path, size, **extra):
        return dict({"session_id": session, "ts": ts, "transcript_path": path, "transcript_mtime": ts,
                     "last_turn_ts": ts - 60, "byte_size": size, "prefix_proxy": PREFIX,
                     "model": _lib.OPUS, "ttl_kind": "5m"}, **extra)

    records = [
        arm(warm_sid, old_arm, warm_path, warm_size, owner=4242, pings_fired=[old_arm + 240]),
        arm(cold_sid, cold_arm, cold_path, cold_size, pings_fired=[cold_arm + 240]),
        arm(_lib.sid("kw-idle"), now - 3 * 3600, warm_path, warm_size, pings_fired=[]),
        arm(_lib.sid("kw-booked"), now - 4 * 3600, warm_path, warm_size, pings_fired=[now - 4 * 3600 + 240]),
        arm(_lib.sid("kw-failed"), now - 5 * 3600, warm_path, warm_size, pings_fired=[now - 5 * 3600 + 240],
            ping_failed=True),
        arm(_lib.sid("kw-odd"), now - 6 * 3600, warm_path, warm_size, pings_fired=5),
    ]
    _lib.put(home, "snap/keepwarm_pauses_v2.jsonl", "".join(json.dumps(r) + "\n" for r in records), now - 600)
    ledger = [
        {"source": "keepwarm-headless", "status": "ok", "proof": True, "session_id": warm_sid,
         "action_id": "kw1", "ts": old_arm + 241, "cost_usd": 0.02},
        {"source": "keepwarm-headless", "status": "ok", "proof": True, "session_id": cold_sid,
         "action_id": "kw2", "ts": cold_arm + 241, "cost_usd": 0.03},
        {"status": "realized", "session_id": _lib.sid("kw-booked"),
         "pause_key": f"{_lib.sid('kw-booked')}|{now - 4 * 3600}", "realized_usd": 0.4, "ts": now - 3 * 3600},
    ]
    _lib.put(home, "snap/keepwarm_ledger.jsonl", "".join(json.dumps(r) + "\n" for r in ledger), now - 600)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}
