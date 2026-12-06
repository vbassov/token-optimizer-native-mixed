"""Oracle for the Go structure map (native/toidx/sm_*.go): structure_map.summarize_code_file
over many files, one JSON line per file.

    python sm_summary_many.py LISTFILE [--min-tokens N]

LISTFILE holds one path per line. With --min-tokens the file_tokens_est handed to the summarizer is
at least N, so small files reach the real parser/renderer instead of the below_min_tokens digest
(the Go test reads the value back from the line, so both sides see the same number).
Line format: {"path": ..., "result": {StructureMapResult fields}} or {"path": ..., "error": "..."}.
"""
import json
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent.parent / "skills" / "token-optimizer" / "scripts"))

import structure_map as sm  # noqa: E402


def main():
    listfile = sys.argv[1]
    min_tokens = 0
    if "--min-tokens" in sys.argv:
        min_tokens = int(sys.argv[sys.argv.index("--min-tokens") + 1])
    sys.setrecursionlimit(1000)
    out = sys.stdout
    for line in Path(listfile).read_text(encoding="utf-8").splitlines():
        path = line.strip()
        if not path:
            continue
        try:
            source = Path(path).read_text(encoding="utf-8", errors="replace")
            tokens = max(sm.estimate_tokens(source), min_tokens)
            res = sm.summarize_code_file(path, content=source, file_tokens_est=tokens)
            out.write(json.dumps({"path": path, "result": res.to_dict()}) + "\n")
        except Exception as exc:  # noqa: BLE001
            out.write(json.dumps({"path": path, "error": type(exc).__name__ + ": " + str(exc)}) + "\n")
    out.flush()


if __name__ == "__main__":
    main()
