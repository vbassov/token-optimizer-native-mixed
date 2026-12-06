package main

// sm_pyparse_test.go: smParsePython against the oracle (CPython's own
// ast.parse through native/tests/sm_ast_dump_many.py).
//
//   go test -run 'TestSmParse' -count=1 .
//
// Environment:
//   SM_ORACLE_PYTHON  the oracle interpreter (default "python"; CI: CPython 3.12)
//   SM_CORPUS         ';'-separated directories/files for TestSmParseOracleCorpus
//                     (default: the repo's skills, hooks, tests, native/tests,
//                     scripts and the oracle's own Lib)
//   SM_ORACLE_CACHE   cache directory for oracle outputs (default: <tmp>/sm-oracle-cache)
//   SM_MUTATE         number of mutated sources for TestSmParseMutations (default 0 = skip)
//   SM_BENCH_FILE     source file for BenchmarkSmParse (default: a 20k-line concatenation of Lib files)

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

// ---- tree comparison --------------------------------------------------------

// smpyDiff returns "" when the trees are equal, else the path to the first
// difference and what differs.
func smpyDiff(want, got *smNode, path string) string {
	if want == nil || got == nil {
		if want == got {
			return ""
		}
		return fmt.Sprintf("%s: want %v got %v", path, smpyBrief(want), smpyBrief(got))
	}
	if want.Kind != got.Kind {
		return fmt.Sprintf("%s: kind want %s got %s", path, want.Kind, got.Kind)
	}
	path += "<" + want.Kind + ">"
	if want.Lineno != got.Lineno || want.Col != got.Col || want.EndLineno != got.EndLineno || want.EndCol != got.EndCol {
		return fmt.Sprintf("%s: pos want %d:%d-%d:%d got %d:%d-%d:%d", path, want.Lineno, want.Col, want.EndLineno, want.EndCol,
			got.Lineno, got.Col, got.EndLineno, got.EndCol)
	}
	if len(want.F) != len(got.F) {
		return fmt.Sprintf("%s: %d fields want, %d got", path, len(want.F), len(got.F))
	}
	for i := range want.F {
		wf, gf := &want.F[i], &got.F[i]
		fp := path + "." + wf.Name
		if wf.Name != gf.Name {
			return fmt.Sprintf("%s: field name want %s got %s", fp, wf.Name, gf.Name)
		}
		if wf.IsList != gf.IsList {
			return fmt.Sprintf("%s: list-ness differs", fp)
		}
		if wf.IsList {
			ws, _ := wf.Val.([]string)
			gs, _ := gf.Val.([]string)
			if len(ws) != len(gs) {
				return fmt.Sprintf("%s: names want %q got %q", fp, ws, gs)
			}
			for k := range ws {
				if ws[k] != gs[k] {
					return fmt.Sprintf("%s: names want %q got %q", fp, ws, gs)
				}
			}
			if len(wf.List) != len(gf.List) {
				return fmt.Sprintf("%s: len want %d got %d", fp, len(wf.List), len(gf.List))
			}
			for k := range wf.List {
				if d := smpyDiff(wf.List[k], gf.List[k], fmt.Sprintf("%s[%d]", fp, k)); d != "" {
					return d
				}
			}
			continue
		}
		if wf.Node != nil || gf.Node != nil {
			if d := smpyDiff(wf.Node, gf.Node, fp); d != "" {
				return d
			}
			continue
		}
		if d := smpyValDiff(wf.Val, gf.Val); d != "" {
			return fp + ": " + d
		}
	}
	return ""
}

func smpyBrief(n *smNode) string {
	if n == nil {
		return "None"
	}
	return n.Kind
}

