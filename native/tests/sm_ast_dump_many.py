"""Batch oracle for the Go port of ast.parse (native/toidx/sm_pyparse*.go).

    python sm_ast_dump_many.py LIST OUTDIR [--src]

LIST holds one job per line: "KEY<TAB>PATH". For every job the JSON document
sm_ast_dump.py would print for PATH (same format, see its docstring) is written
to OUTDIR/KEY.json (via a temporary file, so an interrupted run leaves no
partial outputs). Unexpected failures write {"ok": false, "error": "<class>",
"oracle_crash": true}.
"""
import ast
import json
import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import sm_ast_dump  # noqa: E402


def one(path, with_src):
    with open(path, "rb") as fh:
        raw = fh.read()
    source = raw.decode("utf-8", errors="replace")
    sys.setrecursionlimit(1000)
    try:
        tree = ast.parse(source, filename=path)
    except (SyntaxError, ValueError, RecursionError, MemoryError) as exc:
        return {"ok": False, "error": type(exc).__name__}
    sys.setrecursionlimit(100000)
    return {"ok": True, "tree": sm_ast_dump.dump(tree, with_src)}


def main():
    list_path, out_dir = sys.argv[1], sys.argv[2]
    with_src = "--src" in sys.argv[3:]
    with open(list_path, encoding="utf-8") as fh:
        jobs = [ln.rstrip("\n").split("\t", 1) for ln in fh if ln.strip()]
    for key, path in jobs:
        try:
            doc = one(path, with_src)
        except Exception as exc:  # noqa: BLE001
            doc = {"ok": False, "error": type(exc).__name__, "oracle_crash": True}
        tmp = os.path.join(out_dir, key + ".tmp")
        try:
            with open(tmp, "w", encoding="utf-8") as out:
                json.dump(doc, out)
        except (RecursionError, ValueError):
            with open(tmp, "w", encoding="utf-8") as out:
                json.dump({"ok": False, "error": "DumpFailed", "oracle_crash": True}, out)
        os.replace(tmp, os.path.join(out_dir, key + ".json"))


if __name__ == "__main__":
    main()
