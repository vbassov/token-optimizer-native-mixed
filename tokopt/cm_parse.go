package main

// cm_parse.go: codemap_index.parse_file (FileFacts) for Python and JS/TS.

import (
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

var (
	cmJSCallRe     *regexp2.Regexp
	cmJSCallReOnce sync.Once
)

// smJSCallRe is _JS_CALL_RE.
func smJSCallRe() *regexp2.Regexp {
	cmJSCallReOnce.Do(func() {
		cmJSCallRe = pyx.MustPy(`(?<![\w$.])(?:new\s+)?([A-Za-z_$][\w$]*)\s*\(|\.([A-Za-z_$][\w$]*)\s*\(`, 0)
	})
	return cmJSCallRe
}

const (
	cmMaxDefsPerFile = 2000
	cmMaxRefsPerFile = 4000
)

type cmDef struct {
	name, qual, kind string
	line, end        int
	sig              string
}

type cmImport struct {
	module string
	target string
	hasTgt bool
}

type cmRef struct {
	line   int
	caller string
	callee string
}

// cmFacts is FileFacts.
type cmFacts struct {
	defs    []cmDef
	imports []cmImport
	refs    []cmRef
	lines   int
	parseOK bool
}

// cmPyImportTargets is _py_import_targets.
func cmPyImportTargets(node *smNode, path, root string) []cmImport {
	roots := []string{filepath.Dir(path), root}
	for _, a := range cmParents(path) {
		if filepath.Base(a) == "src" {
			roots = append(roots, a)
		}
	}
	var out []cmImport
	add := func(module string, cands []string) {
		t, ok := cmFirstExisting(cands, root)
		out = append(out, cmImport{module: module, target: t, hasTgt: ok})
	}
	switch node.Kind {
	case "Import":
		for _, alias := range node.list("names") {
			var cands []string
			for _, r := range roots {
				cands = append(cands, cmModuleCandidates(alias.str("name"), r)...)
			}
			add(alias.str("name"), cands)
		}
	case "ImportFrom":
		mod := node.str("module")
		level := int(node.integer("level"))
		label := strings.Repeat(".", level) + mod
		var bases []string
		if level > 0 {
			base := filepath.Dir(path)
			for i := 0; i < max(0, level-1); i++ {
				base = filepath.Dir(base)
			}
			bases = []string{base}
		} else {
			bases = roots
		}
		var cands []string
		for _, b := range bases {
			if mod != "" {
				cands = append(cands, cmModuleCandidates(mod, b)...)
			}
			for _, alias := range node.list("names") {
				sub := alias.str("name")
				if mod != "" {
					sub = mod + "." + alias.str("name")
				}
				cands = append(cands, cmModuleCandidates(sub, b)...)
			}
		}
		if label == "" {
			label = "."
		}
		add(label, cands)
	}
	return out
}

func cmEndLine(n *smNode) int {
	if n.EndLineno != 0 {
		return n.EndLineno
	}
	return n.Lineno
}

// cmParsePython is _parse_python.
func cmParsePython(source, path, root string, f *cmFacts) {
	tree, err := smParsePython(source)
	if err != nil {
		f.parseOK = false
		return
	}
	var visit func(node *smNode, scope []string)
	calls := func(fn *smNode, caller string) {
		stack := smChildren(fn)
		for len(stack) > 0 {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if smIsDef(n) || n.Kind == "Lambda" {
				continue
			}
			if n.Kind == "Call" && len(f.refs) < cmMaxRefsPerFile {
				if name := smCallTarget(n.node("func")); name != "" {
					f.refs = append(f.refs, cmRef{n.Lineno, caller, name})
				}
			}
			stack = append(stack, smChildren(n)...)
		}
	}
	visit = func(node *smNode, scope []string) {
		for _, child := range smChildren(node) {
			switch {
			case child.Kind == "FunctionDef" || child.Kind == "AsyncFunctionDef":
				owner := ""
				if len(scope) > 0 && cmIsUpperFirst(scope[len(scope)-1]) {
					owner = scope[len(scope)-1]
				}
				sig := smSummarizeFunction(child, owner).signature
				kind := "function"
				if owner != "" {
					kind = "method"
				}
				name := child.str("name")
				qual := strings.Join(append(append([]string(nil), scope...), name), ".")
				if len(f.defs) < cmMaxDefsPerFile {
					f.defs = append(f.defs, cmDef{name, qual, kind, child.Lineno, cmEndLine(child), sig})
				}
				calls(child, qual)
				visit(child, append(append([]string(nil), scope...), name))
			case child.Kind == "ClassDef":
				sig := smSummarizeClass(child).signature
				name := child.str("name")
				qual := strings.Join(append(append([]string(nil), scope...), name), ".")
				if len(f.defs) < cmMaxDefsPerFile {
					f.defs = append(f.defs, cmDef{name, qual, "class", child.Lineno, cmEndLine(child), sig})
				}
				visit(child, append(append([]string(nil), scope...), name))
			case (child.Kind == "Import" || child.Kind == "ImportFrom") && len(scope) == 0:
				f.imports = append(f.imports, cmPyImportTargets(child, path, root)...)
			case (child.Kind == "Assign" || child.Kind == "AnnAssign") && len(scope) == 0:
				var targets []*smNode
				if child.Kind == "Assign" {
					targets = child.list("targets")
				} else {
					targets = []*smNode{child.node("target")}
				}
				for _, t := range targets {
					for _, name := range smFlattenTargets(t) {
						if name != "" && len(f.defs) < cmMaxDefsPerFile {
							f.defs = append(f.defs, cmDef{name, name, "variable", child.Lineno, cmEndLine(child), name})
						}
					}
				}
			}
		}
	}
	visit(tree, nil)
	for _, top := range tree.list("body") {
		if smIsDef(top) {
			continue
		}
		smWalk(top, func(n *smNode) {
			if n.Kind == "Call" && len(f.refs) < cmMaxRefsPerFile {
				if name := smCallTarget(n.node("func")); name != "" {
					f.refs = append(f.refs, cmRef{n.Lineno, "<module>", name})
				}
			}
		})
	}
}

// cmResolveJSSpec is _resolve_js_ts_spec(spec, base_dir).
func cmResolveJSSpec(spec, baseDir string) []string {
	target := filepath.Join(baseDir, filepath.FromSlash(spec))
	if suffix, ok := prrSuffix(target); ok && isJSSuffix(suffix) {
		return []string{target}
	}
	var cands []string
	for _, ext := range []string{".ts", ".tsx", ".js", ".jsx", ".mjs", ".cjs", ".mts", ".cts"} {
		cands = append(cands, cmWithSuffix(target, ext))
	}
	for _, idx := range []string{"index.ts", "index.js", "index.mjs", "index.cjs", "index.mts", "index.cts"} {
		cands = append(cands, filepath.Join(target, idx))
	}
	return cands
}

func isJSSuffix(s string) bool {
	switch s {
	case ".js", ".jsx", ".ts", ".tsx", ".mjs", ".cjs", ".mts", ".cts":
		return true
	}
	return false
}

var cmJSKeywords = map[string]bool{"if": true, "for": true, "while": true, "switch": true, "catch": true, "function": true,
	"return": true, "typeof": true, "await": true, "super": true, "import": true, "require": true, "with": true, "do": true,
	"else": true, "new": true, "delete": true, "void": true, "in": true, "of": true, "yield": true, "case": true, "throw": true,
	"constructor": true, "async": true}

// cmParseJS is _parse_js_ts.
func cmParseJS(source, path, root string, f *cmFacts) {
	st := smCollectJS(source)
	clean := pyx.SplitLines(smStripJS(source))
	type start struct {
		line int
		qual string
	}
	var starts []start
	for _, c := range st.classes {
		f.defs = append(f.defs, cmDef{c.name, c.name, "class", c.lineno, c.lineno, c.signature})
		starts = append(starts, start{c.lineno, c.name})
		for _, m := range c.methods {
			q := c.name + "." + m.name
			f.defs = append(f.defs, cmDef{m.name, q, "method", m.lineno, m.lineno, m.signature})
			starts = append(starts, start{m.lineno, q})
		}
	}
	for _, fn := range st.functions {
		f.defs = append(f.defs, cmDef{fn.name, fn.name, "function", fn.lineno, fn.lineno, fn.signature})
		starts = append(starts, start{fn.lineno, fn.name})
	}
	for _, s := range st.symbols {
		f.defs = append(f.defs, cmDef{s.name, s.name, s.kind, s.lineno, s.lineno, s.signature})
		if s.kind == "const" || s.kind == "let" || s.kind == "var" {
			starts = append(starts, start{s.lineno, s.name})
		}
	}
	if len(f.defs) > cmMaxDefsPerFile {
		f.defs = f.defs[:cmMaxDefsPerFile]
	}
	sort.SliceStable(starts, func(i, j int) bool {
		if starts[i].line != starts[j].line {
			return starts[i].line < starts[j].line
		}
		return starts[i].qual < starts[j].qual
	})
	ends := map[string]int{}
	for i, s := range starts {
		if i+1 < len(starts) {
			ends[s.qual] = starts[i+1].line - 1
		} else {
			ends[s.qual] = len(clean)
		}
	}
	for i, d := range f.defs {
		if d.kind == "class" || d.kind == "function" || d.kind == "method" {
			end, has := ends[d.qual]
			if !has {
				end = d.line
			}
			f.defs[i].end = max(d.line, end)
		}
	}
	re := smJS()
	seen := map[string]bool{}
	raw := pyx.SplitLines(source)
	for i := 0; i < len(raw) && i < len(clean); i++ {
		if pyx.ReMatch(re.imp, pyx.StripSpace(clean[i])) == nil {
			continue
		}
		for _, rx := range []*regexp2.Regexp{re.fromSpec, re.sideEffectSpec} {
			for _, m := range pyx.ReFindAll(rx, raw[i]) {
				spec, _ := smGroupN(m, 1)
				if seen[spec] {
					continue
				}
				seen[spec] = true
				imp := cmImport{module: spec}
				if strings.HasPrefix(spec, ".") {
					imp.target, imp.hasTgt = cmFirstExisting(cmResolveJSSpec(spec, filepath.Dir(path)), root)
				}
				f.imports = append(f.imports, imp)
			}
		}
	}
	keys := make([]int, len(starts))
	for i, s := range starts {
		keys[i] = s.line
	}
	callRe := smJSCallRe()
	for i, line := range clean {
		lineno := i + 1
		if !strings.Contains(line, "(") {
			continue
		}
		for _, m := range pyx.ReFindAll(callRe, line) {
			name, ok := smGroupN(m, 1)
			if !ok || name == "" {
				name, _ = smGroupN(m, 2)
			}
			if name == "" || cmJSKeywords[name] {
				continue
			}
			// bisect_right(keys, lineno) - 1
			idx := sort.SearchInts(keys, lineno+1) - 1
			caller := "<module>"
			if idx >= 0 {
				caller = starts[idx].qual
			}
			if idx >= 0 && starts[idx].line == lineno && lastDotPart(caller) == name {
				continue // the definition line itself
			}
			f.refs = append(f.refs, cmRef{lineno, caller, name})
			if len(f.refs) >= cmMaxRefsPerFile {
				return
			}
		}
	}
}

func lastDotPart(s string) string {
	if i := strings.LastIndex(s, "."); i >= 0 {
		return s[i+1:]
	}
	return s
}

// cmParseFile is parse_file(path, root, source).
func cmParseFile(path, root, source string) *cmFacts {
	f := &cmFacts{parseOK: true}
	f.lines = strings.Count(source, "\n")
	if source != "" && !strings.HasSuffix(source, "\n") {
		f.lines++
	}
	suffix, _ := prrSuffix(path)
	switch {
	case suffix == ".py":
		cmParsePython(source, path, root, f)
	case isJSSuffix(suffix):
		cmParseJS(source, path, root, f)
	default:
		f.parseOK = false
	}
	return f
}
