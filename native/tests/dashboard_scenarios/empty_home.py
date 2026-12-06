"""A fresh install: an empty ~/.claude, no trends.db."""


def seed(home, now):
    (home / ".claude").mkdir(parents=True, exist_ok=True)
    return {}


SCENARIO = {"seed": seed}
