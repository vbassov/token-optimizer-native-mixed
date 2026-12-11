//go:build windows

package maint

// mt_gitctx_windows.go: `tokopt git-context [--json]` (cli.py "git-context";
// audit.py git_context): modified files from git, test companions, files
// co-changed in the last 50 commits and the relative import chain.

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/analytics"
	cmdmisc "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/commands/misc"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/keepwarm"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/ledger"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// mtGitExe is where CreateProcess finds "git" (git.exe; no PATHEXT): "" when
// it finds none (FileNotFoundError). A git.exe in the current or a system
// directory comes first there: those spellings hand off.
func mtGitExe() string {
	isFile := func(p string) bool {
		st, err := os.Stat(p)
		return err == nil && !st.IsDir()
	}
	if isFile("git.exe") {
		pyx.PtQFail("git.exe in the current directory")
	}
	if win := os.Getenv("SystemRoot"); win != "" {
		for _, d := range []string{filepath.Join(win, "System32"), filepath.Join(win, "System"), win} {
			if isFile(filepath.Join(d, "git.exe")) {
				pyx.PtQFail("git.exe in a system directory")
			}
		}
	}
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		d = strings.Trim(d, `"`)
		if d == "" {
			continue
		}
		if p := filepath.Join(d, "git.exe"); filepath.IsAbs(p) && isFile(p) {
			return p
		}
	}
	return ""
}

// mtRunGit is _run_git(*cmd): stripped stdout on exit 0, "" on a non-zero
// exit, a missing git or the 10 s timeout.
func mtRunGit(exe string, args ...string) string {
	if exe == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, args...)
	DmHideWindow(cmd)
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		return ""
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) || errors.Is(err, fs.ErrNotExist) {
			return "" // a non-zero exit, or FileNotFoundError
		}
		// subprocess.run raises (PermissionError, OSError): only
		// FileNotFoundError and TimeoutExpired are caught.
		ledger.McFail("cannot start " + exe + ": " + err.Error())
	}
	return pyx.StripSpace(analytics.SsDmnUniversalNewlines(keepwarm.MtDecodeReplace(stdout.Bytes())))
}

type mtCoChange struct {
	file  string
	times int64
}