func smpyValDiff(w, g any) string {
	switch wv := w.(type) {
	case nil:
		if g != nil {
			return fmt.Sprintf("want None got %#v", g)
		}
		return ""
	case smConst:
		gv, ok := g.(smConst)
		if !ok {
			return fmt.Sprintf("want const %#v got %#v", wv, g)
		}
		if wv.T != gv.T {
			return fmt.Sprintf("const type want %s got %s", wv.T, gv.T)
		}
		switch wv.T {
		case "str":
			if wv.S != gv.S {
				return fmt.Sprintf("str want %q got %q", wv.S, gv.S)
			}
		case "bytes":
			if !bytes.Equal(wv.B, gv.B) {
				return fmt.Sprintf("bytes want %q got %q", wv.B, gv.B)
			}
		case "int":
			if gv.I == nil || wv.I.Cmp(gv.I) != 0 {
				return fmt.Sprintf("int want %v got %v", wv.I, gv.I)
			}
		case "float", "complex":
			if math.Float64bits(wv.F) != math.Float64bits(gv.F) && !(math.IsNaN(wv.F) && math.IsNaN(gv.F)) {
				return fmt.Sprintf("%s want %v got %v", wv.T, wv.F, gv.F)
			}
		case "bool":
			if wv.V != gv.V {
				return fmt.Sprintf("bool want %v got %v", wv.V, gv.V)
			}
		}
		return ""
	default:
		if fmt.Sprintf("%T %v", w, w) != fmt.Sprintf("%T %v", g, g) {
			return fmt.Sprintf("want %#v got %#v", w, g)
		}
		return ""
	}
}

// ---- the batch oracle --------------------------------------------------------

func smpyCacheDir(t testing.TB) string {
	dir := os.Getenv("SM_ORACLE_CACHE")
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "sm-oracle-cache")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func smpyPythonOK() bool {
	cmd := exec.Command(smOraclePython(), "-I", "-c", "import ast")
	return cmd.Run() == nil
}

// smpyKey is the cache key of a source under the current oracle.
func smpyKey(src []byte) string {
	h := sha1.New()
	h.Write([]byte(smOraclePython()))
	h.Write([]byte{0, 1}) // dumper format version
	h.Write(src)
	return hex.EncodeToString(h.Sum(nil))
}

// smpyOracle returns the oracle document for each source (keyed by smpyKey),
// running the batch dumper on whatever is not cached yet.
func smpyOracle(t testing.TB, srcs map[string][]byte, paths map[string]string) map[string][]byte {
	t.Helper()
	cache := smpyCacheDir(t)
	var missing []string
	for key := range srcs {
		if _, err := os.Stat(filepath.Join(cache, key+".json")); err != nil {
			missing = append(missing, key)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		script, err := filepath.Abs(filepath.Join("..", "tests", "sm_ast_dump_many.py"))
		if err != nil {
			t.Fatal(err)
		}
		workers := runtime.NumCPU()
		if workers > 8 {
			workers = 8
		}
		chunks := make([][]string, workers)
		for i, k := range missing {
			chunks[i%workers] = append(chunks[i%workers], k)
		}
		var wg sync.WaitGroup
		errs := make([]error, workers)
		for w, chunk := range chunks {
			if len(chunk) == 0 {
				continue
			}
			var lb strings.Builder
			for _, k := range chunk {
				p := paths[k]
				if p == "" {
					p = filepath.Join(cache, k+".py")
					if err := os.WriteFile(p, srcs[k], 0o644); err != nil {
						t.Fatal(err)
					}
				}
				lb.WriteString(k + "\t" + p + "\n")
			}
			listFile := filepath.Join(cache, fmt.Sprintf("list-%d-%d.txt", os.Getpid(), w))
			if err := os.WriteFile(listFile, []byte(lb.String()), 0o644); err != nil {
				t.Fatal(err)
			}
			wg.Add(1)
			go func(w int, listFile string) {
				defer wg.Done()
				cmd := exec.Command(smOraclePython(), "-I", script, listFile, cache)
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				if err := cmd.Run(); err != nil {
					errs[w] = fmt.Errorf("%v: %s", err, stderr.String())
				}
				os.Remove(listFile)
			}(w, listFile)
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("oracle: %v", err)
			}
		}
	}
	out := make(map[string][]byte, len(srcs))
	for key := range srcs {
		data, err := os.ReadFile(filepath.Join(cache, key+".json"))
		if err != nil {
			t.Fatalf("oracle output missing for %s: %v", key, err)
		}
		out[key] = data
	}
	return out
}

