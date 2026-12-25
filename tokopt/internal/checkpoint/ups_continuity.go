package checkpoint

import (
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/dlclark/regexp2/v2"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	qualitypkg "github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
)

var upsRegexOnce sync.Once

var upsResumeIntentRe *regexp2.Regexp

// upsRomanceResumeRe is the Portuguese and Spanish cues.
var upsRomanceResumeRe *regexp2.Regexp

var upsSessionIDRe2 *regexp2.Regexp

// UpsOtherSessionSrc names an earlier session outright. "The last session
// token" is about a program, not about earlier work.
const UpsOtherSessionSrc = `(?:last|previous|prior|earlier) session(?![\s-]+(?:tokens?|cookies?|ids?|keys?|data|stor(?:e|age)|state|time|expir|logs?)\b)`

const upsUUIDSrc = `[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`

// UpsResumeRegexps compiles the resume-cue regexes once (a translation
// failure hands off).
func UpsResumeRegexps() (*regexp2.Regexp, *regexp2.Regexp, *regexp2.Regexp) {
	upsRegexOnce.Do(func() {
		upsResumeIntentRe, _ = pyx.ReCompile(
			`(?:continue\s+[\\/~.])|`+
				`\b(`+UpsOtherSessionSrc+`|last time|`+
				`where we left off|pick(?:ing)? up where|`+
				`continue (?:working|where|on|our|the|with|that|this|from)|`+
				`carry on (?:with|where)|what we (?:discussed|talked about|were (?:doing|working))|`+
				`resume (?:our|that|this|work|the (?:work|session|project|task|conversation|thread|discussion))|`+
				`recap (?:of )?(?:our|the|last)|`+
				`yesterday we|earlier we|we were working on)\b`, pyx.ReI)
		upsRomanceResumeRe, _ = pyx.ReCompile(
			`(?<!\w)(?:`+
				`[úu]ltima sess[ãa]o|sess[ãa]o anterior|da [úu]ltima vez|`+
				`onde paramos|onde parei|`+
				`continu(?:a|ar) (?:`+
				`(?:o|a|com(?: (?:o|a))?|de(?: (?:o|a))?|d[oa]) `+
				`(?:sess[ãa]o|conversa|tarefa|trabalho|projeto|discuss[ãa]o)|`+
				`de onde(?: (?:paramos|parei))?|daquilo|aquilo|`+
				`trabalhando (?:n[oa]s?|em|nisso|naquilo))|`+
				`retom(?:a|e|ar) (?:`+
				`(?:o|a) (?:sess[ãa]o|conversa|tarefa|trabalho|projeto|discuss[ãa]o)|`+
				`aquilo|de onde(?: (?:paramos|parei))?)|retomando|`+
				`o que est[áa]vamos fazendo|no que est[áa]vamos trabalhando|`+
				`ontem a gente|a gente estava (?:`+
				`trabalhando|fazendo|vendo|mexendo|no meio d[oa]|`+
				`n[oa] (?:sess[ãa]o|conversa|tarefa|trabalho|projeto|discuss[ãa]o))|`+
				`[úu]ltima sesi[óo]n|(?:sesi[óo]n|conversaci[óo]n) (?:anterior|pasada|previa)|la (?:[úu]ltima vez|vez pasada)|`+
				`d[óo]nde (?:l[oa] )?(?:nos )?(?:dejamos|dej[ée]|dejaste|quedamos|qued[ée]|[íi]bamos|est[áa]bamos)|`+
				`en (?:qu[ée]|lo que) (?:nos )?(?:quedamos|est[áa]bamos|[íi]bamos)|`+
				`(?:contin[úu]a|continuar|continuemos|sigue|sigamos|seguir|seguimos) (?:con|desde|donde|trabajando)|`+
				`retom(?:a|ar|emos|amos) (?:el|la|lo|los|las|con|desde|donde|es[eoa]|est[eoa]|nuestr[oa])|`+
				`qu[ée] est[áa]bamos (?:haciendo|viendo|trabajando)|lo que (?:discutimos|hablamos|est[áa]bamos)|`+
				`ayer (?:est[áa]bamos|dejamos|hicimos|hablamos|trabajamos|empezamos|vimos|quedamos)`+
				`)(?!\w)`, pyx.ReI)
		upsSessionIDRe2, _ = pyx.ReCompile(
			`\bsession(?:[\s_-]*id)?[\s:#]+(`+upsUUIDSrc+`|[0-9a-f]{8,40})\b|\b(`+upsUUIDSrc+`)\b`, pyx.ReI)
	})
	if upsResumeIntentRe == nil || upsRomanceResumeRe == nil || upsSessionIDRe2 == nil {
		pyx.Fail("resume-cue regex this port cannot translate")
	}
	return upsResumeIntentRe, upsRomanceResumeRe, upsSessionIDRe2
}

