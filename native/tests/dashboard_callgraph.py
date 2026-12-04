"""Static call graph of the Python plugin (native/dashboard-contract.md, section 1).

    python native/tests/dashboard_callgraph.py roots _measure/dashboard.py::generate_standalone_dashboard
    python native/tests/dashboard_callgraph.py calls _measure/savings.py::_dashboard_savings_data

`roots` prints the reachable function count and body lines per file; `calls` the direct callees.
Names in strings are not followed; `_measure_facade.X` resolves by name across `_measure/*`, so
the numbers are an upper bound.
"""
import ast, os, sys, collections, json
ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "skills", "token-optimizer", "scripts")
ROOT = os.path.normpath(ROOT)
files = []
for dp, dn, fn in os.walk(ROOT):
    dn[:] = [d for d in dn if d not in ("__pycache__", "fixtures", "tests", "_vendor")]
    for f in fn:
        if f.endswith(".py"):
            files.append(os.path.join(dp, f))

defs = {}
bymod = collections.defaultdict(dict)  # rel -> name -> key (top-level funcs and Class.method by simple name)
bymod_all = collections.defaultdict(lambda: collections.defaultdict(list))
glob_name = collections.defaultdict(list)  # name -> keys, only _measure/* modules + top
modinfo = {}
FACADE_NAMES = {"_measure_facade", "measure", "mf", "M", "_m", "facade"}

def modkey(rel):
    return rel[:-3].replace("/", ".")

def resolve_mod(cur_rel, level, module):
    # returns candidate rel path
    parts = cur_rel.split("/")[:-1]
    if level:
        parts = parts[: len(parts) - (level - 1)] if level > 1 else parts
    if module:
        parts = parts + module.split(".")
    base = "/".join(parts)
    for c in (base + ".py", base + "/__init__.py"):
        if os.path.exists(os.path.join(ROOT, c)):
            return c
    return None

trees = {}
for p in files:
    rel = os.path.relpath(p, ROOT).replace("\\", "/")
    try:
        src = open(p, encoding="utf-8").read()
        tree = ast.parse(src)
    except Exception as e:
        continue
    trees[rel] = (src, tree)

for rel, (src, tree) in trees.items():
    imports_mod = {}   # alias -> rel
    imports_name = {}  # name -> (rel, origname)
    for node in ast.walk(tree):
        if isinstance(node, ast.Import):
            for a in node.names:
                r = resolve_mod(rel, 0, a.name) or resolve_mod("x.py", 0, a.name)
                if r:
                    imports_mod[a.asname or a.name.split(".")[0]] = r
        elif isinstance(node, ast.ImportFrom):
            mod = node.module or ""
            r = resolve_mod(rel, node.level, mod) if (node.level or True) else None
            if r is None and not node.level:
                r = resolve_mod("x.py", 0, mod)
            for a in node.names:
                # could be submodule
                sub = resolve_mod(rel, node.level, (mod + "." if mod else "") + a.name)
                if sub is None and not node.level:
                    sub = resolve_mod("x.py", 0, (mod + "." if mod else "") + a.name)
                if sub:
                    imports_mod[a.asname or a.name] = sub
                elif r:
                    imports_name[a.asname or a.name] = (r, a.name)
    modinfo[rel] = (imports_mod, imports_name)

    def visit(node, prefix, cls):
        for ch in ast.iter_child_nodes(node):
            if isinstance(ch, (ast.FunctionDef, ast.AsyncFunctionDef)):
                key = f"{rel}::{prefix}{ch.name}"
                n = ch.end_lineno - ch.lineno + 1
                defs[key] = dict(rel=rel, name=ch.name, lines=n, start=ch.lineno, node=ch, cls=cls)
                bymod_all[rel][ch.name].append(key)
                if not prefix:
                    bymod[rel][ch.name] = key
            elif isinstance(ch, ast.ClassDef):
                visit(ch, prefix + ch.name + ".", ch.name)
    visit(tree, "", None)

for key, d in defs.items():
    if d["rel"].startswith("_measure/") or "/" not in d["rel"]:
        if "." not in key.split("::")[1]:
            glob_name[d["name"]].append(key)

def callees(key):
    d = defs[key]
    rel = d["rel"]
    imod, iname = modinfo[rel]
    out = set()
    facade_aliases = set(FACADE_NAMES)
    for sub in ast.walk(d["node"]):
        if isinstance(sub, ast.Assign) and isinstance(sub.value, ast.Call):
            f = sub.value.func
            if (isinstance(f, ast.Attribute) and f.attr == "facade") or (isinstance(f, ast.Name) and f.id == "facade"):
                for t in sub.targets:
                    if isinstance(t, ast.Name):
                        facade_aliases.add(t.id)
    for sub in ast.walk(d["node"]):
        if isinstance(sub, ast.Name) and isinstance(sub.ctx, ast.Load):
            nm = sub.id
            if nm in bymod[rel]:
                out.add(bymod[rel][nm])
            elif nm in iname:
                r, on = iname[nm]
                if on in bymod.get(r, {}):
                    out.add(bymod[r][on])
            elif nm in glob_name and rel.startswith("_measure/") and nm not in dir(__builtins__):
                # bare global in a _measure module: may come from `from measure import` -> skip
                pass
        elif isinstance(sub, ast.Attribute):
            base = sub.value
            if isinstance(base, ast.Name):
                b = base.id
                if b in facade_aliases:
                    c = glob_name.get(sub.attr, [])
                    for x in c:
                        out.add(x)
                elif b in imod:
                    r = imod[b]
                    if sub.attr in bymod.get(r, {}):
                        out.add(bymod[r][sub.attr])
                elif b in ("self", "cls") and d["cls"]:
                    for x in bymod_all[rel].get(sub.attr, []):
                        out.add(x)
    return out

cache = {}
def cal(k):
    if k not in cache:
        cache[k] = callees(k)
    return cache[k]

def reach(roots, stop=()):
    seen = set()
    stack = list(roots)
    while stack:
        k = stack.pop()
        if k in seen:
            continue
        seen.add(k)
        for x in cal(k):
            if x not in seen and not any(x.endswith(s) for s in stop):
                stack.append(x)
    return seen

def per_file(seen):
    per = collections.Counter(); cnt = collections.Counter()
    for k in seen:
        per[defs[k]["rel"]] += defs[k]["lines"]; cnt[defs[k]["rel"]] += 1
    return per, cnt

def find(a):
    if a in defs:
        return [a]
    return [k for k in defs if k.endswith("::" + a)]

if __name__ == "__main__":
    mode = sys.argv[1]
    if mode == "roots":
        roots = []
        for a in sys.argv[2:]:
            m = find(a)
            if not m: print("NOROOT", a)
            roots += m
        seen = reach(roots)
        per, cnt = per_file(seen)
        print("TOTAL fns", len(seen), "lines", sum(per.values()))
        for f, n in per.most_common(60):
            print(f"{n:7d} {cnt[f]:5d} {f}")
    elif mode == "calls":
        for a in sys.argv[2:]:
            for k in find(a):
                print(k, defs[k]["start"], defs[k]["lines"])
                for c in sorted(cal(k)):
                    print("   ->", c, defs[c]["lines"])
