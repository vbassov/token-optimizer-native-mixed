"""A used install: setup files, three sessions, savings and compression rows."""
from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed}
