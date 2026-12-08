"""_collect_trends_from_jsonl: no trends.db at all (nothing collected, no event logged), so the
trends dict and the 7/30-day TTL summaries come from the in-memory parse of every transcript.
A shorter copy of one session in a second project dir loses the per-session dedupe. That dir
is dated back to the copy's own time: get_session_baselines guesses the project dir by the
newest directory mtime (the cwd matches none), so it has to stay the main project dir."""
import os

from . import _lib

DAY = _lib.DAY


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    start = now - 3 * DAY - 3600
    copy = _lib.put(home, f".claude/projects/C--Users-demo-proj-beta/{_lib.sid('two')}.jsonl",
                    _lib.transcript(_lib.sid("two"), start, 3, _lib.SONNET), start + 3 * 120)
    os.utime(copy.parent, (start + 3 * 120, start + 3 * 120))
    return {}


SCENARIO = {"seed": seed}