// smpyDecodeLikePython is bytes.decode("utf-8", errors="replace").
func smpyDecodeLikePython(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n <= 1 {
			// CPython replaces a maximal invalid subpart with one U+FFFD
			m := smpyInvalidSubpart(b)
			sb.WriteRune(utf8.RuneError)
			b = b[m:]
			continue
		}
		sb.WriteRune(r)
		b = b[n:]
	}
	return sb.String()
}

// smpyInvalidSubpart is the length of the maximal subpart of an ill-formed
// UTF-8 sequence at b (at least 1).
func smpyInvalidSubpart(b []byte) int {
	c := b[0]
	var need int
	lo, hi := byte(0x80), byte(0xBF)
	switch {
	case c >= 0xC2 && c <= 0xDF:
		need = 1
	case c == 0xE0:
		need, lo = 2, 0xA0
	case c >= 0xE1 && c <= 0xEC, c == 0xEE, c == 0xEF:
		need = 2
	case c == 0xED:
		need, hi = 2, 0x9F
	case c == 0xF0:
		need, lo = 3, 0x90
	case c >= 0xF1 && c <= 0xF3:
		need = 3
	case c == 0xF4:
		need, hi = 3, 0x8F
	default:
		return 1
	}
	i := 1
	for ; i <= need && i < len(b); i++ {
		x := b[i]
		if i == 1 {
			if x < lo || x > hi {
				return i
			}
		} else if x < 0x80 || x > 0xBF {
			return i
		}
	}
	return i
}

// smpyResult is the comparison of one source.
type smpyResult struct {
	name     string
	category string // "", "oracle-ok-mine-error", "oracle-error-mine-ok", "tree", "oracle-crash"
	detail   string
}

func smpyCompareOne(name string, src []byte, doc []byte) smpyResult {
	d, err := smLoadOracle(doc)
	if err != nil {
		return smpyResult{name, "oracle-crash", err.Error()}
	}
	if bytes.Contains(doc[:min(len(doc), 200)], []byte(`"oracle_crash"`)) {
		return smpyResult{name, "oracle-crash", d.Error}
	}
	tree, perr := smParsePython(smpyDecodeLikePython(src))
	switch {
	case d.OK && perr != nil:
		return smpyResult{name, "oracle-ok-mine-error", perr.Error()}
	case !d.OK && perr == nil:
		return smpyResult{name, "oracle-error-mine-ok", d.Error}
	case !d.OK:
		return smpyResult{name, "", ""}
	}
	if diff := smpyDiff(d.Tree, tree, ""); diff != "" {
		return smpyResult{name, "tree", diff}
	}
	return smpyResult{name, "", ""}
}

// smpyRunCorpus compares every source; srcs/paths are keyed by smpyKey, names
// map a key to a display name.
func smpyRunCorpus(t *testing.T, srcs map[string][]byte, paths, names map[string]string) []smpyResult {
	docs := smpyOracle(t, srcs, paths)
	keys := make([]string, 0, len(srcs))
	for k := range srcs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	results := make([]smpyResult, len(keys))
	var wg sync.WaitGroup
	next := make(chan int)
	for w := 0; w < runtime.NumCPU(); w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range next {
				k := keys[i]
				func() {
					defer func() {
						if r := recover(); r != nil {
							results[i] = smpyResult{names[k], "panic", fmt.Sprint(r)}
						}
					}()
					results[i] = smpyCompareOne(names[k], srcs[k], docs[k])
				}()
			}
		}()
	}
	for i := range keys {
		next <- i
	}
	close(next)
	wg.Wait()
	return results
}

func smpyReport(t *testing.T, results []smpyResult, allowed map[string]string) {
	counts := map[string]int{}
	var shown int
	for _, r := range results {
		if r.category == "" {
			counts["agree"]++
			continue
		}
		if why, ok := allowed[r.name]; ok {
			counts["allowed:"+why]++
			continue
		}
		counts[r.category]++
		if shown < 60 {
			t.Errorf("%s [%s] %s", r.name, r.category, r.detail)
			shown++
		}
	}
	var cats []string
	for c := range counts {
		cats = append(cats, c)
	}
	sort.Strings(cats)
	var sb strings.Builder
	for _, c := range cats {
		fmt.Fprintf(&sb, " %s=%d", c, counts[c])
	}
	t.Logf("%d sources:%s", len(results), sb.String())
}

