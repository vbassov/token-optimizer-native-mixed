package main

// sm_pyparse_snippets_test.go: hand-picked sources for TestSmParseSnippets, one
// per construct family (valid and invalid).

var smpySnippets = []string{
	// empty and layout
	"", "\n", "# c\n", "x=1", "x = 1\r\ny = 2\r\n", "x = 1\ry = 2\r", "\ufeffx = 1\n", "if x:\n\ty\n", "if x:\n    y\n  z\n",
	"x = (1,\n     2)\n", "x = 1 \\\n  + 2\n", "x = 1;y = 2;\n", "\fx = 1\n", "if 1:\n    pass\n\n# t\n  \n",
	// literals
	"x = 1_000\n", "x = 0x_ff, 0o17, 0b1010\n", "x = 1e5, .5, 5., 1_0.5e-3j\n", "x = 007\n", "x = 00\n", "x = 1__0\n",
	"x = 'a' 'b' u'c'\n", "x = b'a' b'\\x00\\n'\n", "x = 'a' b'b'\n", "x = r'\\n', rb'\\x'\n", "x = '''a\nb'''\n",
	"x = '\\N{BULLET} \\u00e9 \\U0001F600 \\101 \\x41 \\q'\n", "x = '\\ud800'\n", "x = '\\x4'\n", "x = b'\u00e9'\n",
	"x = 123456789012345678901234567890\n", "x = True, False, None, ...\n",
	// f-strings
	"f''\n", "f'a{b}c'\n", "f'{a!r:>{w}.{p}f}'\n", "f'{a=}'\n", "f'{a = !s:10}'\n", "f'{{}}'\n", "f'a' 'b' f'{c}'\n",
	"f'{x:{y:{z}}}'\n", "f'{(lambda: 1)}'\n", "f'{yield}'\n", "f'{*a, b}'\n", "f'{a:=1}'\n", "f'{(a:=1)}'\n",
	"f'}'\n", "f'{'\n", "f'{}'\n", "f'{x!q}'\n", "rf'\\n{a}'\n", "f'''{\na\n}'''\n", "f'{\"q\"}'\n", "f'{a:%H:%M}'\n",
	// expressions
	"a + b * c - d / e // f % g @ h ** -i\n", "a << 1 >> 2 & 3 ^ 4 | 5\n", "not a and b or c\n", "a < b <= c != d in e not in f is not g\n",
	"a if b else c\n", "lambda a, /, b=1, *c, d, e=2, **f: 0\n", "lambda *, a: 0\n", "lambda *: 0\n", "(x for x in y if x async for z in w)\n",
	"[a async for a in b]\n", "{k: v for k, v in d}\n", "{**a, 'b': 1}\n", "{*a, 1}\n", "a[1:2:3, ..., :, ::]\n", "a[*b]\n",
	"f(*a, b, **c, d=1)\n", "f(a for a in b)\n", "f(a=1, b)\n", "f(**a, *b)\n", "a.b.c(d)[e]\n", "await a\n", "(yield)\n",
	"(yield from a)\n", "(a := 1)\n", "a := 1\n", "x = *a, *b\n", "()\n", "(1,)\n", "1,\n", "(((a)))\n",
	// statements
	"a = b = c\n", "a, *b = c\n", "[a, (b, c)] = d\n", "a += 1\n", "a: int\n", "a.b: int = 1\n", "(a): int = 1\n",
	"del a, b[0], c.d\n", "pass\n", "break\n", "continue\n", "return 1\n", "raise\n", "raise a from b\n", "assert a, 'm'\n",
	"global a, b\n", "def f():\n    nonlocal a\n", "import a.b as c, d\n", "from . import a\n", "from ..b.c import (d as e, f,)\n",
	"from ... import a\n", "from a import *\n", "from __future__ import annotations\n", "type X[T: int, *Ts, **P] = list[T]\n",
	"type = 1\n", "match = 1\n", "case = 2\n", "_ = 3\n",
	// compound
	"if a:\n pass\nelif b:\n pass\nelse:\n pass\n", "while a:\n pass\nelse:\n pass\n", "for a, b in c, d:\n pass\n",
	"async def f():\n    async for a in b:\n        pass\n    async with c as d, e:\n        pass\n",
	"with (a as b, c as d):\n pass\n", "with (a, b):\n pass\n", "with (a):\n pass\n", "with (a) as b, (c):\n pass\n",
	"try:\n pass\nexcept A as e:\n pass\nexcept:\n pass\nelse:\n pass\nfinally:\n pass\n", "try:\n pass\nexcept* A:\n pass\n",
	"try:\n pass\n", "def f[T](a: int = 1, *b: str, **c) -> None:\n    'd'\n", "@a.b(c)\n@d\nclass E[T](F, metaclass=G):\n pass\n",
	"@(a := b)\ndef f(): pass\n", "def f(a, b=1, c): pass\n", "def f(a, a): pass\n", "def f(*, **a): pass\n",
	// match
	"match a:\n case 1 | 2:\n  pass\n case [b, *c]:\n  pass\n case {'k': v, **r}:\n  pass\n case P(x, y=1) if x:\n  pass\n case a.b:\n  pass\n case -1+2j:\n  pass\n case None | True:\n  pass\n case (a, b) as c:\n  pass\n case _:\n  pass\n",
	"match a, b:\n case x, y:\n  pass\n", "match(a)\n", "match -x:\n case _: pass\n",
	// errors
	"(\n", ")\n", "def :\n", "x = \n", "1 = x\n", "a + 1 = 2\n", "f() += 1\n", "del 1\n", "for 1 in a:\n pass\n", "x = $\n",
	"x = `a`\n", "print 'a'\n", "if a:\npass\n", "  x = 1\n", "x = 'abc\n", "x = '''abc\n", "a b\n", "else:\n pass\n",
	"True = 1\n", "(a, b) += 1\n", "(a, b): int\n", "None: int\n", "yield = 1\n", "async = 1\n", "x = 1\x00\n",
	"if 1:\n \tpass\n\t pass\n", "class A(x for x in y): pass\n", "[*a for a in b]\n", "{**a for a in b}\n",
}
