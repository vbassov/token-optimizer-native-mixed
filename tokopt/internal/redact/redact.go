package redact

// redact.go: credential_patterns.redact_credentials(text, command=...) for the
// built-in patterns (skills/token-optimizer/scripts/credential_patterns.py and
// credential_url_patterns.py), byte for byte.
//
// Same steps as Python, in the same order:
//  1. pre-existing "[CREDENTIAL REDACTED: ...]" placeholders are swapped for a
//     sentinel, each interior cleaned with every pattern (label substitution);
//  2. each CREDENTIAL_PATTERNS entry runs (keep-group aware), skipped when its
//     _PATTERN_ANCHORS are absent from the lowered text;
//  3. command=True: scrub_command_syntax;
//  4. _redact_assignments (generic NAME=value / NAME: value);
//  5. the placeholders are put back.
//
// Go-only shortcuts that cannot change the result: a pattern that opens with a
// case-sensitive literal is skipped when none of its literal openings occurs
// in the text (substitutions only remove text and insert placeholders whose
// labels hold none of those literals), the []rune copy is only made when
// a substitution actually runs, and the two patterns that scan to the line end
// from every start skip the starts already proven to fail (lineSearch).
//
// Each call has a time budget (rdBudgetFor): past it the call refuses.
//
// RedactCredentials returns ok=false (fail closed) for invalid UTF-8, a custom
// pattern state that failed to load (Python raises RedactionConfigError:
// nothing redacted may be produced) or that this port cannot load exactly
// (redact_custom.go: callers also hand off when CustomRedactionInPlay() is
// true), or an internal error; RedactCredentialsWhy names which. Text with a
// letter or number newer than Unicode 15.0 is read with such letters as word
// and as non-word characters (redact_mask.go): the result keeps nothing either
// reading removes, or the text is refused. Custom patterns it does load run
// first, on the text between existing placeholders, as in _redact_custom.

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"

	"github.com/dlclark/regexp2"
)

type RdPattern struct {
	Label   string
	Src     string
	Flags   int
	anchors []string // _PATTERN_ANCHORS (checked on the lowered text)
	lits    []string // Go prefilter: one must occur (case-sensitive) or the pattern cannot match
	Re      *regexp2.Regexp
	Keep    bool
	// starts (Go only) finds where a line-scanning pattern can start, one
	// capture group per alternative (rdLineSearch); skip is its compiled form.
	starts string
	Skip   *regexp2.Regexp
}

const (
	RdPlaceholderOpen = "[CREDENTIAL REDACTED: "
	rdAssignPH        = "[CREDENTIAL REDACTED: Secret assignment]"
	rdArg             = `(?:\"[^\"]*\"|'[^']*'|[^\s\"']+)`
)