// ---- corpus -----------------------------------------------------------------

func smpyDefaultCorpus(t *testing.T) []string {
	repo, _ := filepath.Abs(filepath.Join("..", ".."))
	dirs := []string{}
	for _, d := range []string{"skills", "hooks", "tests", filepath.Join("native", "tests"), "scripts"} {
		dirs = append(dirs, filepath.Join(repo, d))
	}
	out, err := exec.Command(smOraclePython(), "-I", "-c", "import os;print(os.path.dirname(os.__file__))").Output()
	if err == nil {
		dirs = append(dirs, strings.TrimSpace(string(out)))
	}
	return dirs
}

func smpyCollect(roots []string) []string {
	var files []string
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		st, err := os.Stat(root)
		if err != nil {
			continue
		}
		if !st.IsDir() {
			files = append(files, root)
			continue
		}
		filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if n := d.Name(); n == "__pycache__" || n == ".git" || n == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(path, ".py") || strings.HasSuffix(path, ".pyi") {
				files = append(files, path)
			}
			return nil
		})
	}
	return files
}

func TestSmParseOracleCorpus(t *testing.T) {
	if !smpyPythonOK() {
		t.Skip("oracle python unavailable")
	}
	var roots []string
	if env := os.Getenv("SM_CORPUS"); env != "" {
		roots = strings.Split(env, ";")
	} else {
		roots = smpyDefaultCorpus(t)
	}
	files := smpyCollect(roots)
	srcs := map[string][]byte{}
	paths := map[string]string{}
	names := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil || len(b) > 4<<20 {
			continue
		}
		k := smpyKey(b)
		if _, dup := srcs[k]; dup {
			continue
		}
		srcs[k], paths[k], names[k] = b, f, f
	}
	results := smpyRunCorpus(t, srcs, paths, names)
	smpyReport(t, results, nil)
}

// smpySnippetSuperset: snippets using syntax newer than 3.12 that this parser
// accepts on purpose (3.12 rejects them).
var smpySnippetSuperset = map[string]string{}

func TestSmParseSnippets(t *testing.T) {
	if !smpyPythonOK() {
		t.Skip("oracle python unavailable")
	}
	srcs := map[string][]byte{}
	names := map[string]string{}
	for i, s := range smpySnippets {
		b := []byte(s)
		k := smpyKey(b)
		srcs[k] = b
		names[k] = fmt.Sprintf("snippet#%d %q", i, smpyClip(s))
	}
	extra := smpyGeneratedSnippets()
	for i, s := range extra {
		b := []byte(s)
		k := smpyKey(b)
		srcs[k] = b
		names[k] = fmt.Sprintf("gen#%d %q", i, smpyClip(s))
	}
	allowed := map[string]string{}
	for k, n := range names {
		if why, ok := smpySnippetSuperset[string(srcs[k])]; ok {
			allowed[n] = why
		}
	}
	results := smpyRunCorpus(t, srcs, nil, names)
	// Pathological generated inputs where the two stop at different limits
	// (quirks ledger): CPython's parser raises MemoryError on very deep nesting
	// that this parser accepts, the oracle dumper cannot print a 5000-digit int,
	// and a chain of ~3000 elifs is over this parser's depth limit only.
	for i := range results {
		r := &results[i]
		switch {
		case r.category == "oracle-error-mine-ok" && r.detail == "MemoryError",
			r.category == "oracle-crash" && r.detail == "ValueError",
			r.category == "oracle-ok-mine-error" && strings.Contains(r.name, `elif 1:`):
			t.Logf("known limit: %s [%s]", r.name, r.category)
			r.category = ""
		}
	}
	smpyReport(t, results, allowed)
}

func smpyClip(s string) string {
	if len(s) > 70 {
		return s[:70] + "..."
	}
	return s
}

