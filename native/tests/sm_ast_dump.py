"""Oracle for the Go port of ast.parse / ast.unparse (native/toidx/sm_*.go).

    python sm_ast_dump.py FILE.py [--src]      one JSON document on stdout:
        {"ok": true, "tree": <node>}           when ast.parse succeeds
        {"ok": false, "error": "SyntaxError"}  when it raises (SyntaxError, ValueError, RecursionError, MemoryError)
    With --src every expression node and every simple statement also carries
    "src": ast.unparse(node), and the module carries "src" too; a node whose
    unparse raises carries "src_error" instead.

Node format (mirrors the Go smNode in sm_ast.go):
    {"_": "ClassName", "lineno": n, "end_lineno": n, "col": n, "end_col": n, <field>: <value>, ...}
    fields are in the class's _fields order, `ctx` is left out; the position keys exist only when the
    class has them; operators are {"_": "Add"} leaves; a list is a JSON array (None -> null);
    scalars are JSON strings / numbers / booleans / null; Constant.value is
    {"t": "str", "v": ...} | {"t": "bytes", "v": "<hex>"} | {"t": "int", "v": "<decimal>"} |
    {"t": "float", "v": repr, "h": float.hex()} | {"t": "complex", "v": repr, "h": imag.hex()} |
    {"t": "bool", "v": true|false} | {"t": "None"} | {"t": "Ellipsis"}.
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
        return {"t": "int", "v": str(value)}
    if isinstance(value, float):
        return {"t": "float", "v": repr(value), "h": value.hex()}
    if isinstance(value, complex):
        return {"t": "complex", "v": repr(value), "h": value.imag.hex()}
    if isinstance(value, bytes):
        return {"t": "bytes", "v": value.hex()}
    if isinstance(value, str):
        return {"t": "str", "v": value}
    raise TypeError(type(value))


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


def main():
    path = sys.argv[1]
    with_src = "--src" in sys.argv[2:]
    with open(path, "rb") as fh:
        raw = fh.read()
    source = raw.decode("utf-8", errors="replace")
    try:
        tree = ast.parse(source, filename=path)
    except (SyntaxError, ValueError, RecursionError, MemoryError) as exc:
        json.dump({"ok": False, "error": type(exc).__name__}, sys.stdout)
        return
    sys.setrecursionlimit(100000)
    json.dump({"ok": True, "tree": dump(tree, with_src)}, sys.stdout)


if __name__ == "__main__":
    main()
