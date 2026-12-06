"""The Python side of hook_equivalence_dashboard.py. Run in a child with the scenario's env.

    python dashboard_oracle_run.py prepare ROOT SPEC.json          fill trends.db with Python's real writers
    python dashboard_oracle_run.py build ROOT NOW OUT [--coverage] build the dashboard, keep its data model

The clock (time.time, datetime.now, date.today, ...) is frozen BEFORE measure is imported;
time.monotonic is left alone, so budgets still expire.
"""
import datetime as _dt
import hashlib
import json
import sys
import time
from pathlib import Path

CLOCK = {"now": 0.0}


def freeze(now):
    CLOCK["now"] = float(now)
    real_datetime, real_date = _dt.datetime, _dt.date
    real_localtime, real_gmtime = time.localtime, time.gmtime
    time.time = lambda: CLOCK["now"]
    time.time_ns = lambda: int(CLOCK["now"] * 1e9)
    time.localtime = lambda secs=None: real_localtime(CLOCK["now"] if secs is None else secs)
    time.gmtime = lambda secs=None: real_gmtime(CLOCK["now"] if secs is None else secs)

    def meta(real):
        # isinstance(x, datetime) must stay true for the C-built instances.
        return type("Frozen" + real.__name__ + "Meta", (type,), {
            "__instancecheck__": lambda cls, obj: isinstance(obj, real),
            "__subclasscheck__": lambda cls, sub: issubclass(sub, real),
        })

    class FrozenDatetime(real_datetime, metaclass=meta(real_datetime)):
        @classmethod
        def now(cls, tz=None):
            return real_datetime.fromtimestamp(CLOCK["now"], tz)

        @classmethod
        def utcnow(cls):
            return real_datetime.fromtimestamp(CLOCK["now"], _dt.timezone.utc).replace(tzinfo=None)

        @classmethod
        def today(cls):
            return real_datetime.fromtimestamp(CLOCK["now"])

    class FrozenDate(real_date, metaclass=meta(real_date)):
        @classmethod
        def today(cls):
            return real_date.fromtimestamp(CLOCK["now"])

    _dt.datetime, _dt.date = FrozenDatetime, FrozenDate


def load_measure(root):
    sys.path.insert(0, str(Path(root) / "skills" / "token-optimizer" / "scripts"))
    import measure
    return measure


def prepare(root, spec_path):
    spec = json.loads(Path(spec_path).read_text(encoding="utf-8"))
    freeze(spec["now"])
    measure = load_measure(root)
    if spec.get("collect"):
        measure.collect_sessions(days=90, quiet=True)
    writers = {"savings": "_log_savings_event", "compression": "_log_compression_event"}
    for event in spec.get("events", []):
        CLOCK["now"] = spec["now"] - event.get("ago", 0)
        getattr(measure, writers[event["kind"]])(**event["args"])


def digest(path):
    try:
        data = Path(path).read_bytes()
    except OSError:
        return None
    return {"size": len(data), "sha256": hashlib.sha256(data).hexdigest()}


def build(root, now, out, coverage):
    freeze(now)
    measure = load_measure(root)
    out = Path(out)
    out.mkdir(parents=True, exist_ok=True)
    sanitize = measure._sanitize_dashboard_paths

    def capture(data):
        data = sanitize(data)
        (out / "data.json").write_text(json.dumps(data, ensure_ascii=True, default=str), encoding="utf-8")
        return data

    measure._sanitize_dashboard_paths = capture
    seen = set()

    def profile(frame, event, _arg):
        if event == "call":
            code = frame.f_code
            if "token-optimizer" in code.co_filename or str(root) in code.co_filename:
                seen.add((Path(code.co_filename).name, code.co_name))

    if coverage:
        sys.setprofile(profile)
    page = measure.generate_standalone_dashboard(quiet=True, force=True)
    sys.setprofile(None)
    if coverage:
        (out / "coverage.json").write_text(json.dumps(sorted(seen), indent=1), encoding="utf-8")
    result = {"page": digest(page) if page else None,
              "meta": digest(Path(page).with_suffix(".meta.json")) if page else None}
    (out / "result.json").write_text(json.dumps(result), encoding="utf-8")
    return 0 if page else 1


def main(argv):
    if argv[0] == "prepare":
        prepare(argv[1], argv[2])
        return 0
    return build(argv[1], float(argv[2]), argv[3], "--coverage" in argv)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