// RdBuiltins is CREDENTIAL_PATTERNS in order (URL_CREDENTIAL_PATTERNS spliced
// in after "PEM private key"). Sources are the Python raw strings verbatim.
var RdBuiltins = []RdPattern{
	{Label: "AWS access key", Src: `AKIA[0-9A-Z]{16}`, lits: []string{"AKIA"}},
	{Label: "Anthropic key", Src: `sk-ant-[a-zA-Z0-9_\-]{20,}`, lits: []string{"sk-ant-"}},
	{Label: "OpenAI/Anthropic key", Src: `sk-[a-zA-Z0-9_\-]{20,}`, lits: []string{"sk-"}},
	{Label: "GitHub PAT classic", Src: `ghp_[a-zA-Z0-9]{36}`, lits: []string{"ghp_"}},
	{Label: "GitHub OAuth token", Src: `gho_[a-zA-Z0-9]{36}`, lits: []string{"gho_"}},
	{Label: "GitHub user-to-server token", Src: `ghu_[a-zA-Z0-9]{36}`, lits: []string{"ghu_"}},
	{Label: "GitHub server token", Src: `ghs_[a-zA-Z0-9]{36}`, lits: []string{"ghs_"}},
	{Label: "GitHub refresh token", Src: `ghr_[a-zA-Z0-9]{36}`, lits: []string{"ghr_"}},
	{Label: "GitHub fine-grained PAT", Src: `github_pat_[a-zA-Z0-9_]{20,}`, lits: []string{"github_pat_"}},
	{Label: "npm token", Src: `npm_[a-zA-Z0-9]{36}`, lits: []string{"npm_"}},
	{Label: "Slack token", Src: `xox[bpa]-[0-9A-Za-z\-]{20,}`, lits: []string{"xoxb-", "xoxp-", "xoxa-"}},
	{Label: "Slack app-level token", Src: `xapp-\d-[A-Z0-9]+-\d+-[0-9a-f]+`, lits: []string{"xapp-"}},
	{Label: "Slack webhook URL", Src: `https://hooks\.slack\.com/services/[A-Za-z0-9/_-]+`, lits: []string{"https://hooks.slack.com/services/"}},
	{Label: "Slack bot token", Src: `xoxb-[0-9]+-[a-zA-Z0-9]+`, lits: []string{"xoxb-"}},
	{Label: "Slack user token", Src: `xoxp-[0-9]+-[a-zA-Z0-9]+`, lits: []string{"xoxp-"}},
	{Label: "Slack app token", Src: `xoxa-[0-9]+-[a-zA-Z0-9]+`, lits: []string{"xoxa-"}},
	{Label: "Stripe live key", Src: `sk_live_[a-zA-Z0-9]{24,}`, lits: []string{"sk_live_"}},
	{Label: "Stripe test key", Src: `sk_test_[a-zA-Z0-9]{24,}`, lits: []string{"sk_test_"}},
	{Label: "Stripe restricted key", Src: `rk_live_[a-zA-Z0-9]{24,}`, lits: []string{"rk_live_"}},
	{Label: "HuggingFace token", Src: `hf_[a-zA-Z0-9]{34}`, lits: []string{"hf_"}},
	{Label: "GitLab token", Src: `gl(?:pat|dt|rt|cbt|ptt|ft|imt|agent|soat)-[a-zA-Z0-9_.\-]{20,}`,
		lits: []string{"glpat-", "gldt-", "glrt-", "glcbt-", "glptt-", "glft-", "glimt-", "glagent-", "glsoat-"}},
	{Label: "Bearer token", Src: `\b(?i:bearer)\s+` +
		`(?=[A-Za-z0-9._~+/=-]*(?:[0-9._~+/=-]|[A-Za-z][A-Z])|[A-Za-z]{24})` +
		`[A-Za-z0-9._~+/=-]{16,}\b`, anchors: []string{"bearer"}},
	{Label: "Google API key", Src: `AIza[0-9A-Za-z_\-]{35}`, lits: []string{"AIza"}},
	{Label: "Google OAuth token", Src: `ya29\.[0-9A-Za-z_\-]{20,}`, lits: []string{"ya29."}},
	{Label: "JWT", Src: `eyJ(?:(?!eyJ)[A-Za-z0-9_\-]){10,}` +
		`\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}`, lits: []string{"eyJ"}},
	{Label: "PEM private key", Src: `-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z ]*PRIVATE KEY-----|\Z)`,
		lits: []string{"-----BEGIN "}},
	// credential_url_patterns.URL_CREDENTIAL_PATTERNS
	{Label: "Database URI", Src: `(?:postgres|postgresql|mysql|mongodb|mongodb\+srv|redis)://[^:\s/]+:[^@\s]+@`,
		Flags: pyx.ReI, anchors: []string{"://"}},
	{Label: "HTTP basic auth URL", Src: `https?://[^:\s/@]+:[^@\s]+@`, Flags: pyx.ReI, anchors: []string{"://"}},
	{Label: "HTTP token userinfo URL", Src: `https?://[^:\s/@]{8,}@`, Flags: pyx.ReI, anchors: []string{"://"}},
	{Label: "URL auth param", Src: `(?P<keep>[?&#;](?:authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret` +
		`|session[_-]?token|id[_-]?token|api[_-]?key|sessionid|session|password|passwd|signature` +
		`|secret|bearer|token|auth|sig|pwd|key|jwt)=)(?!\[CREDENTIAL REDACTED:)[^&#;\s\"'<>]+`,
		Flags: pyx.ReI, anchors: []string{"="}},
	// back in credential_patterns
	//
	// Python has `\bmysql\s+.*?`. Here the \s+ is possessive, which matches the
	// same: when .*? finds no -p from the end of the blank run, starting it on
	// a blank instead reaches the same line end (or an earlier one) and a blank
	// is never the "-" of -p. Backtracking into a long blank run was quadratic.
	{Label: "MySQL password flag", Src: `(?P<keep>\bmysql\s++.*?(?<!\S)(?-i:-p)\s*)(?!-)(?!\[CREDENTIAL REDACTED:)` +
		`(?:\"[^\"\n]*\"|'[^'\n]*'|[^\s\"']+)`, Flags: pyx.ReI, anchors: []string{"mysql"},
		starts: `(\bmysql\s+)`},
	{Label: "Database env password", Src: `(?P<keep>\b(?:PGPASSWORD|MYSQL_PWD|REDIS_PASSWORD|MONGO_PASSWORD|DB_PASSWORD` +
		`|DATABASE_PASSWORD|PGPASSWD)=(?P<oq>[\"\'])?)(?!\[CREDENTIAL REDACTED:)` +
		`(?(oq)(?:(?!(?P=oq))[^\n])+|[^\s\"'\n]+)`, Flags: pyx.ReI,
		anchors: []string{"password=", "pwd=", "passwd=", "password='", "password=\"", "pwd='", "pwd=\"", "passwd='", "passwd=\""}},
	{Label: "AWS secret key", Src: `(?P<keep>\b(?:aws_secret_access_key|aws_secret|secret_access_key|SecretAccessKey)[\"\'\s:=]+)` +
		`(?!\[CREDENTIAL REDACTED:)[A-Za-z0-9/+=]{40}`, Flags: pyx.ReI,
		anchors: []string{"aws_secret", "secret_access_key", "secretaccesskey"}},
	{Label: "CLI password flag (long)", Src: `(?P<keep>(?:--password|--passwd|--passcode|--auth-token)(?![\w-])(?:\s*=\s*|\s+))` +
		`(?!-)(?!\[CREDENTIAL REDACTED:)` +
		`(?:\"[^\"\n]*\"|'[^'\n]*'|[^\s\"']+)`, Flags: pyx.ReI,
		anchors: []string{"--password", "--passwd", "--passcode", "--auth-token"}},
	{Label: "CLI password flag (short)", Src: `(?P<keep>sshpass\b.*?(?<!\S)(?-i:-p)\s*` +
		`|redis-cli\b.*?(?<!\S)(?-i:-a)\s+` +
		`|mariadb\b.*?(?<!\S)(?-i:-p)\s*)` +
		`(?!-)(?!\[CREDENTIAL REDACTED:)` +
		`(?:\"[^\"\n]*\"|'[^'\n]*'|[^\s\"']+)`, Flags: pyx.ReI,
		anchors: []string{"sshpass", "mariadb", "redis-cli"},
		starts:  `(sshpass\b)|(redis-cli\b)|(mariadb\b)`},
}

// _CREDENTIAL_PREFIXES and _URL_AUTH_PARAM_NAMES.
var rdCredentialPrefixes = []string{
	"AKIA", "sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
	"npm_", "xoxb-", "xoxp-", "xoxa-", "xapp-", "sk_live_", "sk_test_", "rk_live_", "hf_",
	"glpat-", "gldt-", "glrt-", "glcbt-", "glptt-", "glft-", "glimt-", "glagent-", "glsoat-",
	"Bearer", "bearer", "AIza", "ya29.", "eyJ",
	"-----BEGIN",
	"postgres://", "postgresql://", "mysql://", "mongodb://",
	"mongodb+srv://", "redis://",
	"http://", "https://",
	"mysql ",
	"PGPASSWORD=", "MYSQL_PWD=", "REDIS_PASSWORD=", "MONGO_PASSWORD=",
	"DB_PASSWORD=", "DATABASE_PASSWORD=", "PGPASSWD=",
	"aws_secret", "secret_access_key", "SecretAccessKey",
}

