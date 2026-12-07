"""savings-effect: a spent scan budget. TOKEN_OPTIMIZER_EFFECT_SCAN_BUDGET_S=-1 leaves every
transcript unscanned, so sessions without rows fall in the "unknown" class (never not_ran)
and the overhead is zero."""
from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    return {"collect": True, "events": _lib.events()}


SCENARIO = {"seed": seed, "env": {"TOKEN_OPTIMIZER_EFFECT_SCAN_BUDGET_S": "-1"}}