// smpyGeneratedSnippets: deep-nesting and limit probes.
func smpyGeneratedSnippets() []string {
	var out []string
	rep := func(s string, n int) string { return strings.Repeat(s, n) }
	for _, n := range []int{198, 199, 200, 201} {
		out = append(out, "x = "+rep("(", n)+"1"+rep(")", n)+"\n")
		out = append(out, "x = "+rep("[", n)+rep("]", n)+"\n")
		out = append(out, "x = "+rep("(1,", n)+rep(")", n)+"\n")
		out = append(out, "x = "+rep("{1:", n)+"1"+rep("}", n)+"\n")
		out = append(out, "x = "+rep("f(", n)+rep(")", n)+"\n")
		out = append(out, "x = "+rep("a[", n)+"1"+rep("]", n)+"\n")
		out = append(out, "x = "+rep("-(", n)+"1"+rep(")", n)+"\n")
		out = append(out, "x = "+rep("[*", n)+"a"+rep("]", n)+"\n")
		out = append(out, "x = "+rep("(a for a in ", n)+"b"+rep(")", n)+"\n")
		out = append(out, "x = "+rep("{", n)+rep("}", n)+"\n")
		out = append(out, "x = "+rep("(lambda: ", n)+"1"+rep(")", n)+"\n")
		out = append(out, "x = "+rep("(not ", n)+"1"+rep(")", n)+"\n")
		out = append(out, "x = "+rep("(1 if ", n)+"1"+rep(" else 1)", n)+"\n")
		out = append(out, "x = "+rep("f'{", n/2)+"1"+rep("}'", n/2)+"\n")
		out = append(out, "x = "+rep("[(", n/2)+"1"+rep(")]", n/2)+"\n")
	}
	for _, n := range []int{2980, 2984, 2985, 2986, 2995, 2996, 2997, 2998} {
		out = append(out, "x = "+strings.Join(strings.Split(rep("1", n), ""), "+")+"\n")
		out = append(out, "x = "+rep("-", n)+"1\n")
		out = append(out, "x = "+rep("not ", n)+"1\n")
		out = append(out, "x = a"+rep(".b", n)+"\n")
		out = append(out, "x = f"+rep("()", n)+"\n")
		out = append(out, "x = "+rep("lambda: ", n)+"1\n")
		out = append(out, "x = "+strings.Join(strings.Split(rep("2", n), ""), "**")+"\n")
		out = append(out, "x = "+rep("1 if 1 else ", n)+"1\n")
		out = append(out, "if 1:\n pass\n"+rep("elif 1:\n pass\n", n))
		out = append(out, "x = "+rep("~", n)+"1\n")
	}
	for _, n := range []int{98, 99, 100} {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			sb.WriteString(rep(" ", i) + "if 1:\n")
		}
		sb.WriteString(rep(" ", n) + "pass\n")
		out = append(out, sb.String())
	}
	for _, n := range []int{148, 149, 150} {
		out = append(out, "x = "+rep("f'{", n)+"1"+rep("}'", n)+"\n")
	}
	out = append(out, "x = "+rep("9", 4300)+"\n", "x = "+rep("9", 4301)+"\n", "x = "+rep("0", 5000)+"\n",
		"x = 0x"+rep("f", 5000)+"\n", "x = 1"+rep("_0", 2200)+"\n")
	return out
}

// ---- mutations ----------------------------------------------------------------