var rdURLAuthParamNames = []string{
	"authorization=", "access_token=", "access-token=", "refresh_token=",
	"refresh-token=", "client_secret=", "client-secret=", "session_token=",
	"session-token=", "id_token=", "id-token=", "api_key=", "api-key=",
	"sessionid=", "session=", "password=", "passwd=", "signature=",
	"secret=", "bearer=", "token=", "auth=", "sig=", "pwd=", "key=",
	"jwt=",
}

var rdAssignKeywords = []string{"key", "token", "secret", "password", "passwd", "pwd", "credential"}

var rdAssignQualifiers = []string{
	"api", "access", "auth", "secret", "private", "public", "client", "session",
	"refresh", "bearer", "app", "db", "user", "admin", "root", "master", "signing",
	"encryption", "license", "ssh", "gpg", "jwt", "oauth", "service", "webhook",
}

type RdEngine struct {
	Pats          []RdPattern
	Placeholder   *regexp2.Regexp
	assign        *regexp2.Regexp
	locatorSuffix *regexp2.Regexp
	UserFlag      *regexp2.Regexp
	SecretFlag    *regexp2.Regexp
	UrlUserinfo   *regexp2.Regexp
	BareUserinfo  *regexp2.Regexp
	PipedEcho     *regexp2.Regexp
	NetUseBefore  *regexp2.Regexp
	NetUseAfter   *regexp2.Regexp
	WinUser       *regexp2.Regexp
	WinPass       *regexp2.Regexp
	UidGid        *regexp2.Regexp
	// deadline is the time budget of one redaction call (zero: none): the
	// shared engine has none, RdEngine.budgeted gives a call its own copy.
	deadline time.Time
}

// The time budget of one redaction call: RdBudgetBase plus RdBudgetPerMB for
// each MiB of text, checked before every regex search; a single search is cut
// at rdMatchTimeout (regexp2's MatchTimeout, ~100 ms clock). Past either the
// call refuses (RdRefuseTimeout): nothing redacted is stored. 1.5 MB of dense
// secrets read both ways (newer letters) takes ~3-14 s, so realistic text
// stays far inside; crafted text that backtracks badly is refused within
// about budget + rdMatchTimeout.
var (
	RdBudgetBase   = 3 * time.Second
	RdBudgetPerMB  = 12 * time.Second
	rdMatchTimeout = 3 * time.Second
)

var ErrRdTimeout = fmt.Errorf("redact: time budget exhausted: %w", pyx.ErrPyreTimeout)

// rdBudgetFor is the budget of a call on n bytes of text.
func rdBudgetFor(n int) time.Duration {
	return RdBudgetBase + time.Duration(float64(RdBudgetPerMB)*float64(n)/(1<<20))
}

// budgeted is a copy of e whose searches stop at the budget of n bytes.
func (e *RdEngine) budgeted(n int) *RdEngine {
	c := *e
	c.deadline = time.Now().Add(rdBudgetFor(n))
	return &c
}

// expired reports a spent budget.
func (e *RdEngine) expired() error {
	if !e.deadline.IsZero() && time.Now().After(e.deadline) {
		return ErrRdTimeout
	}
	return nil
}

var (
	rdOnce   sync.Once
	rdEng    *RdEngine
	rdEngErr error
)

func RdEngineGet() (*RdEngine, error) {
	rdOnce.Do(func() { rdEng, rdEngErr = rdBuild() })
	return rdEng, rdEngErr
}

func rdBuild() (*RdEngine, error) {
	e := &RdEngine{}
	var firstErr error
	c := func(src string, flags int) *regexp2.Regexp {
		re, err := pyx.ReCompile(src, flags)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%q: %w", src, err)
		}
		if re != nil {
			re.MatchTimeout = rdMatchTimeout
		}
		return re
	}
	for _, p := range RdBuiltins {
		p.Re = c(p.Src, p.Flags)
		p.Keep = strings.Contains(p.Src, "(?P<keep>")
		if p.starts != "" {
			p.Skip = c(p.starts, p.Flags)
		}
		e.Pats = append(e.Pats, p)
	}
	e.Placeholder = c(`\[CREDENTIAL REDACTED: [^\]]{1,256}\]`, 0)
	e.assign = c(`(?P<head>(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PWD|CREDENTIAL)(?:e?s)?(?![A-Za-z])`+
		`(?=(?P<tail>[A-Za-z0-9_.-]{0,80}))(?P=tail)[\"']?[ \t]*[=:][ \t]*(?=(?P<oq>[\"']?))(?P=oq))`+
		`(?![=>:])(?!(?<=\")\"|(?<=')')(?!\"\"|'')`+
		`(?!\x00)(?!\[(?:CREDENTIAL )?REDACTED)`+
		`(?!-?\d{1,6}(?:[.,]\d+)?[kKmM%]?[\"']?(?![\w$]))`+
		`(?!(?:true|false|yes|no|on|off|null|none|nil|undefined)[\"']?(?![\w$]))`+
		`(?!(?:string|number|boolean|bool|str|int|float|any|unknown|object|void)(?![\w$]))`+
		`(?![A-Za-z_][\w.]*[(\[])(?!\$[{(])(?!\$[A-Z_][A-Z0-9_]*(?![\w$]))`+
		`(?:(?<=\")[^\"\n]+(?=\")|(?<=')[^'\n]+(?=')|\S+)`, pyx.ReI)
	e.locatorSuffix = c(`[_.\-]*(?:path|file|dir|url|uri|name|id|count|limit|max|min|size|length|len|`+
		`ttl|expiry|expires|type|field|header|endpoint|regex|budget|label)s?`, pyx.ReI)
	e.UserFlag = c(`(?<![\w-])(-u|-U|--user|--proxy-user)(\s+|=)?(`+rdArg+`)`, 0)
	e.SecretFlag = c(`(?<![\w-])(--(?:password|passwd|pass|pwd|passphrase|secret|client-secret|token|auth-token|`+
		`access-token|api-key|apikey|api_key))(\s+|=)(?!-)(`+rdArg+`)`, pyx.ReI)
	e.UrlUserinfo = c(`(://)[^\s/\"':@]+:[^\s/\"']*@`, 0)
	e.BareUserinfo = c(`(?<![\w/@.:+\\-])[\w.+-]+:[^\s/\\@\"':]+@(?!sha\d+:)(?=[A-Za-z0-9])`, 0)
	e.PipedEcho = c(`(?<![\w/.-])(echo|printf)(\s+(?:-[A-Za-z]+\s+)*)`+
		`((?:\"[^\"]*\"|'[^']*'|[^|;&\n\"'])+?)(\s*)\|(?!\|)`, 0)
	e.NetUseBefore = c(`(\bnet\s+use\s+(?:[A-Za-z]:\s+|\*\s+)?\\\\\S+\s+)(?![/*-])(\S+)(?=\s|$)`, pyx.ReI)
	e.NetUseAfter = c(`(\bnet\s+use\b[^|;&\n]*?/user:\S+\s+)(?![/*-])(\S+)`, pyx.ReI)
	e.WinUser = c(`(/user:)\S+`, pyx.ReI)
	e.WinPass = c(`(/(?:pass|password|passwd|pwd):)\S+`, pyx.ReI)
	e.UidGid = c(`\d+:\d+`, 0)
	if firstErr != nil {
		return nil, firstErr
	}
	return e, nil
}

