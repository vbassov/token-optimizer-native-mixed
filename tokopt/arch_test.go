package main

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// layers is the allowed import direction, lowest first: a package may import
// only packages listed before it (and the root package main, last, imports
// what it needs). Keep CLAUDE.md's package table in this order. A new package
// goes where its imports put it.
var layers = []string{
	// L0 kernel
	"pyx", "platform",
	// L1 leaves
	"redact", "codesum",
	// L2 data
	"transcript", "store", "prices",
	// L3 scoring and dashboard core
	"quality", "dbcore",
	// L4 features
	"settings", "checkpoint", "codemap", "keepwarm", "ledger",
	// L5 collect and the dashboard build
	"collect", "dashui", "analytics",
	// L6 hooks
	"hooks/posttool", "hooks/preread", "hooks/misc", "hooks/prompt", "hooks/sessionstart",
	// L6 commands
	"commands/misc", "commands/desktop", "commands/advice", "commands/maint", "commands/report", "commands/fleet",
	// L7 dashboard command and daemon
	"dashboard",
	// L8 the root package: front door and CLI
	".",
}

// testOnly packages are imported by _test.go files only. They import only
// testOnlyMay (pyx), so every package's tests but pyx's can use them.
var (
	testOnly    = []string{"internal/testkit"}
	testOnlyMay = []string{"internal/pyx"}
)

type archPkg struct {
	ImportPath string
	Imports    []string
	Deps       []string
}

func archPackages(t *testing.T) (module string, pkgs []archPkg) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go tool")
	}
	// -pgo=off: with default.pgo, go list names main's dependencies
	// "pkg [module]" (a PGO build variant); the graph itself is the same.
	out, err := exec.Command("go", "list", "-pgo=off", "-json=ImportPath,Imports,Deps", "./...").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(out)))
	for dec.More() {
		var p archPkg
		if err := dec.Decode(&p); err != nil {
			t.Fatal(err)
		}
		pkgs = append(pkgs, p)
	}
	mod, err := exec.Command("go", "list", "-m").Output()
	if err != nil {
		t.Fatalf("go list -m: %v", err)
	}
	return strings.TrimSpace(string(mod)), pkgs
}

// TestImportDirection fails on an import that goes up the layer order, names
// the forbidden edge, and fails on a package the order does not know.
func TestImportDirection(t *testing.T) {
	module, pkgs := archPackages(t)
	rank := map[string]int{}
	for i, l := range layers {
		if l == "." {
			rank[module] = i
		} else {
			rank[module+"/internal/"+l] = i
		}
	}
	short := func(p string) string {
		if p == module {
			return "tokopt (root)"
		}
		return strings.TrimPrefix(p, module+"/")
	}
	isTestOnly := func(p string) bool {
		for _, s := range testOnly {
			if p == module+"/"+s {
				return true
			}
		}
		return false
	}
	for _, p := range pkgs {
		if !strings.HasPrefix(p.ImportPath, module) || strings.HasPrefix(p.ImportPath, module+"/pricerefresh") {
			continue
		}
		own, known := rank[p.ImportPath]
		if isTestOnly(p.ImportPath) {
		next:
			for _, imp := range p.Imports {
				if !strings.HasPrefix(imp, module) {
					continue
				}
				for _, m := range testOnlyMay {
					if imp == module+"/"+m {
						continue next
					}
				}
				t.Errorf("forbidden import: %s imports %s (a test-only package imports only %v)", short(p.ImportPath), short(imp), testOnlyMay)
			}
			continue
		}
		if !known {
			t.Errorf("%s is not in the layer order: add it to layers in arch_test.go and to CLAUDE.md's package table", short(p.ImportPath))
			continue
		}
		for _, imp := range p.Imports {
			if !strings.HasPrefix(imp, module) {
				continue
			}
			if isTestOnly(imp) {
				t.Errorf("forbidden import: %s imports %s (test-only: import it from _test.go files)", short(p.ImportPath), short(imp))
				continue
			}
			r, ok := rank[imp]
			if !ok {
				continue // reported as unknown above
			}
			if r >= own {
				t.Errorf("forbidden import: %s imports %s; %s is not below %s in the layer order (arch_test.go)",
					short(p.ImportPath), short(imp), short(imp), short(p.ImportPath))
			}
		}
	}
}

// TestBinaryLinksEveryPackage: each package registers or assigns something in
// an init (dashboard units, collect and SessionStart steps), which runs only
// when the binary links it. The root package must depend on all of them.
func TestBinaryLinksEveryPackage(t *testing.T) {
	module, pkgs := archPackages(t)
	var root *archPkg
	for i := range pkgs {
		if pkgs[i].ImportPath == module {
			root = &pkgs[i]
		}
	}
	if root == nil {
		t.Fatal("root package not listed")
	}
	deps := map[string]bool{}
	for _, d := range root.Deps {
		deps[d] = true
	}
	for _, l := range layers {
		if l == "." {
			continue
		}
		if p := module + "/internal/" + l; !deps[p] {
			t.Errorf("the binary does not link %s: its init functions would never run", l)
		}
	}
	for _, s := range testOnly {
		if deps[module+"/"+s] {
			t.Errorf("the binary links %s, which is for tests only", s)
		}
	}
}
