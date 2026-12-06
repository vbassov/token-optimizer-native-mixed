package main

// sm_unparse_test.go: smUnparse against CPython's ast.unparse. The oracle is
// native/tests/sm_unparse_dump_many.py (one sm_ast_dump.py document per file,
// with "src" = ast.unparse(node) on every expression, simple statement and module).
//
//   SM_ORACLE_PYTHON   the interpreter (CI target: CPython 3.12)
//   SM_CORPUS          ";"-separated files / directories (default: the repo's
//                      skills, hooks, tests, native/tests and the interpreter's Lib/)
//   SMU_ORACLE_JSONL   ";"-separated files of oracle lines to read instead of
//                      running the interpreter (development cache)
//   SMU_COMPARE_PYTHON a second interpreter: TestSmUnparseOracleVersions lists
//                      every unparse text that differs between the two

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- oracle plumbing -------------------------------------------------------------

func smuScript(t testing.TB) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", "tests", "sm_unparse_dump_many.py"))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// smuPythonOK skips the test when the oracle interpreter cannot run.
func smuPythonOK(t testing.TB, py string) {
	t.Helper()
	if err := exec.Command(py, "-I", "-c", "import ast").Run(); err != nil {
		t.Skipf("oracle python %q unavailable: %v", py, err)
	}
}

