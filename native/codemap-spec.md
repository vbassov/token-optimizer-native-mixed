# Native code map and structure maps

What replaces `structure_map.py` (Python and JS/TS), `codemap_index.py`, `codemap.py`,
`codemap_reread.py`, `codemap_ledger.py` and the code-map half of `codemap_hint.py`.

## Where it lives

| Piece | Files |
|---|---|
| `ast.parse` / `ast.unparse` | `sm_ast.go`, `sm_pytok*.go`, `sm_pyparse*.go`, `sm_unparse*.go` |
| Structure maps (Python, JS/TS) | `sm_common.go`, `sm_python.go`, `sm_jsts.go`, `sm_entry.go` |
| Index, ledger, re-read outline | `cm_flags.go`, `cm_parse.go`, `cm_store.go`, `cm_ledger.go`, `cm_reread.go` |
| `toidx codemap find\|show\|callers\|outline\|deps\|refresh\|stats` | `cm_cmd.go` |

The index file, schema and rows are the Python ones, so either side can read the other's.

## Checked and not checked

Compared with CPython 3.12.13 before the unit tests were removed (`92203ab0`):

- parser: 1876 of 1877 real files and all 307 snippets agreed; the one file differed only
  while another process was editing it and agreed on rerun;
- unparser: 1,972,517 nodes, 0 mismatches;
- structure maps: 806 Python and JS/TS files of this repository, 0 differences in text,
  type, reason, token count, confidence and fingerprint.

Never run (compiled and vetted only): `toidx codemap`, the index build, the ledger, the
re-read outline deny and the SubagentStart hint with its background refresh. There is no
live A/B harness for them.

## Differences from Python

- The SubagentStart hint names `<toidx> codemap outline <path>` instead of the interpreter
  and `codemap.py`.
- `toidx codemap -h` prints the usage lines only, not argparse's full help.
- Very deep nesting: CPython raises `MemoryError` on some inputs this parser accepts, and a
  chain of about 3000 `elif` branches is refused here but accepted by CPython.
- The reference-ranking `RecursionError` depth is approximated (`smPyRecursionBudget`).
- A generated-file check over non-ASCII text may differ (`str.lower()`).
- 3.12 behaviour is followed where later CPython versions differ.

Where the port knows it may be approximating, it writes a `structure_unmatched:<reason>:<ext>`
line to the pre-read hand-off log: `generated_lower_unicode`, `flag_unsure`,
`savings_price`, `outline_panic`. The parser and recursion limits above are not logged.

## Not ported

`structure_replay.py`: only the `measure.py` replay/proof command runs it, no hook does.