func RunGitContext(args []string) int {
	asJSON := settings.ContainsStr(args, "--json")
	return cmdmisc.McRun(func(e *platform.Env, out *strings.Builder) int {
		line := func(s string) { out.WriteString(s + "\n") }
		git := mtGitExe()
		diff := mtRunGit(git, "diff", "--name-only")
		staged := mtRunGit(git, "diff", "--name-only", "--cached")
		status := mtRunGit(git, "status", "--porcelain")

		modified := map[string]bool{}
		for _, l := range pyx.SplitLines(diff) {
			modified[l] = true
		}
		for _, l := range pyx.SplitLines(staged) {
			modified[l] = true
		}
		for _, l := range pyx.SplitLines(status) {
			if strings.HasPrefix(l, "??") {
				r := []rune(l)
				rest := ""
				if len(r) > 3 {
					rest = string(r[3:])
				}
				modified[pyx.StripSpace(rest)] = true
			}
		}
		if len(modified) == 0 {
			if asJSON {
				line(quality.JsonDumpsIndent(pyx.JsonObj{{K: "modified", V: []any{}}, {K: "test_companions", V: []any{}},
					{K: "co_changed", V: []any{}}, {K: "import_chain", V: []any{}}}, true))
			} else {
				line("\n  GIT CONTEXT: No modified files detected.")
				line("  Run this after making changes to get context suggestions.\n")
			}
			return 0
		}
		sorted := make([]string, 0, len(modified))
		for f := range modified {
			sorted = append(sorted, f)
		}
		sort.Strings(sorted)

		// 2. test companions
		type companion struct{ source, test string }
		var companions []companion
		for _, f := range sorted {
			name := MtPathName(f)
			stem, ext := MtStem(name), mtSuffix(name)
			parent := MtPathParent(f)
			low := MtLower(stem)
			if strings.Contains(low, "test") || strings.Contains(low, "spec") {
				continue
			}
			for _, c := range []string{
				"test_" + stem + ext,
				stem + "_test" + ext,
				"tests/test_" + stem + ext,
				"tests/" + stem + "_test" + ext,
				parent + "/test_" + stem + ext,
				parent + "/" + stem + "_test" + ext,
				parent + "/tests/test_" + stem + ext,
				stem + ".test" + ext,
				stem + ".spec" + ext,
				"__tests__/" + stem + ext,
				parent + "/__tests__/" + stem + ext,
				parent + "/" + stem + ".test" + ext,
				parent + "/" + stem + ".spec" + ext,
			} {
				if mtExists(c) && !modified[c] {
					companions = append(companions, companion{f, c})
					break
				}
			}
		}

		// 3. co-change: dict insertion order follows the commits and their
		// file lists (the set order of `modified` does not change it).
		counts := map[string]int64{}
		var order []string
		if log := mtRunGit(git, "log", "--oneline", "--name-only", "-50", "--pretty=format:"); log != "" {
			for _, commit := range strings.Split(log, "\n\n") {
				var files []string
				for _, cf := range pyx.SplitLines(commit) {
					if s := pyx.StripSpace(cf); s != "" {
						files = append(files, s)
					}
				}
				for _, mf := range sorted {
					if !settings.ContainsStr(files, mf) {
						continue
					}
					for _, cf := range files {
						if cf != mf && !modified[cf] {
							if _, seen := counts[cf]; !seen {
								order = append(order, cf)
							}
							counts[cf]++
						}
					}
				}
			}
		}
		top := make([]mtCoChange, len(order))
		for i, f := range order {
			top[i] = mtCoChange{f, counts[f]}
		}
		sort.SliceStable(top, func(i, j int) bool { return top[i].times > top[j].times })
		if len(top) > 10 {
			top = top[:10]
		}

		// 4. import chain
		type chain struct {
			source  string
			imports []string
		}
		var chains []chain
		for _, f := range sorted {
			if !mtExists(f) {
				continue
			}
			ext := mtSuffix(MtPathName(f))
			if !settings.ContainsStr([]string{".py", ".js", ".ts", ".jsx", ".tsx"}, ext) {
				continue
			}
			raw, err := os.ReadFile(cmdmisc.MtPathStr(f))
			if err != nil {
				continue
			}
			content := analytics.SsDmnUniversalNewlines(mtDecodeIgnore(raw))
			if r := []rune(content); len(r) > 5000 {
				content = string(r[:5000])
			}
			var imports []string
			for _, l := range pyx.SplitLines(content) {
				l = pyx.StripSpace(l)
				if ext == ".py" {
					switch {
					case strings.HasPrefix(l, "from ") && strings.Contains(l, " import "):
						mod := pyx.StripSpace(strings.Split(strings.Split(l, "from ")[1], " import")[0])
						if strings.HasPrefix(mod, ".") {
							rel := strings.TrimLeft(mod, ".")
							cand := mtJoin(MtPathParent(f), strings.ReplaceAll(rel, ".", "/")) + ".py"
							if mtExists(cand) && !modified[cand] {
								imports = append(imports, cand)
							}
						}
					case strings.HasPrefix(l, "import "):
						mod := strings.Split(strings.Split(l, "import ")[1], " as")[0]
						mod = pyx.StripSpace(strings.Split(mod, ",")[0])
						if strings.Contains(mod, ".") {
							cand := strings.ReplaceAll(mod, ".", "/") + ".py"
							if mtExists(cand) && !modified[cand] {
								imports = append(imports, cand)
							}
						}
					}
					continue
				}
				if !strings.Contains(l, "from ") || !(strings.Contains(l, "import ") || strings.Contains(l, "require(")) {
					continue
				}
				for _, q := range []string{`"`, `'`} {
					if !strings.Contains(l, q) {
						continue
					}
					imp := strings.Split(l, q)[1]
					if strings.HasPrefix(imp, ".") {
						base := MtPathParent(f)
						for _, tryExt := range []string{"", ".ts", ".tsx", ".js", ".jsx"} {
							cand := mtJoin(base, imp) + tryExt
							if mtExists(cand) && !modified[cand] {
								imports = append(imports, cand)
								break
							}
						}
					}
					break
				}
			}
			if len(imports) > 0 {
				chains = append(chains, chain{f, imports[:min(5, len(imports))]})
			}
		}

		if asJSON {
			tc := []any{}
			for _, c := range companions {
				tc = append(tc, pyx.JsonObj{{K: "source", V: c.source}, {K: "test", V: c.test}})
			}
			cc := []any{}
			for _, c := range top {
				cc = append(cc, pyx.JsonObj{{K: "file", V: c.file}, {K: "times", V: c.times}})
			}
			ic := []any{}
			for _, c := range chains {
				ic = append(ic, pyx.JsonObj{{K: "source", V: c.source}, {K: "imports", V: MtStrList(c.imports)}})
			}
			line(quality.JsonDumpsIndent(pyx.JsonObj{{K: "modified", V: MtStrList(sorted)}, {K: "test_companions", V: tc},
				{K: "co_changed", V: cc}, {K: "import_chain", V: ic}}, true))
			return 0
		}

		line("\n  GIT CONTEXT SUGGESTIONS")
		line("  " + strings.Repeat("=", 40))
		line("  Modified files (" + MtItoa(int64(len(modified))) + "):")
		for _, f := range sorted {
			line("    " + f)
		}
		if len(companions) > 0 {
			line("\n  Test companions (add to context):")
			for _, c := range companions {
				line("    " + c.test + "  (tests " + c.source + ")")
			}
		}
		if len(top) > 0 {
			line("\n  Frequently co-changed (consider adding):")
			for _, c := range top {
				line("    " + c.file + "  (" + MtItoa(c.times) + "x in last 50 commits)")
			}
		}
		total := len(companions) + len(top)
		if len(chains) > 0 {
			line("\n  Import chain (dependencies):")
			for _, c := range chains {
				line("    " + c.source + " imports:")
				for _, imp := range c.imports {
					line("      " + imp)
				}
				total += len(c.imports)
			}
		}
		if total > 0 {
			line("\n  Total: " + MtItoa(int64(total)) + " suggested files to add to context")
		} else {
			line("\n  No additional context suggestions. Modified files are self-contained.")
		}
		line("")
		return 0
	})
}