// UpsNormPath is _norm(p): forward slashes, no trailing slash, casefolded on Windows.
func UpsNormPath(p string) string {
	s := strings.TrimRight(strings.ReplaceAll(p, `\`, "/"), "/")
	return upsCasefold(s)
}

// UpsCwdRoots is _cwd_roots(cwd).
func UpsCwdRoots(cwd string) []string {
	if cwd == "" {
		return nil
	}
	set := map[string]bool{}
	var out []string
	add := func(s string) {
		if s != "" && !set[s] {
			set[s] = true
			out = append(out, s)
		}
	}
	if abs, err := filepath.Abs(cwd); err == nil {
		resolved := abs
		if r, err := filepath.EvalSymlinks(abs); err == nil {
			resolved = r
		}
		add(UpsNormPath(resolved))
	}
	add(UpsNormPath(cwd))
	return out
}

// UpsSidecarPaths is the modified_files paths then the recent_reads of a sidecar.
func UpsSidecarPaths(sidecar pyx.Dict, strictList bool) []string {
	var paths []string
	if mod, isList := pyx.DictGetOr(sidecar, "modified_files", nil).([]any); isList {
		for _, item := range mod {
			var p any = item
			if o, isObj := item.(pyx.Dict); isObj {
				p = pyx.DictGetOr(o, "path", nil)
			}
			if pyx.PtQTruthy(p) {
				paths = append(paths, pyx.UpsScalarText(p))
			}
		}
	}
	if reads, isList := pyx.DictGetOr(sidecar, "recent_reads", nil).([]any); isList {
		for _, p := range reads {
			if pyx.PtQTruthy(p) {
				paths = append(paths, pyx.UpsScalarText(p))
			}
		}
	}
	return paths
}

// UpsInProject reports whether a checkpoint belongs to the project at cwd. Its
// recorded launch directory decides: the same one belongs, and one inside the
// other does when the session touched a file under cwd. A checkpoint without
// that record belongs where its edits are, or its reads when it edited nothing:
// reading a file of another project is not work on it. The home folder and
// what is above it hold every project, so there only the launch directory counts.
func UpsInProject(sidecar pyx.Dict, cwd string) bool {
	if cwd == "" || sidecar == nil {
		return false
	}
	roots := UpsCwdRoots(cwd)
	paths := UpsSidecarPaths(sidecar, false)
	if own, _ := pyx.DictGetOr(sidecar, "project_cwd", nil).(string); own != "" {
		nested := false
		for _, o := range UpsCwdRoots(own) {
			for _, r := range roots {
				if o == r {
					return true
				}
				nested = nested || strings.HasPrefix(o, r+"/") || strings.HasPrefix(r, o+"/")
			}
		}
		if !nested {
			return false
		}
	} else if edited, _ := pyx.DictGetOr(sidecar, "modified_files", nil).([]any); len(edited) > 0 {
		paths = UpsSidecarPaths(pyx.Dict{{K: "modified_files", V: edited}}, false)
	}
	if home, ok := platform.UserHome(); ok {
		for _, r := range roots {
			if strings.HasPrefix(UpsNormPath(home)+"/", r+"/") {
				return false
			}
		}
	}
	for _, p := range paths {
		np := UpsNormPath(p)
		for _, r := range roots {
			if np == r || strings.HasPrefix(np, r+"/") {
				return true
			}
		}
	}
	return false
}

// UpsDescriptor is _checkpoint_descriptor(path).
func UpsDescriptor(e *platform.Env, path string) string {
	sc := qualitypkg.ReadCheckpointSidecarSlim(e, path)
	paths := UpsSidecarPaths(sc, true)
	home, ok := platform.UserHome()
	if !ok {
		pyx.Fail("home dir this port cannot resolve")
	}
	generic := UpsSet("Users", "home", ".claude", "projects", "src", "tests", "test", "scripts", "memory",
		"assets", "skills", "commands", "docs", "node_modules", "dist", "lib", qualitypkg.PtQPathName(home))
	if e.Cwd == "" {
		pyx.Fail("current directory unknown")
	}
	generic[strings.TrimLeft(settings.UpsEncodeProjectDir(settings.SsStructUnvirtualize(e.Cwd)), "-")] = true
	proj := ""
	if len(paths) > 0 {
		counts := map[string]int{}
		var order []string
		for _, p := range paths {
			for _, seg := range upsWinParts(p) {
				if seg != "" && !generic[seg] && seg != `\` && seg != "/" && !strings.HasPrefix(seg, "-") && !strings.HasPrefix(seg, ".") {
					if _, seen := counts[seg]; !seen {
						order = append(order, seg)
					}
					counts[seg]++
				}
			}
		}
		for _, k := range order {
			if proj == "" || counts[k] > counts[proj] || (counts[k] == counts[proj] && pyx.RuneLen(k) > pyx.RuneLen(proj)) {
				proj = k
			}
		}
	}
	branch, topic := "", ""
	if sc != nil {
		if g, isObj := pyx.DictGetOr(sc, "git", nil).(pyx.Dict); isObj {
			branch = pyx.StripSpace(pyx.UpsScalarText(pyx.DictGetOr(g, "branch", nil)))
		} else if pyx.PtQTruthy(pyx.DictGetOr(sc, "git", nil)) {
			pyx.Fail("git that is not a dict")
		}
		topic = pyx.StripSpace(pyx.UpsScalarText(pyx.DictGetOr(sc, "topic", nil)))
	}
	var bits []string
	seen := map[string]bool{}
	for _, b := range []string{proj, func() string {
		if branch != "" {
			return "branch " + branch
		}
		return ""
	}(), topic} {
		if b != "" && !seen[b] {
			seen[b] = true
			bits = append(bits, b)
		}
	}
	return strings.Join(bits, " · ")
}

// upsWinParts is PureWindowsPath(p).parts for plain paths: the drive+root
// anchor first (as pathlib prints it), then the components.
func upsWinParts(p string) []string {
	// PureWindowsPath only splits on the two separators, so non-ASCII
	// components pass through unchanged; invalid UTF-8 is Python's.
	if !utf8.ValidString(p) {
		pyx.Fail("path that is not valid UTF-8 in a descriptor")
	}
	s := strings.ReplaceAll(p, "/", `\`)
	var parts []string
	rest := s
	switch {
	case len(s) >= 2 && s[1] == ':':
		drive := s[:2]
		rest = s[2:]
		if strings.HasPrefix(rest, `\`) {
			parts = append(parts, drive+`\`)
			rest = strings.TrimLeft(rest, `\`)
		} else {
			parts = append(parts, drive)
		}
	case strings.HasPrefix(s, `\\`):
		pyx.Fail("UNC path in a descriptor")
	case strings.HasPrefix(s, `\`):
		parts = append(parts, `\`)
		rest = strings.TrimLeft(s, `\`)
	}
	for _, c := range strings.Split(rest, `\`) {
		if c != "" && c != "." {
			parts = append(parts, c)
		}
	}
	return parts
}
