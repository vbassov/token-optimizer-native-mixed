import json, sys, re
p = sys.argv[1]
s = open(p, encoding="utf-8").read()
i = s.index("window.__TOKEN_DATA__ = ") + len("window.__TOKEN_DATA__ = ")
data, end = json.JSONDecoder().raw_decode(s[i:])

DYN = {  # path -> description of the dynamic key space
    "trends.tool_calls": "tool name -> int",
    "trends.subagents": "subagent type -> int",
    "trends.skills.used": "skill name -> obj/int",
    "trends.model_mix": "model family -> int",
    "trends.billable_model_mix": "model family -> int",
    "session_turns": "session key -> list of turn rows",
}
def t(v):
    if v is None: return "null"
    if isinstance(v, bool): return "bool"
    if isinstance(v, int): return "int"
    if isinstance(v, float): return "float"
    if isinstance(v, str): return "str"
    if isinstance(v, list): return "list"
    return "obj"

out = []
def norm_key(k):
    if k.startswith("claude_md_project_"):
        return "claude_md_project_<slug>"
    return k

def walk(v, path, depth, maxd):
    ind = "  " * depth
    name = path.split(".")[-1] if path else "data"
    if isinstance(v, dict):
        if path in DYN:
            out.append(f"{ind}- `{name}`: obj, dynamic keys ({DYN[path]})")
            return
        keys = []
        seen = set()
        for k in v:
            nk = norm_key(k)
            if nk in seen: continue
            seen.add(nk)
            keys.append((nk, v[k]))
        out.append(f"{ind}- `{name}`: obj ({len(v)} keys)")
        if depth < maxd:
            for nk, x in keys:
                walk(x, (path + "." if path else "") + nk, depth + 1, maxd)
        else:
            if keys:
                out.append(f"{ind}  - keys: " + ", ".join(f"`{k}`" for k, _ in keys))
    elif isinstance(v, list):
        el = ""
        if v:
            e = v[0]
            if isinstance(e, dict):
                el = " of obj{" + ", ".join(e.keys()) + "}"
            else:
                el = " of " + t(e)
        out.append(f"{ind}- `{name}`: list{el}")
    else:
        out.append(f"{ind}- `{name}`: {t(v)}")

walk(data, "", 0, int(sys.argv[2]) if len(sys.argv) > 2 else 2)
open(sys.argv[3], "w", encoding="utf-8").write("\n".join(out) + "\n")
print(len(out))