// rdText holds the working text as a string until a substitution needs runes.
// A tracked pass (track) also keeps org: for each rune, its index in the text
// the pass started from, or -1 for text the pass inserted (redact_mask.go
// compares what two passes kept).
type rdText struct {
	s     string
	rs    []rune
	org   []int32
	track bool
}

func (t *rdText) runes() []rune {
	if t.rs == nil {
		t.rs = []rune(t.s)
		if t.track {
			t.org = RdIota(len(t.rs))
		}
	}
	return t.rs
}

func (t *rdText) set(rs []rune, org []int32) {
	if t.rs != nil && len(rs) == len(t.rs) && (len(rs) == 0 || &rs[0] == &t.rs[0]) {
		return // unchanged
	}
	t.rs, t.org = rs, org
	t.s = ""
}

// RdIota is the origin of an untouched text of n runes: 0, 1, ..., n-1.
func RdIota(n int) []int32 {
	o := make([]int32, n)
	for i := range o {
		o[i] = int32(i)
	}
	return o
}

// rdPiece is one part of a substitution's replacement: a literal (a < 0) or a
// copy of the subject's runes [a, b).
type rdPiece struct {
	lit  string
	a, b int
}

func rdLit(s string) rdPiece  { return rdPiece{lit: s, a: -1} }
func rdSpan(a, b int) rdPiece { return rdPiece{a: a, b: b} }

func rdWhole(m *regexp2.Match) rdPiece { return rdSpan(m.Index, m.Index+m.Length) }

// rdGrp is m.group(n) as a copy of the subject ("" when it did not take part).
func rdGrp(m *regexp2.Match, n int) rdPiece {
	_, s, e, ok := pyx.PyreGroup(m, n)
	if !ok {
		return rdLit("")
	}
	return rdSpan(s, e)
}

// rdLineMemo holds, per start kind, the span where a failed start proved the
// tail of a line-scanning pattern cannot match (lineSearch).
type rdLineMemo struct{ lo, hi []int }

func rdNewLineMemo(skip *regexp2.Regexp) *rdLineMemo {
	if skip == nil {
		return nil
	}
	n := len(skip.GetGroupNumbers()) - 1
	m := &rdLineMemo{lo: make([]int, n), hi: make([]int, n)}
	for k := range m.hi {
		m.hi[k] = -1
	}
	return m
}

// search is pyx.PyreSearchFrom(re, rs, pos, adv) within e's budget; skip non-nil
// is re's start finder (lineSearch), memo its findings so far on rs.
func (e *RdEngine) search(re, skip *regexp2.Regexp, memo *rdLineMemo, rs []rune, pos int, adv bool) (*regexp2.Match, error) {
	if err := e.expired(); err != nil {
		return nil, err
	}
	if skip != nil && !adv {
		return e.lineSearch(re, skip, memo, rs, pos)
	}
	return pyx.PyreSearchFrom(re, rs, pos, adv)
}

// lineSearch is pyx.PyreSearchFrom(re, rs, pos, false) for a pattern of the form
// START .*? TAIL, where START is one alternative of skip (group k matched:
// kind k), .*? starts where START's match ends (its blank run taken whole,
// see "MySQL password flag") and TAIL depends only on where it is tried.
// A backtracking search tries every start and scans each to its line end:
// quadratic on one long line. Here the starts are tried in order, anchored,
// and a failed start of kind k at w (where its .*? begins) proves TAIL fails
// everywhere in [w, the first "\n" at or after w]; a later start of the same
// kind whose .*? begins inside that span sees only those positions, so it
// fails too and is not tried. The match returned is the backtracking one.
// memo keeps the spans across the searches of one substitution (same rs).
func (e *RdEngine) lineSearch(re, skip *regexp2.Regexp, memo *rdLineMemo, rs []rune, pos int) (*regexp2.Match, error) {
	kinds, lo, hi := len(memo.lo), memo.lo, memo.hi
	for at := pos; at <= len(rs); {
		if err := e.expired(); err != nil {
			return nil, err
		}
		c, err := pyx.PyreSearchFrom(skip, rs, at, false)
		if err != nil || c == nil {
			return nil, err
		}
		k := 0
		for k < kinds {
			if g := c.GroupByNumber(k + 1); g != nil && len(g.Captures) > 0 {
				break
			}
			k++
		}
		w := c.Index + c.Length
		if k == kinds || w < lo[k] || w > hi[k] {
			m, err := pyx.PyreMatchAt(re, rs, c.Index)
			if err != nil || m != nil {
				return m, err
			}
			if k < kinds {
				nl := w
				for nl < len(rs) && rs[nl] != '\n' {
					nl++
				}
				lo[k], hi[k] = w, nl
			}
		}
		at = c.Index + 1
	}
	return nil, nil
}

