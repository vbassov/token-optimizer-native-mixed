package posttool

// pt_cmdfilters.go: command_filters, the user's command-filters.toml
// (TOKEN_OPTIMIZER_COMMAND_FILTERS, or the user / plugin-data config dir):
// [filters.add] maps more read-only commands to a compressor, [filters.exclude]
// keeps commands raw. A missing or malformed file means no filters.

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

type ptFilterAdd struct{ command, handler string }

type ptFilterSet struct {
	adds     []ptFilterAdd
	excludes []string
}

var ptUserFilters = sync.OnceValue(ptLoadFilters)

func ptSet(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

var (
	ptFilterHandlers = ptSet("git_status git_log git_diff pytest jest npm_install ls lint logs tree progress list build " +
		"sqlite3 disk_stats docker_output json csv stack_trace k8s cloud_cli search_results git_log_basic find find_raw")
	ptUnsafeInterpreters = "bash sh zsh dash ksh fish csh tcsh python python3 python2 ruby perl node deno bun " +
		"lua tcl awk sed eval exec source . osascript php gawk mawk nawk rscript"
	ptUnsafePrefixes = "sudo su doas pkexec gksudo"
	ptUnsafeWrites   = "rm mv cp chmod chown chgrp mkdir rmdir ln dd mkfs fdisk mount umount kill killall pkill " +
		"shutdown reboot halt poweroff"
	ptLaunchers = "timeout nice ionice nohup stdbuf time chrt taskset watch xargs parallel command exec builtin " +
		"setsid unbuffer strace ltrace nsenter chroot flock busybox script runuser systemd-run at batch ssh wsl cmd " +
		"powershell pwsh start sh.exe"
	ptKnownWriters = "tee truncate shred touch unlink install rsync patch sponge scp rename del erase rd move copy ren"

	ptNeverCompress = ptSet(ptUnsafeInterpreters + " " + ptUnsafePrefixes + " " + ptUnsafeWrites + " " + ptLaunchers + " " + ptKnownWriters)

	ptGitWrites = ptSet("commit push pull merge rebase reset checkout switch stash tag cherry-pick revert am apply " +
		"add rm mv restore bisect clean fetch clone init remote submodule worktree branch config gc prune reflog notes " +
		"replace filter-branch update-ref symbolic-ref repack write-tree commit-tree update-index read-tree hash-object")
	ptGitReads = ptSet("status log diff show ls-files ls-tree blame annotate grep rev-parse rev-list describe " +
		"shortlog show-ref cat-file count-objects var version whatchanged")
	ptFindDestructive = ptSet("-delete -exec -execdir -ok -okdir -fprint -fprint0 -fls -fprintf")
	ptShellStruct     = ptSet("if then else elif fi for while until do done case esac select coproc ! { } ( )")
	ptPipeSeparators  = ptSet("| || & && ; ;; ;& ;;& |& ( ) { }")

	ptVersionedInterpreterRe = pyx.LazyRe(`^(?:python\d+(?:\.\d+)*[a-z]*|pypy\d*(?:\.\d+)*(?:[-.][a-z0-9.]+)?|py)$`)
)

const ptFilterPunct = "|&;<>(){}"

var ptGlobNames = sync.OnceValue(func() map[string]bool {
	base := []string{"py", "pypy", "pypy2", "pypy3"}
	for n := range ptNeverCompress {
		base = append(base, n)
	}
	for _, p := range []string{"python", "pypy"} {
		for _, major := range []int{2, 3} {
			for minor := range 20 {
				for _, abi := range []string{"", "t", "m", "d", "td"} {
					base = append(base, fmt.Sprintf("%s%d.%d%s", p, major, minor, abi))
				}
			}
		}
	}
	out := map[string]bool{}
	for _, n := range base {
		for _, ext := range []string{"", ".exe", ".com", ".bat", ".cmd"} {
			out[n+ext] = true
		}
	}
	return out
})

func ptGlobCanMatch(token string, names map[string]bool) bool {
	if !strings.ContainsAny(token, "*?[") {
		return false
	}
	for n := range names {
		if ptGlobMatch(n, token) {
			return true
		}
	}
	return false
}

// ptBaseName is ntpath.basename of the token with / separators, lower-cased.
func ptBaseName(token string) string {
	s := strings.ReplaceAll(token, `\`, "/")
	if len(s) >= 2 && s[1] == ':' {
		s = s[2:]
	}
	return pyx.Lower(s[strings.LastIndexByte(s, '/')+1:])
}

func ptNormCmd(token string) string {
	name := ptBaseName(token)
	for _, ext := range []string{".exe", ".com", ".bat", ".cmd"} {
		if strings.HasSuffix(name, ext) {
			return name[:len(name)-len(ext)]
		}
	}
	return name
}

// ptEffectiveCmdToken is _effective_cmd_token: the command word behind any
// `env` wrappers; false when there is none or an option is not understood.
func ptEffectiveCmdToken(tokens []string) (string, bool) {
	i := 0
	for i < len(tokens) && ptNormCmd(tokens[i]) == "env" {
		i++
		for i < len(tokens) {
			tok := tokens[i]
			if strings.Contains(tok, "=") && !strings.HasPrefix(tok, "-") {
				i++
				continue
			}
			if ptIn(tok, "-i", "--ignore-environment", "-", "-v", "--debug") {
				i++
				continue
			}
			if ptIn(tok, "-u", "--unset", "-C", "--chdir") {
				i += 2
				continue
			}
			if tok == "--" {
				i++
				break
			}
			if strings.HasPrefix(tok, "-") {
				return "", false
			}
			break
		}
	}
	if i >= len(tokens) {
		return "", false
	}
	return tokens[i], true
}

// ptAfterGit is what follows the first `git` word; ok=false without one.
func ptAfterGit(tokens []string) ([]string, bool) {
	for i, t := range tokens {
		if ptNormCmd(t) == "git" {
			return tokens[i+1:], true
		}
	}
	return nil, false
}

func ptGitSubTokens(tokens []string) []string {
	rest, _ := ptAfterGit(tokens)
	j := 0
	for j < len(rest) && strings.HasPrefix(rest[j], "-") {
		if ptIn(rest[j], "-C", "-c", "--git-dir", "--work-tree", "--namespace") {
			j += 2
		} else {
			j++
		}
	}
	if j > len(rest) {
		return nil
	}
	return rest[j:]
}

func ptGitHasConfigOptions(tokens []string) bool {
	rest, ok := ptAfterGit(tokens)
	if !ok {
		return false
	}
	j := 0
	for j < len(rest) && strings.HasPrefix(rest[j], "-") {
		switch rest[j] {
		case "-C":
			j += 2
		case "--no-pager", "--no-optional-locks":
			j++
		default:
			return true
		}
	}
	return false
}

func ptGitWritesOutput(sub []string) bool {
	for i, t := range sub {
		if i > 0 && (t == "--output" || strings.HasPrefix(t, "--output=")) {
			return true
		}
	}
	return false
}

func ptSegmentDestructive(tokens []string) bool {
	for len(tokens) > 0 && strings.Contains(tokens[0], "=") && !strings.HasPrefix(tokens[0], "-") {
		tokens = tokens[1:]
	}
	if len(tokens) == 0 {
		return false
	}
	if ptNormCmd(tokens[0]) != "env" {
		var kept []string
		for _, t := range tokens {
			if t != "--" {
				kept = append(kept, t)
			}
		}
		tokens = kept
	}
	if len(tokens) == 0 {
		return false
	}
	word, ok := ptEffectiveCmdToken(tokens)
	if !ok {
		return true
	}
	cmd := ptNormCmd(word)
	if ptNeverCompress[cmd] || ptVersionedInterpreterRe().MatchString(cmd) || ptShellStruct[tokens[0]] {
		return true
	}
	switch cmd {
	case "git":
		if ptGitHasConfigOptions(tokens) {
			return true
		}
		sub := ptGitSubTokens(tokens)
		if len(sub) == 0 {
			return true
		}
		name := pyx.Lower(sub[0])
		return ptGitWrites[name] || ptGitWritesOutput(sub) || !ptGitReads[name]
	case "find":
		for _, t := range tokens {
			if ptFindDestructive[t] {
				return true
			}
		}
	}
	return false
}

func ptTokensDestructive(tokens []string) bool {
	var seg []string
	for _, t := range tokens {
		if t != "" && strings.Trim(t, ptFilterPunct) == "" {
			if !ptPipeSeparators[t] || ptSegmentDestructive(seg) {
				return true
			}
			seg = nil
			continue
		}
		seg = append(seg, t)
	}
	return ptSegmentDestructive(seg)
}

// ptIsDestructive is is_destructive_command.
func ptIsDestructive(command string) bool {
	if strings.ContainsAny(command, "\n\r`") || strings.Contains(command, "$(") || strings.Contains(command, "<(") {
		return true
	}
	tokens, err := pyx.PtShlexLex(command, ptFilterPunct, false)
	if err != nil {
		return true
	}
	return ptTokensDestructive(pyx.SplitSpace(command)) || ptTokensDestructive(tokens)
}

// ptSafeAdd is _is_safe_add.
func ptSafeAdd(command, handler string) bool {
	stripped := pyx.StripSpace(command)
	if stripped == "" || !ptFilterHandlers[handler] || strings.ContainsAny(command, ";|&`$(){}><\n\r\x00") ||
		strings.Trim(stripped, "*") == "" {
		return false
	}
	tokens := pyx.SplitSpace(stripped)
	word, ok := ptEffectiveCmdToken(tokens)
	if !ok {
		return false
	}
	cmd := ptNormCmd(word)
	raw := ptBaseName(word)
	if cmd != "" && strings.Trim(cmd, "*") == "" {
		return false
	}
	if raw != "" && (ptGlobCanMatch(raw, ptGlobNames()) || ptGlobCanMatch(raw, ptShellStruct)) {
		return false
	}
	if ptShellStruct[cmd] || ptGlobCanMatch(cmd, ptShellStruct) || ptNeverCompress[cmd] ||
		ptVersionedInterpreterRe().MatchString(cmd) || ptGlobCanMatch(cmd, ptGlobNames()) {
		return false
	}
	if cmd == "git" {
		if ptGitHasConfigOptions(tokens) {
			return false
		}
		if sub := ptGitSubTokens(tokens); len(sub) > 0 {
			name := pyx.Lower(sub[0])
			if ptGitWrites[name] || ptGitWritesOutput(sub) || ptGlobCanMatch(name, ptGitWrites) {
				return false
			}
		}
	}
	return true
}

func ptFiltersPath() string {
	if p := os.Getenv("TOKEN_OPTIMIZER_COMMAND_FILTERS"); p != "" {
		return p
	}
	var candidates []string
	if home, ok := platform.ClaudeHome(); ok {
		candidates = append(candidates, filepath.Join(home, "token-optimizer", "command-filters.toml"))
	}
	if pd, ok := platform.PtPluginDataDir(); ok && pd != "" {
		candidates = append(candidates, filepath.Join(pd, "config", "command-filters.toml"))
	}
	for _, p := range candidates {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func ptLoadFilters() ptFilterSet {
	var set ptFilterSet
	path := ptFiltersPath()
	if path == "" {
		return set
	}
	st, err := os.Stat(path)
	if err != nil {
		return set
	}
	warn := func(msg string) { fmt.Fprintf(os.Stderr, "[Command Filters] %s: %s\n", msg, path) }
	if !st.Mode().IsRegular() {
		warn("not a regular file; ignoring")
		return set
	}
	f, err := os.Open(path)
	if err != nil {
		warn("unreadable; ignoring")
		return set
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		warn("unreadable; ignoring")
		return set
	}
	doc, err := pyx.PtTomlLoad(data)
	if err != nil {
		warn("malformed TOML; ignoring")
		return set
	}
	fv, _ := pyx.JsonObjGet(doc, "filters")
	filters, ok := fv.(pyx.JsonObj)
	if !ok {
		return set
	}
	av, _ := pyx.JsonObjGet(filters, "add")
	if adds, ok := av.(pyx.JsonObj); ok {
		for _, kv := range adds {
			spec, ok := kv.V.(pyx.JsonObj)
			if !ok {
				warn("add entry '" + kv.K + "' is not a table; skipping")
				continue
			}
			cv, _ := pyx.JsonObjGet(spec, "command")
			hv, _ := pyx.JsonObjGet(spec, "handler")
			command, ok1 := cv.(string)
			handler, ok2 := hv.(string)
			if !ok1 || !ok2 {
				warn("add entry '" + kv.K + "' missing command/handler; skipping")
				continue
			}
			if !ptSafeAdd(command, handler) {
				warn("add entry '" + kv.K + "' failed safety gate; skipping")
				continue
			}
			set.adds = append(set.adds, ptFilterAdd{pyx.StripSpace(command), handler})
		}
	}
	ev, _ := pyx.JsonObjGet(filters, "exclude")
	if exclude, ok := ev.(pyx.JsonObj); ok {
		cv, _ := pyx.JsonObjGet(exclude, "commands")
		list, _ := cv.([]any)
		for _, item := range list {
			if s, ok := item.(string); ok && pyx.StripSpace(s) != "" {
				set.excludes = append(set.excludes, pyx.StripSpace(s))
			} else {
				warn("exclude entry is not a string; skipping")
			}
		}
	}
	return set
}

// excluded: (hit, sure).
func (f ptFilterSet) excluded(command string) (bool, bool) {
	for _, p := range f.excludes {
		hit, ok := PtFnmatch(command, p)
		if !ok {
			return false, false
		}
		if hit {
			return true, true
		}
	}
	return false, true
}

// add is the handler of the first add entry matching command ("" = none).
func (f ptFilterSet) add(command string) (string, bool) {
	if len(f.adds) == 0 || ptIsDestructive(command) {
		return "", true
	}
	for _, a := range f.adds {
		if a.command == command {
			return a.handler, true
		}
		hit, ok := PtFnmatch(command, a.command)
		if !ok {
			return "", false
		}
		if hit {
			return a.handler, true
		}
	}
	return "", true
}
