"""The base install billed through the API, on a non-default pricing tier."""
import json

from . import _lib


def seed(home, now):
    _lib.setup(home, now)
    _lib.sessions(home, now)
    _lib.put(home, "snap/config/config.json", json.dumps({"pricing_tier": "bedrock"}), now - _lib.DAY)
    return {"collect": True, "events": _lib.events()}


# A placeholder value: only its presence changes the billing mode.
SCENARIO = {"seed": seed, "env": {"ANTHROPIC_API_KEY": "placeholder-not-a-key"}}