// sub is pyx.PyreSubRunes (count 0) with the replacement given as pieces, so the
// origin org (nil: not tracked) follows the runes. The text is the same as
// pyx.PyreSubRunes with the pieces joined. Nothing matched: rs and org as they are.
// skip: as search.
func (e *RdEngine) sub(re, skip *regexp2.Regexp, rs []rune, org []int32, repl func(m *regexp2.Match) []rdPiece) ([]rune, []int32, error) {
	var out []rune
	var oo []int32
	memo := rdNewLineMemo(skip)
	last, pos, adv := 0, 0, false
	for pos <= len(rs) {
		m, err := e.search(re, skip, memo, rs, pos, adv)
		if err != nil {
			return rs, org, err
		}
		if m == nil {
			break
		}
		if out == nil {
			out = make([]rune, 0, len(rs)+64)
			if org != nil {
				oo = make([]int32, 0, len(rs)+64)
			}
		}
		out = append(out, rs[last:m.Index]...)
		if org != nil {
			oo = append(oo, org[last:m.Index]...)
		}
		for _, p := range repl(m) {
			if p.a < 0 {
				for _, r := range p.lit {
					out = append(out, r)
					if org != nil {
						oo = append(oo, -1)
					}
				}
				continue
			}
			out = append(out, rs[p.a:p.b]...)
			if org != nil {
				oo = append(oo, org[p.a:p.b]...)
			}
		}
		last = m.Index + m.Length
		adv = m.Length == 0
		pos = last
	}
	if out == nil {
		return rs, org, nil
	}
	out = append(out, rs[last:]...)
	if org != nil {
		oo = append(oo, org[last:]...)
	}
	return out, oo, nil
}

// rdSlice is org[a:b], nil when org is (an untracked pass).
func rdSlice(org []int32, a, b int) []int32 {
	if org == nil {
		return nil
	}
	return org[a:b]
}

func (t *rdText) str() string {
	if t.rs != nil && t.s == "" {
		t.s = string(t.rs)
	}
	return t.s
}

// RedactCredentials is credential_patterns.redact_credentials(text, command=command).
// ok=false: nothing redacted may be stored; RdRefusalTag says why.
func RedactCredentials(text string, command bool) (string, bool) {
	out, why := RedactCredentialsWhy(text, command)
	if why != "" {
		rdLastRefusal.Store(why)
		return "", false
	}
	return out, true
}

func rdPyLower(s string) string { return pyx.Lower(s) }