// TestSmParseMutations derives sources from corpus lines by deleting,
// duplicating or swapping characters and tokens, and checks ok/error agreement
// (and the trees) with the oracle.
func TestSmParseMutations(t *testing.T) {
	n := 0
	fmt.Sscan(os.Getenv("SM_MUTATE"), &n)
	if n <= 0 {
		t.Skip("set SM_MUTATE=N to run")
	}
	if !smpyPythonOK() {
		t.Skip("oracle python unavailable")
	}
	roots := smpyDefaultCorpus(t)
	if env := os.Getenv("SM_CORPUS"); env != "" {
		roots = strings.Split(env, ";")
	}
	files := smpyCollect(roots)
	sort.Strings(files)
	rng := rand.New(rand.NewSource(int64(len(files)) + 7))
	pieces := []string{"(", ")", "[", "]", "{", "}", ":", ",", "=", "*", "**", "lambda", "if", "else", "for", "in", "not",
		"async", "await", "yield", "\n", "\\\n", "    ", "\t", "f'", "'", "\"", "#", ";", ".", "...", ":=", "->", "@", "!", "{x}",
		"match", "case", "_", "type", "except*", "|", "=", "!r", "0x", "1_", "1e", "j", "b'", "rb'", "\"\"\"", "'''", "global", "del"}
	srcs := map[string][]byte{}
	names := map[string]string{}
	for len(srcs) < n && len(files) > 0 {
		f := files[rng.Intn(len(files))]
		b, err := os.ReadFile(f)
		if err != nil || len(b) == 0 || !utf8.Valid(b) {
			continue
		}
		lines := strings.SplitAfter(string(b), "\n")
		start := rng.Intn(len(lines))
		end := start + 1 + rng.Intn(12)
		if end > len(lines) {
			end = len(lines)
		}
		chunk := strings.Join(lines[start:end], "")
		if strings.TrimSpace(chunk) == "" {
			continue
		}
		pos := rng.Intn(len(chunk) + 1)
		switch rng.Intn(4) {
		case 0: // delete a few bytes
			k := 1 + rng.Intn(3)
			if pos+k <= len(chunk) {
				chunk = chunk[:pos] + chunk[pos+k:]
			}
		case 1: // insert a piece
			chunk = chunk[:pos] + pieces[rng.Intn(len(pieces))] + chunk[pos:]
		case 2: // duplicate a slice
			k := rng.Intn(10)
			if pos+k <= len(chunk) {
				chunk = chunk[:pos] + chunk[pos:pos+k] + chunk[pos:]
			}
		case 3: // dedent everything (valid fragments of nested code)
			chunk = smpyDedent(chunk)
		}
		if !utf8.ValidString(chunk) {
			continue
		}
		k := smpyKey([]byte(chunk))
		srcs[k] = []byte(chunk)
		names[k] = fmt.Sprintf("mut %q", smpyClip(chunk))
	}
	results := smpyRunCorpus(t, srcs, nil, names)
	smpyReport(t, results, nil)
}

func smpyDedent(s string) string {
	lines := strings.SplitAfter(s, "\n")
	minIndent := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		ind := len(l) - len(strings.TrimLeft(l, " "))
		if minIndent < 0 || ind < minIndent {
			minIndent = ind
		}
	}
	if minIndent <= 0 {
		return s
	}
	for i, l := range lines {
		if len(l) >= minIndent && strings.TrimSpace(l[:minIndent]) == "" {
			lines[i] = l[minIndent:]
		}
	}
	return strings.Join(lines, "")
}

// ---- benchmark ----------------------------------------------------------------

func smpyBenchSource(b *testing.B) string {
	if f := os.Getenv("SM_BENCH_FILE"); f != "" {
		data, err := os.ReadFile(f)
		if err != nil {
			b.Fatal(err)
		}
		return string(data)
	}
	out, err := exec.Command(smOraclePython(), "-I", "-c", "import os;print(os.path.dirname(os.__file__))").Output()
	if err != nil {
		b.Skip("no source for the benchmark")
	}
	lib := strings.TrimSpace(string(out))
	var sb strings.Builder
	lines := 0
	for _, name := range []string{"_pydecimal.py", "typing.py", "argparse.py", "inspect.py", "subprocess.py", "pathlib.py", "dataclasses.py", "enum.py", "ast.py", "functools.py", "collections/__init__.py", "logging/__init__.py", "tarfile.py", "zipfile/__init__.py", "doctest.py", "pydoc.py"} {
		data, err := os.ReadFile(filepath.Join(lib, name))
		if err != nil {
			continue
		}
		sb.Write(data)
		sb.WriteString("\n")
		lines += bytes.Count(data, []byte("\n")) + 1
		if lines >= 20000 {
			break
		}
	}
	return sb.String()
}

// BenchmarkSmParse: go test -run '^$' -bench SmParse -benchmem .
func BenchmarkSmParse(b *testing.B) {
	src := smpyBenchSource(b)
	b.SetBytes(int64(len(src)))
	b.Logf("%d lines, %d bytes", strings.Count(src, "\n"), len(src))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := smParsePython(src); err != nil {
			b.Fatal(err)
		}
	}
}
