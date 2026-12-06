"""Batch oracle for the Go port of ast.unparse (native/toidx/sm_unparse*.go).

    python -I sm_unparse_dump_many.py [--src] [--list LISTFILE] [FILE.py ...]
        one JSON line per file on stdout, in the format of sm_ast_dump.py (read its
        docstring) plus a top-level "file" key. LISTFILE holds one path per line.
        A str Constant whose value holds lone surrogates (JSON readers turn them into
        U+FFFD) also carries "smu_wtf8": value.encode("utf-8", "surrogatepass").hex(),
        the exact string as WTF-8 bytes.
    python -I sm_unparse_dump_many.py --nonprintable
        the code points c with not chr(c).isprintable() (the table of this
        interpreter's Unicode version) as ranges "gap.len" in hex, gap counted from
        the end of the previous range, 16 per line: the smuNonPrintableTable text.
"""
import ast
import json
import sys

OPS = (ast.operator, ast.boolop, ast.unaryop, ast.cmpop)


def const(value):
    if value is None:
        return {"t": "None"}
    if value is Ellipsis:
        return {"t": "Ellipsis"}
    if isinstance(value, bool):
        return {"t": "bool", "v": value}
    if isinstance(value, int):
        try:
            return {"t": "int", "v": str(value)}
        except ValueError:
            # more digits than sys.get_int_max_str_digits(): str() raises, hex() does not
            return {"t": "int", "v": str(_big_int(value))}
    if isinstance(value, float):
        return {"t": "float", "v": repr(value), "h": value.hex()}
    if isinstance(value, complex):
        return {"t": "complex", "v": repr(value), "h": value.imag.hex()}
    if isinstance(value, bytes):
        return {"t": "bytes", "v": value.hex()}
    if isinstance(value, str):
        return {"t": "str", "v": value}
    raise TypeError(type(value))


def _big_int(value):
    old = sys.get_int_max_str_digits()
    sys.set_int_max_str_digits(0)
    try:
        return str(value)
    finally:
        sys.set_int_max_str_digits(old)


def scalar(v):
    return v if (v is None or isinstance(v, (str, int, bool))) else str(v)


def dump(node, with_src):
    out = {"_": type(node).__name__}
    for attr in ("lineno", "end_lineno"):
        if hasattr(node, attr):
            out[attr] = getattr(node, attr)
    if hasattr(node, "col_offset"):
        out["col"] = node.col_offset
        out["end_col"] = getattr(node, "end_col_offset", None)
    for name in node._fields:
        if name == "ctx":
            continue
        v = getattr(node, name, None)
        if isinstance(node, ast.Constant) and name == "value":
            out[name] = const(v)
            if isinstance(v, str):
                try:
                    v.encode("utf-8")
                except UnicodeEncodeError:
                    out["smu_wtf8"] = v.encode("utf-8", "surrogatepass").hex()
        elif isinstance(v, ast.AST):
            out[name] = dump(v, with_src)
        elif isinstance(v, list):
            out[name] = [dump(x, with_src) if isinstance(x, ast.AST) else scalar(x) for x in v]
        else:
            out[name] = scalar(v)
    if with_src and (isinstance(node, (ast.expr, ast.Module)) or (
            isinstance(node, ast.stmt) and not hasattr(node, "body"))):
        try:
            out["src"] = ast.unparse(node)
        except Exception as exc:  # noqa: BLE001
            out["src_error"] = type(exc).__name__
    return out


def one(path, with_src):
    try:
        with open(path, "rb") as fh:
            raw = fh.read()
    except OSError as exc:
        return {"file": path, "ok": False, "error": "OSError:" + type(exc).__name__}
    source = raw.decode("utf-8", errors="replace")
    try:
        tree = ast.parse(source, filename=path)
    except (SyntaxError, ValueError, RecursionError, MemoryError) as exc:
        return {"file": path, "ok": False, "error": type(exc).__name__}
    old = sys.getrecursionlimit()
    sys.setrecursionlimit(100000)  # as sm_ast_dump.py: after the parse
    try:
        return {"file": path, "ok": True, "tree": dump(tree, with_src)}
    except (RecursionError, MemoryError) as exc:
        return {"file": path, "ok": False, "error": "dump:" + type(exc).__name__}
    finally:
        sys.setrecursionlimit(old)


def nonprintable():
    ranges = []
    lo = None
    for c in range(0x110000):
        np = not chr(c).isprintable()
        if np and lo is None:
            lo = c
        elif not np and lo is not None:
            ranges.append((lo, c - 1))
            lo = None
    if lo is not None:
        ranges.append((lo, 0x10FFFF))
    # compact: "gap.len" in hex, gap from the end of the previous range
    toks, end = [], 0
    for lo, hi in ranges:
        toks.append("%x.%x" % (lo - end, hi - lo + 1))
        end = hi + 1
    lines = [" ".join(toks[i:i + 16]) for i in range(0, len(toks), 16)]
    sys.stdout.write("\n".join(lines) + "\n")


def main():
    args = sys.argv[1:]
    if "--nonprintable" in args:
        nonprintable()
        return
    with_src = "--src" in args
    files = []
    i = 0
    while i < len(args):
        a = args[i]
        if a == "--list":
            with open(args[i + 1], encoding="utf-8") as fh:
                files.extend(line.rstrip("\r\n") for line in fh if line.strip())
            i += 2
            continue
        if a != "--src":
            files.append(a)
        i += 1
    out = sys.stdout.buffer
    for path in files:
        doc = one(path, with_src)
        out.write(json.dumps(doc).encode("ascii"))
        out.write(b"\n")
        out.flush()


if __name__ == "__main__":
    main()