// RdMayContainCredentials is _text_may_contain_credentials.
func RdMayContainCredentials(text string) bool {
	for _, p := range rdCredentialPrefixes {
		if strings.Contains(text, p) {
			return true
		}
	}
	lower := rdPyLower(text)
	for _, n := range rdURLAuthParamNames {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// RdSentinelNonce picks the 16 hex digits of the sentinel so that they occur
// nowhere in text (Python draws them at random and retries on a collision;
// any absent nonce yields the same output): the lowest %016x value that is
// not a substring. One scan collects every run of 16 lowercase hex digits.
func RdSentinelNonce(text string) string {
	seen := map[uint64]bool{}
	var v uint64
	run := 0
	for i := 0; i < len(text); i++ {
		c := text[i]
		var d byte
		switch {
		case c >= '0' && c <= '9':
			d = c - '0'
		case c >= 'a' && c <= 'f':
			d = c - 'a' + 10
		default:
			run = 0
			continue
		}
		v = v<<4 | uint64(d) // the last 16 digits, once run reaches 16
		if run++; run >= 16 {
			seen[v] = true
		}
	}
	i := uint64(0)
	for seen[i] {
		i++
	}
	return fmt.Sprintf("%016x", i)
}

var errRdCustomUnsure = fmt.Errorf("custom redaction state not loaded exactly")

// redactCustom is _redact_custom: every custom pattern in turn, each applied to
// the segments between the placeholders already in the text.
func (e *RdEngine) redactCustom(rs []rune, pats []RdPattern) ([]rune, error) {
	out, _, err := e.redactCustomT(rs, nil, pats)
	return out, err
}

// redactCustomT is redactCustom carrying the origin org along (nil: untracked).
func (e *RdEngine) redactCustomT(rs []rune, org []int32, pats []RdPattern) ([]rune, []int32, error) {
	for i := range pats {
		p := &pats[i]
		if !rdHasPlaceholder(rs) {
			out, oo, err := e.SubWithPlaceholder(p, rs, org)
			if err != nil {
				return nil, nil, err
			}
			rs, org = out, oo
			continue
		}
		if err := e.expired(); err != nil {
			return nil, nil, err
		}
		ms, err := pyx.PyreFindAllRunes(e.Placeholder, rs)
		if err != nil {
			return nil, nil, err
		}
		out := make([]rune, 0, len(rs)+64)
		var oo []int32
		if org != nil {
			oo = make([]int32, 0, len(rs)+64)
		}
		last := 0
		for _, m := range ms {
			seg, so, err := e.SubWithPlaceholder(p, rs[last:m.Index], rdSlice(org, last, m.Index))
			if err != nil {
				return nil, nil, err
			}
			out = append(out, seg...)
			out = append(out, rs[m.Index:m.Index+m.Length]...)
			if org != nil {
				oo = append(oo, so...)
				oo = append(oo, org[m.Index:m.Index+m.Length]...)
			}
			last = m.Index + m.Length
		}
		seg, so, err := e.SubWithPlaceholder(p, rs[last:], rdSlice(org, last, len(rs)))
		if err != nil {
			return nil, nil, err
		}
		rs = append(out, seg...)
		if org != nil {
			org = append(oo, so...)
		}
	}
	return rs, org, nil
}

// rdHasPlaceholder reports whether "[CREDENTIAL REDACTED:" occurs in rs.
func rdHasPlaceholder(rs []rune) bool {
	return rdFind(rs, "[CREDENTIAL REDACTED:", 0) >= 0
}

func (e *RdEngine) Redact(text string, command bool) (string, error) {
	out, _, err := e.RedactT(text, command, false)
	return out, err
}

// redactT is redact; with track it also returns the origin of each rune of the
// result (an index into text, or -1 for inserted text). The text returned is
// the same either way.
func (e *RdEngine) RedactT(text string, command, track bool) (string, []int32, error) {
	custom, why := RdCustomCached()
	if why != "" {
		return "", nil, errRdCustomUnsure
	}
	cur := &rdText{s: text, track: track}
	if len(custom.Patterns) > 0 {
		rs, org, err := e.redactCustomT(cur.runes(), cur.org, custom.Patterns)
		if err != nil {
			return "", nil, err
		}
		cur.set(rs, org)
		text = cur.str()
	}
	type phT struct {
		rs  []rune
		org []int32
	}
	var placeholders []phT
	var ferr error
	var sentinel string // only needed (and built) when a placeholder may occur
	if strings.Contains(text, "[CREDENTIAL REDACTED:") {
		sentinel = "\x00\x01REDACTED" + RdSentinelNonce(text) + "\x00\x01"
		src, srcOrg := cur.runes(), cur.org
		rs, org, err := e.sub(e.Placeholder, nil, src, srcOrg, func(m *regexp2.Match) []rdPiece {
			a, b := m.Index, m.Index+m.Length
			ph, pho, err := e.cleanInteriorT(src[a:b], rdSlice(srcOrg, a, b), custom.Patterns)
			if err != nil && ferr == nil {
				ferr = err
			}
			placeholders = append(placeholders, phT{ph, pho})
			return []rdPiece{rdLit(sentinel)}
		})
		if err != nil {
			return "", nil, err
		}
		if ferr != nil {
			return "", nil, ferr
		}
		cur.set(rs, org)
	}
	base := cur.str()
	lowered := rdPyLower(base)
	for i := range e.Pats {
		p := &e.Pats[i]
		if len(p.anchors) > 0 && !RdContainsAny(lowered, p.anchors) {
			continue
		}
		if len(p.lits) > 0 && !RdContainsAny(base, p.lits) {
			continue
		}
		rs, org, err := e.SubWithPlaceholder(p, cur.runes(), cur.org)
		if err != nil {
			return "", nil, err
		}
		cur.set(rs, org)
	}
	if command {
		rs, org, err := e.scrubCommand(cur.runes(), cur.org)
		if err != nil {
			return "", nil, err
		}
		cur.set(rs, org)
	}
	// Nothing changed: the keyword gate can use the lowered text as is, unless
	// it holds U+0130 (Python then searches the keywords with re.I, which the
	// lowered text does not show: assignments).
	if cur.rs != nil || RdContainsAny(lowered, rdAssignKeywords) || strings.ContainsRune(base, 0x130) {
		rs, org, err := e.assignments(cur.runes(), cur.org)
		if err != nil {
			return "", nil, err
		}
		cur.set(rs, org)
	}
	if track {
		cur.runes()
	}
	out := cur.str()
	if len(placeholders) == 0 {
		return out, cur.org, nil
	}
	// Python: for ph in placeholders: text = text.replace(sentinel, ph, 1).
	// The nonce occurs nowhere else, so every occurrence is one this call
	// inserted, they never overlap, and sequential first-occurrence replacement
	// fills them left to right.
	if track {
		rs, org := cur.runes(), cur.org
		var ors []rune
		var oo []int32
		i, k := 0, 0
		for {
			j := rdFind(rs, sentinel, i)
			if j < 0 {
				break
			}
			ors, oo = append(ors, rs[i:j]...), append(oo, org[i:j]...)
			if k < len(placeholders) {
				ors, oo = append(ors, placeholders[k].rs...), append(oo, placeholders[k].org...)
			} else {
				for _, r := range sentinel {
					ors, oo = append(ors, r), append(oo, -1)
				}
			}
			k++
			i = j + len(sentinel)
		}
		ors, oo = append(ors, rs[i:]...), append(oo, org[i:]...)
		return string(ors), oo, nil
	}
	parts := strings.Split(out, sentinel)
	var b strings.Builder
	b.Grow(len(out) + 64*len(placeholders))
	b.WriteString(parts[0])
	for i := 1; i < len(parts); i++ {
		if i-1 < len(placeholders) {
			b.WriteString(string(placeholders[i-1].rs))
		} else {
			b.WriteString(sentinel)
		}
		b.WriteString(parts[i])
	}
	return b.String(), nil, nil
}

func RdContainsAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// cleanInteriorT is redact_credentials._clean_interior on the placeholder ph
// (runes, origin pho or nil); every pattern runs, the custom ones first
// (ordered = custom + built-ins).
func (e *RdEngine) cleanInteriorT(ph []rune, pho []int32, custom []RdPattern) ([]rune, []int32, error) {
	open := len(RdPlaceholderOpen) // ASCII: bytes are runes
	interior, io := ph[open:len(ph)-1], rdSlice(pho, open, len(ph)-1)
	if !RdMayContainCredentials(string(interior)) {
		return ph, pho, nil
	}
	ordered := make([]*RdPattern, 0, len(custom)+len(e.Pats))
	for i := range custom {
		ordered = append(ordered, &custom[i])
	}
	for i := range e.Pats {
		ordered = append(ordered, &e.Pats[i])
	}
	for _, p := range ordered {
		label := p.Label
		out, oo, err := e.sub(p.Re, p.Skip, interior, io, func(m *regexp2.Match) []rdPiece {
			if m.Length == 0 {
				return []rdPiece{rdWhole(m)}
			}
			return []rdPiece{rdLit(label)}
		})
		if err != nil {
			return nil, nil, err
		}
		interior, io = out, oo
	}
	rs := make([]rune, 0, open+len(interior)+1)
	rs = append(append(append(rs, ph[:open]...), interior...), ph[len(ph)-1])
	var org []int32
	if pho != nil {
		org = make([]int32, 0, len(rs))
		org = append(append(append(org, pho[:open]...), io...), pho[len(ph)-1])
	}
	return rs, org, nil
}

// subWithPlaceholder is _sub_with_placeholder (org: as sub).
func (e *RdEngine) SubWithPlaceholder(p *RdPattern, rs []rune, org []int32) ([]rune, []int32, error) {
	placeholder := RdPlaceholderOpen + p.Label + "]"
	if !p.Keep {
		return e.sub(p.Re, p.Skip, rs, org, func(m *regexp2.Match) []rdPiece {
			if m.Length == 0 {
				return []rdPiece{rdWhole(m)}
			}
			return []rdPiece{rdLit(placeholder)}
		})
	}
	return e.sub(p.Re, p.Skip, rs, org, func(m *regexp2.Match) []rdPiece {
		ms, me := m.Index, m.Index+m.Length
		g := m.GroupByName("keep")
		if g == nil || len(g.Captures) == 0 {
			if ms == me {
				return []rdPiece{rdWhole(m)}
			}
			return []rdPiece{rdLit(placeholder)}
		}
		ks, ke := g.Index, g.Index+g.Length
		if ks == ms && ke == me {
			return []rdPiece{rdWhole(m)}
		}
		out := make([]rdPiece, 0, 3)
		if ks > ms {
			out = append(out, rdLit(placeholder))
		}
		out = append(out, rdSpan(ks, ke))
		if ke < me {
			out = append(out, rdLit(placeholder))
		}
		return out
	})
}

func rdGroupStr(m *regexp2.Match, n int) string {
	s, _, _, _ := pyx.PyreGroup(m, n)
	return s
}

// scrubCommand is scrub_command_syntax(text) with _REDACT_MARKS (org: as sub).
func (e *RdEngine) scrubCommand(rs []rune, org []int32) ([]rune, []int32, error) {
	const (
		creds  = "[CREDENTIAL REDACTED: user:password]"
		arg    = "[CREDENTIAL REDACTED: piped value]"
		secret = "[CREDENTIAL REDACTED: command secret]"
		usr    = "[CREDENTIAL REDACTED: Windows user]"
	)
	var err, innerErr error
	step := func(re *regexp2.Regexp, repl func(m *regexp2.Match) []rdPiece) {
		if err != nil || innerErr != nil {
			return
		}
		rs, org, err = e.sub(re, nil, rs, org, repl)
	}
	step(e.UrlUserinfo, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdGrp(m, 1), rdLit(creds + "@")} })
	step(e.PipedEcho, func(m *regexp2.Match) []rdPiece {
		return []rdPiece{rdGrp(m, 1), rdGrp(m, 2), rdLit(arg), rdGrp(m, 4), rdLit("|")}
	})
	step(e.UserFlag, func(m *regexp2.Match) []rdPiece {
		value := strings.Trim(rdGroupStr(m, 3), "\"'")
		if !strings.Contains(value, ":") {
			return []rdPiece{rdWhole(m)}
		}
		if fm, ferr := pyx.PyreFullmatchRunes(e.UidGid, []rune(value)); ferr != nil {
			innerErr = ferr
		} else if fm != nil {
			return []rdPiece{rdWhole(m)}
		}
		return []rdPiece{rdGrp(m, 1), rdGrp(m, 2), rdLit(creds)}
	})
	step(e.SecretFlag, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdGrp(m, 1), rdGrp(m, 2), rdLit(secret)} })
	step(e.NetUseBefore, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdGrp(m, 1), rdLit(secret)} })
	step(e.NetUseAfter, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdGrp(m, 1), rdLit(secret)} })
	step(e.WinPass, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdGrp(m, 1), rdLit(secret)} })
	step(e.WinUser, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdGrp(m, 1), rdLit(usr)} })
	step(e.BareUserinfo, func(m *regexp2.Match) []rdPiece { return []rdPiece{rdLit(creds + "@")} })
	if err == nil {
		err = innerErr
	}
	return rs, org, err
}