// smuOracleLines runs the batch oracle over files with `procs` interpreters and
// hands every output line to fn (concurrently, from one goroutine per process).
func smuOracleLines(t testing.TB, py string, files []string, withSrc bool, fn func(line []byte)) {
	t.Helper()
	procs := runtime.NumCPU()
	if procs > len(files) {
		procs = len(files)
	}
	if procs == 0 {
		return
	}
	// balance by size: biggest first, round-robin
	type sized struct {
		path string
		size int64
	}
	list := make([]sized, len(files))
	for i, f := range files {
		var sz int64
		if st, err := os.Stat(f); err == nil {
			sz = st.Size()
		}
		list[i] = sized{f, sz}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].size > list[j].size })
	chunks := make([][]string, procs)
	for i, s := range list {
		chunks[i%procs] = append(chunks[i%procs], s.path)
	}
	dir := t.TempDir()
	script := smuScript(t)
	var wg sync.WaitGroup
	errs := make(chan error, procs)
	for i, chunk := range chunks {
		listFile := filepath.Join(dir, fmt.Sprintf("chunk%d.txt", i))
		if err := os.WriteFile(listFile, []byte(strings.Join(chunk, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		args := []string{"-I", script, "--list", listFile}
		if withSrc {
			args = append(args, "--src")
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			cmd := exec.Command(py, args...)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.StdoutPipe()
			if err != nil {
				errs <- err
				return
			}
			if err := cmd.Start(); err != nil {
				errs <- err
				return
			}
			smuEachLine(out, fn)
			if err := cmd.Wait(); err != nil {
				errs <- fmt.Errorf("oracle process: %v: %s", err, stderr.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func smuEachLine(r io.Reader, fn func(line []byte)) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 {
			fn(line)
		}
		if err != nil {
			return
		}
	}
}

// smuOracleFile is the "file" key of a batch line.
func smuOracleFile(line []byte) string {
	// {"file": "<path>", ...}: the key comes first
	const pre = `{"file": "`
	if !bytes.HasPrefix(line, []byte(pre)) {
		return "?"
	}
	rest := line[len(pre):]
	end := bytes.Index(rest, []byte(`", "ok"`))
	if end < 0 {
		return "?"
	}
	return strings.ReplaceAll(string(rest[:end]), `\\`, `\`)
}

// smuFixSurrogates restores str constants that hold lone surrogates: JSON
// readers turn those into U+FFFD, the oracle also sends the exact bytes.
func smuFixSurrogates(root *smNode) {
	smWalk(root, func(n *smNode) {
		if n.Kind != "Constant" {
			return
		}
		raw := n.str("smu_wtf8")
		if raw == "" {
			return
		}
		b, err := hex.DecodeString(raw)
		if err != nil {
			return
		}
		if f := n.field("value"); f != nil {
			if c, ok := f.Val.(smConst); ok {
				c.S = string(b)
				f.Val = c
			}
		}
	})
}

// smuCorpus is the file list: SM_CORPUS or the defaults.
func smuCorpus(t testing.TB, py string) []string {
	t.Helper()
	var roots []string
	if env := os.Getenv("SM_CORPUS"); env != "" {
		for _, p := range strings.Split(env, ";") {
			if p = strings.TrimSpace(p); p != "" {
				roots = append(roots, p)
			}
		}
	} else {
		repo, _ := filepath.Abs(filepath.Join("..", ".."))
		for _, d := range []string{"skills", "hooks", "tests", filepath.Join("native", "tests")} {
			roots = append(roots, filepath.Join(repo, d))
		}
		out, err := exec.Command(py, "-I", "-c", "import os;print(os.path.dirname(os.__file__))").Output()
		if err == nil {
			roots = append(roots, strings.TrimSpace(string(out)))
		}
	}
	var files []string
	for _, root := range roots {
		st, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !st.IsDir() {
			files = append(files, root)
			continue
		}
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				switch d.Name() {
				case "__pycache__", ".git", "node_modules", ".venv":
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(p, ".py") {
				files = append(files, p)
			}
			return nil
		})
	}
	sort.Strings(files)
	return files
}

// ---- comparison ----------------------------------------------------------------

type smuMismatch struct {
	file, kind string
	line, col  int
	want, got  string
	wantErr    string
	gotOK      bool
}

func (m smuMismatch) String() string {
	loc := fmt.Sprintf("%s:%d:%d %s", m.file, m.line, m.col, m.kind)
	if m.wantErr != "" {
		return fmt.Sprintf("%s: oracle raised %s, smUnparse gave %q", loc, m.wantErr, smuClip(m.got))
	}
	if !m.gotOK {
		return fmt.Sprintf("%s: smUnparse failed, oracle %q", loc, smuClip(m.want))
	}
	if m.kind == "Module" || strings.Count(m.want, "\n") > 2 {
		return loc + ": " + smuFirstLineDiff(m.want, m.got)
	}
	return fmt.Sprintf("%s:\n    oracle %q\n    go     %q", loc, smuClip(m.want), smuClip(m.got))
}

func smuClip(s string) string {
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

func smuFirstLineDiff(want, got string) string {
	wl, gl := strings.Split(want, "\n"), strings.Split(got, "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var a, b string
		if i < len(wl) {
			a = wl[i]
		}
		if i < len(gl) {
			b = gl[i]
		}
		if a != b || i >= len(wl) || i >= len(gl) {
			return fmt.Sprintf("first diff at output line %d (oracle %d lines, go %d):\n    oracle %q\n    go     %q",
				i+1, len(wl), len(gl), smuClip(a), smuClip(b))
		}
	}
	return "equal?"
}

// smuCheckDump compares smUnparse with every src / src_error of one document.
func smuCheckDump(file string, d *smOracleDump) (checked int, bad []smuMismatch) {
	smuFixSurrogates(d.Tree)
	smWalk(d.Tree, func(n *smNode) {
		want, hasSrc := d.Src[n]
		wantErr, hasErr := d.SrcEr[n]
		if !hasSrc && !hasErr {
			return
		}
		checked++
		got, ok := smUnparse(n)
		switch {
		case hasErr && ok:
			bad = append(bad, smuMismatch{file: file, kind: n.Kind, line: n.Lineno, col: n.Col, got: got, wantErr: wantErr, gotOK: true})
		case hasSrc && (!ok || got != want):
			bad = append(bad, smuMismatch{file: file, kind: n.Kind, line: n.Lineno, col: n.Col, want: want, got: got, gotOK: ok})
		}
	})
	return checked, bad
}

// ---- the corpus test -----------------------------------------------------------

func TestSmUnparseOracleCorpus(t *testing.T) {
	py := smOraclePython()
	var mu sync.Mutex
	var (
		files, parsed, nodes int
		skipped              = map[string]int{}
		bad                  []smuMismatch
		badFiles             = map[string]int{}
	)
	handle := func(line []byte) {
		file := smuOracleFile(line)
		d, err := smLoadOracle(line)
		var c int
		var b []smuMismatch
		if err == nil && d.OK {
			c, b = smuCheckDump(file, d)
		}
		mu.Lock()
		defer mu.Unlock()
		files++
		if err != nil {
			t.Errorf("%s: oracle line: %v", file, err)
			return
		}
		if !d.OK {
			skipped[d.Error]++
			return
		}
		parsed++
		nodes += c
		if len(b) > 0 {
			badFiles[file] += len(b)
			bad = append(bad, b...)
		}
	}
	start := time.Now()
	if env := os.Getenv("SMU_ORACLE_JSONL"); env != "" {
		for _, p := range strings.Split(env, ";") {
			f, err := os.Open(p)
			if err != nil {
				t.Fatal(err)
			}
			smuEachLine(f, handle)
			f.Close()
		}
	} else {
		smuPythonOK(t, py)
		corpus := smuCorpus(t, py)
		if len(corpus) == 0 {
			t.Skip("empty corpus")
		}
		smuOracleLines(t, py, corpus, true, handle)
	}
	t.Logf("corpus: %d files (%d parsed, skipped %v), %d nodes checked, %d mismatches in %d files, %v",
		files, parsed, skipped, nodes, len(bad), len(badFiles), time.Since(start).Round(time.Millisecond))
	if len(bad) == 0 {
		return
	}
	sort.SliceStable(bad, func(i, j int) bool {
		if bad[i].file != bad[j].file {
			return bad[i].file < bad[j].file
		}
		return bad[i].line < bad[j].line
	})
	limit := 40
	for i, m := range bad {
		if i == limit {
			t.Errorf("... and %d more", len(bad)-limit)
			break
		}
		t.Error(m.String())
	}
}

// TestSmUnparseOracleVersions lists every ast.unparse text that differs between
// SM_ORACLE_PYTHON and SMU_COMPARE_PYTHON on the corpus (nodes matched by kind
// and position). Informational: it logs, it does not fail.
func TestSmUnparseOracleVersions(t *testing.T) {
	pyB := os.Getenv("SMU_COMPARE_PYTHON")
	if pyB == "" {
		t.Skip("SMU_COMPARE_PYTHON not set")
	}
	pyA := smOraclePython()
	smuPythonOK(t, pyA)
	smuPythonOK(t, pyB)
	corpus := smuCorpus(t, pyA)
	dir := t.TempDir()
	for i, s := range append(append([]string{}, smuExotic...), func() []string {
		out := make([]string, len(smuCases))
		for i, c := range smuCases {
			out[i] = c.src
		}
		return out
	}()...) {
		f := filepath.Join(dir, fmt.Sprintf("exotic%02d.py", i))
		if err := os.WriteFile(f, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
		corpus = append(corpus, f)
	}
	type key struct {
		file, kind           string
		line, col, eline, ec int
	}
	collect := func(py string) (map[key]string, map[string]string) {
		var mu sync.Mutex
		srcs := map[key]string{}
		status := map[string]string{}
		smuOracleLines(t, py, corpus, true, func(line []byte) {
			file := smuOracleFile(line)
			d, err := smLoadOracle(line)
			if err != nil {
				return
			}
			local := map[key]string{}
			st := "ok"
			if !d.OK {
				st = d.Error
			} else {
				smWalk(d.Tree, func(n *smNode) {
					if n.Kind == "Module" {
						return
					}
					k := key{file, n.Kind, n.Lineno, n.Col, n.EndLineno, n.EndCol}
					if s, ok := d.Src[n]; ok {
						local[k] = s
					} else if e, ok := d.SrcEr[n]; ok {
						local[k] = "<raises " + e + ">"
					}
				})
			}
			mu.Lock()
			status[file] = st
			for k, v := range local {
				srcs[k] = v
			}
			mu.Unlock()
		})
		return srcs, status
	}
	a, stA := collect(pyA)
	b, stB := collect(pyB)
	var lines []string
	for f, s := range stA {
		if stB[f] != s {
			lines = append(lines, fmt.Sprintf("parse status %s: A=%s B=%s", f, s, stB[f]))
		}
	}
	for k, va := range a {
		if vb, ok := b[k]; ok && va != vb {
			lines = append(lines, fmt.Sprintf("%s:%d:%d %s\n    A %q\n    B %q", k.file, k.line, k.col, k.kind, smuClip(va), smuClip(vb)))
		}
	}
	sort.Strings(lines)
	t.Logf("%d differences between %s (A) and %s (B):", len(lines), pyA, pyB)
	for _, l := range lines {
		t.Log(l)
	}
}

// ---- hand-written cases ----------------------------------------------------------

// smuCases: module source -> ast.unparse(module) text, verified with CPython 3.12.13.
var smuCases = []struct{ src, want string }{
	// precedence and parentheses
	{"-1 ** 2\n(-1) ** 2\n2 ** -1\n2 ** 3 ** 4\n(2 ** 3) ** 4\n", "-1 ** 2\n(-1) ** 2\n2 ** (-1)\n2 ** 3 ** 4\n(2 ** 3) ** 4"},
	{"a - (b - c)\n(a - b) - c\na * (b + c)\nnot not a\n-(-a)\n~a + +b\n", "a - (b - c)\na - b - c\na * (b + c)\nnot not a\n--a\n~a + +b"},
	{"a and b and c and not d\na or (b and c)\n(a or b) and c\nnot a == b\n(not a) == b\n", "a and b and c and (not d)\na or (b and c)\n(a or b) and c\nnot a == b\n(not a) == b"},
	{"a < b < c\n(a < b) < c\na < (b < c)\na if b else c if d else e\n(a if b else c) if d else e\n", "a < b < c\n(a < b) < c\na < (b < c)\na if b else c if d else e\n(a if b else c) if d else e"},
	{"x = yield\nx = yield y\nawait (await x)\nf((yield))\n(yield) + 1\nx = yield from y\n", "x = (yield)\nx = (yield y)\nawait (await x)\nf((yield))\n(yield) + 1\nx = (yield from y)"},
	{"(x := 1)\nf(x := 1)\n[y := 2, 3]\nlambda: (x := 1)\n", "(x := 1)\nf((x := 1))\n[(y := 2), 3]\nlambda: (x := 1)"},
	{"lambda: 0\nlambda *a, **k: 0\nlambda a, /, b=1, *, c, d=2, **e: a\n(lambda: 0)()\nx = lambda: (yield)\n", "lambda: 0\nlambda *a, **k: 0\nlambda a, /, b=1, *, c, d=2, **e: a\n(lambda: 0)()\nx = lambda: (yield)"},
	// tuples, subscripts, slices, starred
	{"()\n(1,)\n1, 2\nx = 1, 2\na[1, 2]\na[(1,)]\na[()]\na[1:2, ::3]\na[*b]\nf(*a, *b, **c)\n*a, b = c\n", "()\n(1,)\n(1, 2)\nx = (1, 2)\na[1, 2]\na[1,]\na[()]\na[1:2, ::3]\na[*b,]\nf(*a, *b, **c)\n*a, b = c"},
	{"for x, y in z: pass\n[x for x, y in z if a if b]\n{k: v for k, v in d}\n{x async for x in y}\n(x for x in (yield))\n", "for x, y in z:\n    pass\n[x for x, y in z if a if b]\n{k: v for k, v in d}\n{x async for x in y}\n(x for x in (yield))"},
	{"{}\n{**a, 'b': 1}\n{1, 2}\nset()\n{**(a or b)}\n[*a, *(b or c)]\n", "{}\n{**a, 'b': 1}\n{1, 2}\nset()\n{**(a or b)}\n[*a, *(b or c)]"},
	// literals
	{"1 .real\n1.0.real\nTrue.real\n1j\n1e16j\n1.5j\n1+2j\n1e309\n1e309j\n0xff\n1_000\n0.1\n1e-05\n1e16\n123456789012345678.0\n", "1 .real\n1.0.real\nTrue .real\n1j\n1e+16j\n1.5j\n1 + 2j\n1e309\n1e309j\n255\n1000\n0.1\n1e-05\n1e+16\n1.2345678901234568e+17"},
	// (a leading string statement is the module docstring: triple quotes)
	{"'a'\n\"it's\"\n'say \"hi\"'\n'both \\' \"'\n'\\n\\t\\r\\x00\\x7f'\n'\\xa0\\u2028\\U0001f600é'\nb'\\x00\\'\"\\xff'\nu'x'\n...\nNone\n", "\"\"\"a\"\"\"\n\"it's\"\n'say \"hi\"'\n'both \\' \"'\n'\\n\\t\\r\\x00\\x7f'\n'\\xa0\\u2028😀é'\nb'\\x00\\'\"\\xff'\nu'x'\n...\nNone"},
	// docstrings
	{"'''doc'''\nx = 1\n", "\"\"\"doc\"\"\"\nx = 1"},
	{"def f():\n    \"doc with \\\"\\\"\\\" inside\"\n", "def f():\n    '''doc with \"\"\" inside'''"},
	{"class C:\n    'ends with quote\"'\n    x = 1\n", "class C:\n    '''ends with quote\"'''\n    x = 1"},
	{"def f():\n    '''a\\nb\\\\c\\x00'''\n", "def f():\n    \"\"\"a\nb\\\\c\\x00\"\"\""},
	{"'''both \\''' and \"\"\" '''\n", "'''both \\'\\'\\' and \"\"\" '''"},
	{"u'''udoc'''\n", "u\"\"\"udoc\"\"\""},
	// f-strings
	{"f'{x!r:>{w}} {y=}'\nf\"{'a'}\"\nf'{x:{y}.{z}f}'\nf'{ {1: 2}[1] }'\nf'{{}}'\nf'a\\n{b}'\n", "f'{x!r:>{w}} y={y!r}'\nf\"{'a'}\"\nf'{x:{y}.{z}f}'\nf'{ {1: 2}[1]}'\nf'{{}}'\nf'a\\n{b}'"},
	{"f'''{a!s}\\'\"'''\nf'{x:\\'}'\nf\"{f'{x}'}\"\nf'{(lambda: 1)()}'\nf'{x,}'\nf'{yield}'\n", ""},
	// statements
	{"from . import a\nfrom ..b.c import d as e, f\nimport a.b as c, d\nglobal x, y\ndel a, b[1]\nassert x, 'm'\nraise\nraise E from c\n", "from . import a\nfrom ..b.c import d as e, f\nimport a.b as c, d\nglobal x, y\ndel a, b[1]\nassert x, 'm'\nraise\nraise E from c"},
	{"x: int\n(y): int = 1\na.b: c\nx += 1\nx **= 2\n", "x: int\n(y): int = 1\na.b: c\nx += 1\nx **= 2"},
	{"try:\n    pass\nexcept* E as e:\n    pass\nelse:\n    pass\nfinally:\n    pass\ntry:\n    pass\nexcept:\n    pass\n", "try:\n    pass\nexcept* E as e:\n    pass\nelse:\n    pass\nfinally:\n    pass\ntry:\n    pass\nexcept:\n    pass"},
	{"if a:\n    pass\nelif b:\n    pass\nelse:\n    if c:\n        pass\n    x = 1\nwhile a:\n    break\nelse:\n    continue\n", "if a:\n    pass\nelif b:\n    pass\nelse:\n    if c:\n        pass\n    x = 1\nwhile a:\n    break\nelse:\n    continue"},
	{"async def f(a, /, b: int = 1, *c: str, d, e=2, **g) -> None:\n    async with a as (b, c), d:\n        async for x in y:\n            await z\n", "async def f(a, /, b: int=1, *c: str, d, e=2, **g) -> None:\n    async with a as (b, c), d:\n        async for x in y:\n            await z"},
	{"@d1\n@d2(x)\nclass C(B, metaclass=M, **kw):\n    def f(self): pass\n    class D: pass\nx = 1\ndef g(): pass\n", "@d1\n@d2(x)\nclass C(B, metaclass=M, **kw):\n\n    def f(self):\n        pass\n\n    class D:\n        pass\nx = 1\n\ndef g():\n    pass"},
	{"type X[T: int, *Ts, **P] = list[T]\ndef f[T](x: T) -> T: pass\nclass C[T]: pass\n", "type X[T: int, *Ts, **P] = list[T]\n\ndef f[T](x: T) -> T:\n    pass\n\nclass C[T]:\n    pass"},
	{"match x:\n    case 1 | 2 as y if y:\n        pass\n    case [a, *_, (b as c)]:\n        pass\n    case {'k': v, **rest}:\n        pass\n    case P(1, x=(2 | 3)):\n        pass\n    case None | True | -1 | 1 + 2j:\n        pass\n    case _:\n        pass\n", "match x:\n    case 1 | 2 as y if y:\n        pass\n    case [a, *_, b as c]:\n        pass\n    case {'k': v, **rest}:\n        pass\n    case P(1, x=2 | 3):\n        pass\n    case None | True | -1 | 1 + 2j:\n        pass\n    case _:\n        pass"},
	{"with (a, b):\n    pass\nwith a as b, c as (d, e):\n    pass\nwith (a, b) as c:\n    pass\n", "with a, b:\n    pass\nwith a as b, c as (d, e):\n    pass\nwith (a, b) as c:\n    pass"},
	// a hex literal past sys.get_int_max_str_digits(): ast.unparse raises
	{"x = 0x" + strings.Repeat("f", 3700) + "\n", "<raises>"},
}

func TestSmUnparseCases(t *testing.T) {
	py := smOraclePython()
	smuPythonOK(t, py)
	dir := t.TempDir()
	files := make([]string, len(smuCases))
	for i, c := range smuCases {
		files[i] = filepath.Join(dir, fmt.Sprintf("case%02d.py", i))
		if err := os.WriteFile(files[i], []byte(c.src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	docs := map[string]*smOracleDump{}
	var mu sync.Mutex
	smuOracleLines(t, py, files, true, func(line []byte) {
		d, err := smLoadOracle(line)
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		docs[filepath.Base(smuOracleFile(line))] = d
		mu.Unlock()
	})
	for i, c := range smuCases {
		d := docs[filepath.Base(files[i])]
		if d == nil || !d.OK {
			t.Errorf("case %d: oracle could not parse %q", i, c.src)
			continue
		}
		_, bad := smuCheckDump(fmt.Sprintf("case%02d", i), d)
		for _, m := range bad {
			t.Error(m.String())
		}
		got, ok := smUnparse(d.Tree)
		switch {
		case c.want == "<raises>":
			if ok {
				t.Errorf("case %d: want a failure, got %q", i, got)
			}
		case c.want != "" && (!ok || got != c.want):
			t.Errorf("case %d: golden mismatch\n  src  %q\n  want %q\n  got  %q", i, c.src, c.want, got)
		}
	}
}

// smuExotic: sources checked node by node against the oracle (no goldens): the
// corners of quoting, f-strings, docstrings, precedence and patterns.
var smuExotic = []string{
	// f-string quote selection (PEP 701), format specs, the repr fallback
	"f\"{'a'}\"\nf\"{'a'}{\"b\"}\"\nf'it\\'s \"x\" {y}'\nf'a\\n{b}\\t'\nf'{x}\\'\\'\\'\"\"\"'\nf'\\'\\'\\'\"\"\"{x}'\n",
	"f'{x:\\'}'\nf'{x:{\"a\"}}'\nf\"{f'{x}'}\"\nf\"{f'{f\"{x}\"}'}\"\nf'{x!r} {x!a} {x!s:>10}'\nf\"{x = }\"\nf'{x=:>10}'\nf'{x=!s:^5}'\n",
	"f'{ {1, 2} }'\nf'{\"\\n\".join(x)}'\nf'{x:\\n}'\nf'{x:{y}\\\\}'\nf''\nf'{{'\nf'}}{x}{{'\nf'{x:%H:%M}'\nf'{a!r:{b}{c}}'\n",
	"f'{x}' 'plain'\n'plain' f'{x}'\nf'''{x}\n'''\nf'''\"{x}\"'''\nf\"'{x}'\"\nf'\\x00{x}\\u2028'\nf'{\"\\\\\"}'\n",
	"f'{(lambda: 1)}'\nf'{(lambda: 1)()}'\nf'{x,}'\nf'{(yield)}'\nf'{a if b else c}'\nf'{(x := 1)}'\nf'{not x}'\nf'{*a,}'\nf'{a or b}'\n",
	"x = f'{y:{\"\\\"\"}}'\nx = f'''{y!r:'\"}'''\nx = f'{y}\\\\'\nx = f'\\\\{y}'\n",
	// docstrings
	"def a():\n    'ends with \"'\ndef b():\n    'has \"\"\" and ends with \"'\ndef c():\n    '''has \\''' and \"\"\"'''\ndef d():\n    ''\ndef e():\n    '\\x0c\\r\\t\\\\ tail\\\\'\n",
	"class A:\n    u'udoc'\nclass B:\n    b'not a doc'\nclass C:\n    f'not a doc'\nclass D:\n    1\n    'not a doc'\ndef f():\n    'doc'\n    'second'\n",
	"'''module\n  doc with \"quotes\" and 'single' '''\nimport x\n",
	"\"\"\"\\ud800 \\udc80 surrogates\"\"\"\nx = '\\ud800'\ny = f'{x}\\udfff'\nz = '\\ud83d\\ude00'\n",
	// strings and bytes
	"'\\N{EM DASH}'\n'\\x00'\n'\\u200b'\n'\\u00ad'\n'\\u3000'\n'\\x85'\n'\\U0001F600'\n'\\U0001FAE9'\n'\\U0001CC00'\n'\\U000E0100'\n'\\u0378'\n",
	"r'\\d'\n'a' 'b'\nb'\\xff' b'\\x00'\nb\"'\"\nb'\"'\nb'\\'\"'\n'''multi\nline'''\n'\\'\"'\n\"\\\"'\"\nrb'\\x'\n",
	// numbers
	"0b1010\n0o17\n1_000_000\n1e100\n1.0e-10\n.5\n5.\n1e22\n123456789.123456789\n1e400\n1e400j\n0j\n1_0j\n2.5e-3j\n0.1+0.2\n1e-7\n9007199254740993.0\n4.35e-310\n",
	"0 .real\n0x10 .real\n1. .real\n1.5.real\n1j.real\n(-1).real\n's'.join\nTrue.real\nNone.__class__\n....__class__\n",
	// precedence corners
	"x = *a, *b\nfor x in *a, *b:\n    pass\nf(a for a in b)\nf((a for a in b), c)\ndel (a, b), [c]\n(a, b) = c\n[a, b] = c\nx = y = z = 1\na.b = c[d] = e\nx += 1, 2\n",
	"def f():\n    return *a, b\n    yield *a, b\n    x = yield\n    await (yield)\n    (yield).x\n    (await x).y\n    await x ** 2\n    (await x) ** 2\n    -(await x)\n",
	"lambda: a if b else c\n(lambda: a) if b else c\nx = a if b else lambda: c\nnot (a and b)\n-(a + b)\n(a + b).c\n(a if b else c)[0]\n(a := b)[0]\nf(*(a or b))\n{**a, **(b or c)}\n{1: lambda: 2}\n",
	"[x for x in (a if b else c)]\n[x for x in a if (b if c else d)]\n[y := f(x) for x in a]\n[x for x in (yield)]\n[x async for x in y]\n[await x for x in y]\n[x for x in a for y in b if c]\n((a, b) for a, b in c)\n",
	"a < b == c != d <= e >= f is g is not h in i not in j\n(a < b) == c\na | b ^ c & d << e >> f + g - h * i @ j / k // l % m ** n\n(a | b) ^ c\n((a ^ b) & c) << d\n~(a | b)\n-a ** -b\n(-a) ** (-b)\na ** b ** c\n(a ** b) ** c\n",
	"a or b or c\n(a or b) or c\na or (b or c)\na and (b and c)\n(a and b) and c\nnot a or not b\nnot (not a)\na and not b and c\n(a, *b) and c\n",
	"x[a:b, c]\nx[:, None]\nx[...]\nx[1:2:3]\nx[::]\nx[:]\nx[a:=1]\nx[(a := 1)]\nx[*a, b]\nx[lambda: 1]\nx[a if b else c]\nx[(yield)]\nx[()]\nx[(),]\nx[((),)]\n",
	"@(lambda f: f)\n@a.b[c]\n@(x := y)\n@a if b else c\ndef f(): pass\nclass A(): pass\nclass B(metaclass=M): pass\nclass C(*a, **k): pass\n",
	"def f(*, a): pass\ndef g(a, /): pass\ndef h(a=1, /, b=2): pass\ndef i(**k): pass\ndef j(*a: int): pass\ndef k(*args: *Ts): pass\ndef l(a, b=1, /, c=2, *d, e, f=3, **g): pass\ndef m(a: 'x' = 1, *, b: int = (yield)): pass\n",
	"lambda a, /: a\nlambda a=1, /, b=2: 0\nlambda *, a: a\nlambda *a: a\nlambda **k: k\nlambda a=(yield): a\nlambda: (lambda: 1)\n",
	// statements
	"import a.b.c\nfrom .a import (b, c)\nfrom __future__ import annotations\nfrom ... import x\nfrom .... a import b\ndef f():\n    nonlocal x\n    global y, z\nassert (x, y)\nraise E(x) from None\nx: list[int] = []\nx.y: int = 1\nx[0]: int\n(x): int\n",
	"try:\n    pass\nexcept (A, B) as e:\n    pass\nexcept A:\n    pass\nfinally:\n    pass\nwith a as b.c, d as e[0]:\n    pass\nwhile 1:\n    pass\nelse:\n    pass\nfor x in y:\n    pass\nelse:\n    pass\n",
	"if a:\n    pass\nelse:\n    if b:\n        pass\n    else:\n        if c:\n            pass\nif a:\n    pass\nelse:\n    if b:\n        pass\n    x = 1\nif x:\n    def f(): pass\n    class C: pass\n",
	"async def f():\n    async with a as b:\n        pass\n    async for x in y:\n        pass\n    else:\n        pass\n    return [x async for x in y]\n\nclass A:\n    @property\n    def f(self): pass\n",
	"try:\n    pass\nexcept* (A, B):\n    pass\nexcept* C as e:\n    try:\n        pass\n    except D:\n        pass\n",
	"type A = int\ntype B[T] = list[T]\ntype C[T: (int, str), *Ts, **P] = Callable[P, tuple[T, *Ts]]\ndef f[T: int, U](x: T) -> U: pass\nclass K[T](Base[T]): pass\n",
	// match
	"match x:\n    case a.b:\n        pass\n    case -1:\n        pass\n    case 1 - 2j:\n        pass\n    case 'a' 'b':\n        pass\n    case (a, b):\n        pass\n    case ():\n        pass\n    case [*rest]:\n        pass\n    case {**rest}:\n        pass\n",
	"match x:\n    case {1: _, 'a': [b]}:\n        pass\n    case C(a=1):\n        pass\n    case C():\n        pass\n    case (1 | 2) as x:\n        pass\n    case [1 | 2 as x]:\n        pass\n    case C(1 | 2, k=(3 as y)):\n        pass\n    case (x):\n        pass\n    case _ if x:\n        pass\n    case a.b.c():\n        pass\n    case [*_]:\n        pass\n    case b'x' | None | False:\n        pass\n",
	"match a, b:\n    case 1, 2:\n        pass\nmatch (a := b):\n    case {'k': (1 | 2) as v, **kw}:\n        pass\nmatch -x:\n    case _:\n        pass\n",
	// empty / degenerate modules
	"",
	"'only a docstring'\n",
	"pass\n",
	"x = 1  # type: int\ndef f(a):  # type: (int) -> None\n    pass\n",
}

func TestSmUnparseExotic(t *testing.T) {
	py := smOraclePython()
	smuPythonOK(t, py)
	dir := t.TempDir()
	srcs := append([]string{}, smuExotic...)
	// sys.get_int_max_str_digits() boundary: 10**4300-1 has 4300 digits (ok), 10**4300 has 4301 (raises)
	ten := new(big.Int).Exp(big.NewInt(10), big.NewInt(4300), nil)
	below := new(big.Int).Sub(ten, big.NewInt(1))
	srcs = append(srcs, "x = 0x"+below.Text(16)+"\ny = 0x"+ten.Text(16)+"\nz = f'{0x"+ten.Text(16)+"}'\n")
	files := make([]string, len(srcs))
	for i, s := range srcs {
		files[i] = filepath.Join(dir, fmt.Sprintf("exotic%02d.py", i))
		if err := os.WriteFile(files[i], []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	seen := map[string]bool{}
	smuOracleLines(t, py, files, true, func(line []byte) {
		file := filepath.Base(smuOracleFile(line))
		d, err := smLoadOracle(line)
		mu.Lock()
		defer mu.Unlock()
		seen[file] = true
		if err != nil {
			t.Errorf("%s: %v", file, err)
			return
		}
		if !d.OK {
			t.Errorf("%s: the oracle cannot parse it: %s", file, d.Error)
			return
		}
		_, bad := smuCheckDump(file, d)
		for _, m := range bad {
			t.Error(m.String())
		}
	})
	if len(seen) != len(files) {
		t.Errorf("oracle answered %d of %d files", len(seen), len(files))
	}
}

// TestSmUnparseHarness: the comparison does report a wrong text.
func TestSmUnparseHarness(t *testing.T) {
	py := smOraclePython()
	smuPythonOK(t, py)
	f := filepath.Join(t.TempDir(), "h.py")
	if err := os.WriteFile(f, []byte("a + b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var d *smOracleDump
	smuOracleLines(t, py, []string{f}, true, func(line []byte) { d, _ = smLoadOracle(line) })
	if d == nil || !d.OK {
		t.Fatal("oracle failed")
	}
	if n, bad := smuCheckDump("h", d); n != 5 || len(bad) != 0 { // Module, Expr, BinOp, Name, Name
		t.Fatalf("checked %d, bad %v", n, bad)
	}
	smWalk(d.Tree, func(n *smNode) {
		if n.Kind == "Name" && n.str("id") == "b" {
			n.field("id").Val = "c"
		}
	})
	if _, bad := smuCheckDump("h", d); len(bad) != 4 { // Module, Expr, BinOp, Name b
		t.Fatalf("mutated tree: %d mismatches, want 4", len(bad))
	}
}

// TestSmUnparseNonPrintableTable checks the embedded str.isprintable table
// against the oracle interpreter's own (they agree when it is CPython 3.12).
func TestSmUnparseNonPrintableTable(t *testing.T) {
	py := smOraclePython()
	smuPythonOK(t, py)
	out, err := exec.Command(py, "-I", smuScript(t), "--nonprintable").Output()
	if err != nil {
		t.Skipf("oracle: %v", err)
	}
	want := strings.Fields(string(out))
	got := strings.Fields(smuNonPrintableTable)
	if strings.Join(want, " ") != strings.Join(got, " ") {
		ver, _ := exec.Command(py, "-I", "-c", "import sys;print(sys.version)").Output()
		t.Errorf("smuNonPrintableTable differs from str.isprintable of %s (%d vs %d ranges)", strings.TrimSpace(string(ver)), len(got), len(want))
	}
}

// TestSmUnparseLiterals: repr goldens (CPython 3.12), no interpreter needed.
func TestSmUnparseLiterals(t *testing.T) {
	strs := []struct{ in, want string }{
		{"", "''"},
		{"it's", `"it's"`},
		{`it's "x"`, `'it\'s "x"'`},
		{"\x00\x1f\x7f\u0080 ­", `'\x00\x1f\x7f\x80\xa0\xad'`},
		{"\u00e9\u2028\u200b\ufeff\U0001F600\U000E0001", `'é\u2028\u200b\ufeff😀\U000e0001'`},
		{"\xed\xa0\x80", `'\ud800'`}, // a lone surrogate (surrogatepass bytes)
		{"\U000F0000\u0378\u4dbf", `'\U000f0000\u0378䶿'`},
		{"a\\b", `'a\\b'`},
	}
	for _, c := range strs {
		if got := smuReprStr(c.in); got != c.want {
			t.Errorf("repr(%q) = %s, want %s", c.in, got, c.want)
		}
	}
	floats := []struct {
		f    float64
		want string
	}{
		{0, "0.0"}, {1, "1.0"}, {0.1, "0.1"}, {1e16, "1e+16"}, {1e15, "1000000000000000.0"},
		{1e-4, "0.0001"}, {1e-5, "1e-05"}, {5e-324, "5e-324"}, {1.7976931348623157e308, "1.7976931348623157e+308"},
	}
	for _, c := range floats {
		if got := smuReprFloat(c.f); got != c.want {
			t.Errorf("repr(%v) = %s, want %s", c.f, got, c.want)
		}
	}
	imags := []struct {
		f    float64
		want string
	}{{1, "1j"}, {0, "0j"}, {1e16, "1e+16j"}, {2.5, "2.5j"}, {100, "100j"}, {1e-05, "1e-05j"}}
	for _, c := range imags {
		if got := smuReprImag(c.f); got != c.want {
			t.Errorf("repr(%vj) = %s, want %s", c.f, got, c.want)
		}
	}
	if got := smuReprBytes([]byte("a'\"\\\t\n\r\x00\x7f\xff")); got != `b'a\'"\\\t\n\r\x00\x7f\xff'` {
		t.Errorf("repr(bytes) = %s", got)
	}
	if got := smuReprBytes([]byte("it's")); got != `b"it's"` {
		t.Errorf("repr(bytes) = %s", got)
	}
}

// ---- speed -----------------------------------------------------------------------

// TestSmUnparseSpeed unparses a 20k-line module (bodies of the biggest stdlib
// files stitched together) and its expressions, and logs the time.
func TestSmUnparseSpeed(t *testing.T) {
	py := smOraclePython()
	smuPythonOK(t, py)
	out, err := exec.Command(py, "-I", "-c", "import os;print(os.path.dirname(os.__file__))").Output()
	if err != nil {
		t.Skip(err)
	}
	lib := strings.TrimSpace(string(out))
	var files []string
	for _, f := range []string{"_pydecimal.py", "typing.py", "argparse.py", "inspect.py", "subprocess.py", "tarfile.py", "pathlib.py", "dataclasses.py", "enum.py", "ast.py"} {
		files = append(files, filepath.Join(lib, f))
	}
	var mu sync.Mutex
	var trees []*smNode
	smuOracleLines(t, py, files, false, func(line []byte) {
		if d, err := smLoadOracle(line); err == nil && d.OK {
			mu.Lock()
			trees = append(trees, d.Tree)
			mu.Unlock()
		}
	})
	mod := &smNode{Kind: "Module", F: []smField{{Name: "body", IsList: true}, {Name: "type_ignores", IsList: true}}}
	for _, tr := range trees {
		mod.F[0].List = append(mod.F[0].List, tr.list("body")...)
	}
	start := time.Now()
	src, ok := smUnparse(mod)
	el := time.Since(start)
	if !ok {
		t.Fatal("module unparse failed")
	}
	lines := strings.Count(src, "\n") + 1
	var exprs []*smNode
	smWalk(mod, func(n *smNode) {
		switch n.Kind {
		case "Call", "Attribute", "Subscript", "BinOp", "Name", "Constant":
			exprs = append(exprs, n)
		}
	})
	start = time.Now()
	for _, e := range exprs {
		smUnparse(e)
	}
	per := time.Since(start) / time.Duration(max(len(exprs), 1))
	t.Logf("module: %d output lines in %v; %d expressions: %v each", lines, el.Round(time.Microsecond), len(exprs), per)
	if lines < 20000 {
		t.Logf("note: only %d lines", lines)
	}
	if el > time.Second {
		t.Errorf("module unparse took %v", el)
	}
}