func rdLowerRunes(rs []rune) []rune {
	out := make([]rune, len(rs))
	for i, r := range rs {
		out[i] = unicode.ToLower(r)
	}
	return out
}

// rdFind is str.find(needle, from) for an ASCII needle on runes.
func rdFind(hay []rune, needle string, from int) int {
	n := len(needle)
	if from < 0 {
		from = 0
	}
	first := rune(needle[0])
	for i := from; i+n <= len(hay); i++ {
		if hay[i] != first {
			continue
		}
		j := 1
		for j < n && hay[i+j] == rune(needle[j]) {
			j++
		}
		if j == n {
			return i
		}
	}
	return -1
}

// rdIsPyLower is str.islower() of one character (Lowercase property).
func rdIsPyLower(r rune) bool {
	return unicode.Is(unicode.Lower, r) || unicode.Is(unicode.Other_Lowercase, r)
}

// assignments is _redact_assignments (org: as sub).
//
// Python finds the keywords with str.find on text.lower(), unless lowering
// changes the length, which only U+0130 does: then it searches them with the
// re.I regex, which also matches U+0131 for "i" and U+017F for "s" (CPython's
// case fixes). low is lowered rune by rune, so its indices are text's either
// way (U+0130 lowers to "i", as it matches under re.I); with U+0130 present
// the search copy also folds U+0131 and U+017F. The "key" test is Python's;
// the qualifier test may redact where Python does not (rdEndsWithQualifier).
func (e *RdEngine) assignments(text []rune, org []int32) ([]rune, []int32, error) {
	low := rdLowerRunes(text)
	find := low
	if slices.Contains(text, 0x130) {
		find = make([]rune, len(low))
		for i, r := range low {
			switch r {
			case 0x131:
				r = 'i'
			case 0x17F:
				r = 's'
			}
			find[i] = r
		}
	}
	nxt := make([]int, len(rdAssignKeywords))
	found := false
	for i, kw := range rdAssignKeywords {
		nxt[i] = rdFind(find, kw, 0)
		if nxt[i] != -1 {
			found = true
		}
	}
	if !found {
		return text, org, nil
	}
	var out []rune
	var oo []int32
	copied, pos, n := 0, 0, len(text)
	for pos < n {
		best := -1
		for i, kw := range rdAssignKeywords {
			at := nxt[i]
			if at != -1 && at < pos {
				at = rdFind(find, kw, pos)
				nxt[i] = at
			}
			if at != -1 && (best == -1 || at < best) {
				best = at
			}
		}
		if best == -1 {
			break
		}
		start := best
		pos = start + 1
		if err := e.expired(); err != nil {
			return text, org, err
		}
		m, err := pyx.PyreMatchAt(e.assign, text, start)
		if err != nil {
			return text, org, err
		}
		if m == nil {
			continue
		}
		head, _, headEnd, _ := pyx.PyreGroup(m, 1)
		tail, _, _, _ := pyx.PyreGroup(m, 2)
		fm, err := pyx.PyreFullmatchRunes(e.locatorSuffix, []rune(tail))
		if err != nil {
			return text, org, err
		}
		if fm != nil {
			continue
		}
		if start+3 <= n && string(low[start:start+3]) == "key" {
			if !rdKeyBeforeColonOK(text, start, head) {
				continue
			}
			if start > 0 && unicode.IsLetter(text[start-1]) && text[start] != 'K' && !rdEndsWithQualifier(low[:start]) {
				continue
			}
		}
		out = append(out, text[copied:headEnd]...)
		out = append(out, []rune(rdAssignPH)...)
		if org != nil {
			oo = append(oo, org[copied:headEnd]...)
			for range len(rdAssignPH) {
				oo = append(oo, -1)
			}
		}
		copied = m.Index + m.Length
		pos = copied
	}
	if out == nil {
		return text, org, nil
	}
	if org != nil {
		oo = append(oo, org[copied:]...)
	}
	return append(out, text[copied:]...), oo, nil
}

// rdKeyBeforeColonOK is _assign_key_before_colon_ok.
func rdKeyBeforeColonOK(text []rune, start int, head string) bool {
	eq, co := strings.IndexByte(head, '='), strings.IndexByte(head, ':')
	sep := -1
	for _, i := range []int{eq, co} {
		if i != -1 && (sep == -1 || i < sep) {
			sep = i
		}
	}
	if sep == -1 || head[sep] != ':' {
		return true
	}
	if start == 0 {
		return false
	}
	prev := text[start-1]
	return prev == '_' || prev == '-' || (text[start] == 'K' && rdIsPyLower(prev))
}

// rdEndsWithQualifier is text[:start].lower().endswith(_ASSIGN_QUALIFIERS)
// given the lowered runes (lowering is per character here). Python lowers
// U+0130 to "i" + U+0307, so it sees no qualifier ending in that "i" where
// this does: the value is then redacted, which only removes more.
func rdEndsWithQualifier(low []rune) bool {
	for _, q := range rdAssignQualifiers {
		if len(low) >= len(q) && rdFind(low[len(low)-len(q):], q, 0) == 0 {
			return true
		}
	}
	return false
}

// ---- custom pattern state ------------------------------------------------------

const RdCustomEnv = "TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE"

// CustomRedactionInPlay reports whether the custom pattern state is one
// redaction must not run natively with (see redact_custom.go): a failed load
// (Python's RedactionConfigError; handing off keeps every redacted write
// withheld) or a state this port cannot reproduce exactly (a regex pyre
// refuses, a non-ASCII regex, ...). Callers hand off when it is true. A load
// that did not fail (no custom file, rejected entries skipped, the safety
// probe run in process when its verdicts are not cached) is answered
// natively and reports false.
func CustomRedactionInPlay() bool {
	_, why := RdCustomLoad()
	RdNoteFailedLoad(why)
	return why == RdWhyCustom || why == RdWhyCustomFailed
}

// RdNoteFailedLoad says why a redacted write is withheld.
func RdNoteFailedLoad(why string) {
	switch {
	case why == "":
	case why == RdWhyCustomFailed:
		WriteRedactStatus(time.Now())
	default:
		rdProblemOnce.Do(func() {
			msg, _ := RdCustomProblem()
			_, _ = fmt.Fprintln(RdWarnOut, msg)
		})
	}
}

var rdProblemOnce sync.Once

// RdPyISOUTC is datetime.now(timezone.utc).isoformat().
func RdPyISOUTC(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}
	return s + "+00:00"
}

// RdPyJSONString is json.dumps(s) (ensure_ascii=True).
func RdPyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || (r >= 0x7F && r <= 0xFFFF):
			fmt.Fprintf(&b, `\u%04x`, r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// PtRedactStatusSure: redact.WriteRedactStatus would write (it is certain of
// Python's path and content, and of the custom pattern state redaction
// uses), checked before any native run that redacts.
func PtRedactStatusSure() bool {
	_, why := RdCustomLoad()
	RdNoteFailedLoad(why)
	return why == ""
}

// PtRedactStatusWhy names why PtRedactStatusSure said no.
func PtRedactStatusWhy() string {
	if _, why := RdCustomLoad(); why != "" {
		return why
	}
	return RdWhyStatus
}
