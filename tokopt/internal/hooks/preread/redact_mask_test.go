package preread

import (
	"math/rand"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/redact"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// rdNewerLetters are letters and numbers assigned after Unicode 15.0, from
// several blocks: Go's tables call them \w, CPython 3.12 does not know them.
var rdNewerLetters = []string{
	"Ɤ",          // LATIN CAPITAL LETTER RAMS HORN (16.0)
	"\U00010D50", // GARAY CAPITAL LETTER A (16.0, cased)
	"\U00010D70", // GARAY SMALL LETTER A (16.0, cased)
	"\U00011BC0", // SUNUWAR LETTER DEVI (16.0)
	"\U00010D40", // GARAY DIGIT ZERO (16.0, Nd: also \d to Go)
	"\U00011DB0", // TOLONG SIKI LETTER I (17.0)
}

func TestRdNewerLettersAreNewer(t *testing.T) {
	for _, l := range rdNewerLetters {
		r := []rune(l)[0]
		if !pyx.PyreVersionRiskyRune(r) {
			t.Errorf("U+%04X is not a letter or number newer than Unicode 15.0", r)
		}
	}
}

// rdMaskFamilies: one secret per built-in pattern family, with a fragment that
// must not survive.
var rdMaskFamilies = func() []struct{ text, frag string } {
	letters := "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	alnum := letters + "0123456789"
	return []struct{ text, frag string }{
		{"AKIAIOSFODNN7EXAMPLE", "IOSFODNN7EXAMPLE"},
		{"sk-ant-" + alnum, alnum},
		{"sk-" + alnum, alnum},
		{"ghp_" + alnum, alnum},
		{"gho_" + alnum, alnum},
		{"ghu_" + alnum, alnum},
		{"ghs_" + alnum, alnum},
		{"ghr_" + alnum, alnum},
		{"github_pat_" + strings.Repeat("A", 82), strings.Repeat("A", 40)},
		{"npm_" + alnum, alnum},
		{"xoxb-123456789012-" + letters[:24], letters[:24]},
		{"xoxp-123456789012-" + letters[:24], letters[:24]},
		{"xoxa-123456789012-" + letters[:24], letters[:24]},
		{"xapp-1-A1B2C3-1234567890-abcdef0123", "abcdef0123"},
		{"https://hooks.slack.com/services/T000/B000/XXXXSECRETVAL", "XXXXSECRETVAL"},
		{"sk_live_" + letters, letters},
		{"sk_test_" + letters, letters},
		{"rk_live_" + letters, letters},
		{"hf_" + strings.Repeat("a", 34), strings.Repeat("a", 34)},
		{"glpat-" + alnum, alnum},
		{"Bearer abcdefghijklmnop1234", "abcdefghijklmnop1234"},
		{"bearer abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnopqrstuvwxyz"},
		{"AIzaSyA-" + alnum[:31], alnum[:20]},
		{"ya29." + alnum, alnum},
		{"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0In0.abcdefghijklmnopqrstuvwxyz", "eyJzdWIiOiIxMjM0In0"},
		{"-----BEGIN RSA PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0\n-----END RSA PRIVATE KEY-----", "MIIEvQIBADANBg"},
		{"postgres://user:s3cr3tPW@db.example.com:5432/app", "s3cr3tPW"},
		{"https://alice:hunter2PW@example.com/path", "hunter2PW"},
		{"https://tokenvalue123@example.com/path", "tokenvalue123"},
		{"https://api.example.com/v1?access_token=abcdef0123456789abcdef", "abcdef0123456789"},
		{"mysql -u root -pS3cretPass -e 1", "S3cretPass"},
		{"PGPASSWORD=hunter22PW psql -h db", "hunter22PW"},
		{"aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "wJalrXUtnFEMI"},
		{"psql --password=hunter23PW -h db", "hunter23PW"},
		{"some-tool --auth-token tok3nvalue --verbose", "tok3nvalue"},
		{"sshpass -p hunter24PW ssh box", "hunter24PW"},
		{"redis-cli -a hunter25PW ping", "hunter25PW"},
		{"mariadb -phunter26PW -e 1", "hunter26PW"},
		{"API_KEY=FAKEenvApiKeyQw7Lm3", "FAKEenvApiKeyQw7Lm3"},
		{"password: FAKEpwLine1", "FAKEpwLine1"},
	}
}()

// rdMaskCommandFamilies: scrub_command_syntax, with command=true.
var rdMaskCommandFamilies = []struct{ text, frag string }{
	{"--token FlagFAKEtoken5 run", "FlagFAKEtoken5"},
	{"-u deploy:CurlPwFAKE9 https://example.com/x", "CurlPwFAKE9"},
	{"echo PipedFAKEsecret77 | docker login --password-stdin", "PipedFAKEsecret77"},
	{"net use \\\\srv\\share Secr3tNet /user:bob", "Secr3tNet"},
	{"cmdkey /pass:Hunter2Win", "Hunter2Win"},
	{"git clone deploy:GitFAKEpw9@git.example.com:team/repo", "GitFAKEpw9"},
}

// TestRedactNewerLetterGluedSecrets: a secret right after and right before a
// letter newer than Unicode 15.0 is redacted, for every pattern family.
func TestRedactNewerLetterGluedSecrets(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	check := func(fams []struct{ text, frag string }, command bool) {
		for _, l := range rdNewerLetters {
			for _, c := range fams {
				in := l + c.text + l
				out := rdMust(t, in, command)
				if strings.Contains(out, c.frag) || !strings.Contains(out, "[CREDENTIAL REDACTED:") {
					t.Errorf("redact(%q, %v) = %q", in, command, out)
				}
				if !strings.HasPrefix(out, l) {
					t.Errorf("redact(%q, %v) lost the leading letter: %q", in, command, out)
				}
			}
		}
	}
	check(rdMaskFamilies, false)
	check(rdMaskCommandFamilies, true)

	// The masked pass is what catches these: Go's tables alone miss them.
	e, err := redact.RdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"ꟋBearer abcdefghijklmnop1234Ɤ", "\U00010D50mysql -u root -pS3cretPass"} {
		if out, err := e.Redact(in, false); err != nil || out != in {
			t.Errorf("Go-table pass alone on %q: %q %v (the test no longer shows the gap)", in, out, err)
		}
	}
	for _, in := range []string{"\U00011BC0--token FlagFAKEtoken5", "\U00011BC0echo PipedFAKEsecret77 | x"} {
		if out, err := e.Redact(in, true); err != nil || out != in {
			t.Errorf("Go-table pass alone on %q: %q %v", in, out, err)
		}
	}
}

// TestRedactNewerLetterNeverLess: what the Go-table reading redacts stays
// redacted (a value the non-word reading excludes as a number; a user name
// the Go-table reading takes whole and the non-word one only in part).
func TestRedactNewerLetterNeverLess(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	for _, in := range []string{"password=1234Ɤabcdef", "user\U00010D70name:pw1234@host.example.com"} {
		py, native := rdTestReadings(t, in, true)
		got, ok := redact.RedactCredentials(in, true)
		if !ok {
			t.Fatalf("redact(%q) refused: %s", in, redact.RdRefusalTag())
		}
		if got != native {
			t.Errorf("redact(%q) = %q, want the Go-table result %q (non-word reading %q)", in, got, native, py)
		}
	}
	if got := rdMust(t, "password=1234Ɤabcdef", false); strings.Contains(got, "1234") {
		t.Errorf("numeric-looking value glued to a newer letter survived: %q", got)
	}
}

// rdTestReadings returns the two readings of in: the pass over the masked text
// (CPython's: newer letters are non-word) and the Go-table pass.
func rdTestReadings(t *testing.T, in string, command bool) (py, native string) {
	t.Helper()
	e, err := redact.RdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	py, _, err = redact.RdMaskedPass(in, nil, func(s string) (string, []int32, error) { return e.RedactT(s, command, true) })
	if err != nil {
		t.Fatal(err)
	}
	if native, err = e.Redact(in, command); err != nil {
		t.Fatal(err)
	}
	return py, native
}

// rdLeakedWindow returns a 6-character window of an ASCII run of secret that
// out holds and one of refs does not (a reading redacted it), or "".
func rdLeakedWindow(out string, refs []string, secret string) string {
	for _, piece := range strings.FieldsFunc(secret, func(c rune) bool { return c >= 0x80 }) {
		for i := 0; i+6 <= len(piece); i++ {
			w := piece[i : i+6]
			if !strings.Contains(out, w) {
				continue
			}
			for _, ref := range refs {
				if !strings.Contains(ref, w) {
					return w
				}
			}
		}
	}
	return ""
}

// TestRedactNewerLetterAnchorConsumed: inputs where a pass over the other
// reading's output lost the secret (its anchor or a longer match was used up
// first) are redacted in full or refused, never stored with secret text.
func TestRedactNewerLetterAnchorConsumed(t *testing.T) {
	home := rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	cases := []struct {
		in      string
		secrets []string
		command bool
	}{
		{"Authorization: Bearer abcdefghijklmnop.SECRETTAILqrstuvꟋ", []string{"abcdefghijklmnop.SECRETTAILqrstuv"}, false},
		{"Authorization: Bearer abcdefghijklmnop/SECRETTAIL+xyzwQ9Ɤ rest", []string{"abcdefghijklmnop/SECRETTAIL+xyzwQ9"}, false},
		{"Bearer AAAAAAAAAAAAAAAA-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB\U00010D40", []string{"AAAAAAAAAAAAAAAA-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"}, false},
		{"secret: tGUJTA08C7UeT3ugClfj38Ah+bearer R2iHlCmHrpkHp9wavH\U00010D50'", []string{"tGUJTA08C7UeT3ugClfj38Ah+bearer", "R2iHlCmHrpkHp9wavH"}, false},
		{"sshpass -p 85K3a49M3xzN|7SHdkgqꟋwQwkzRGS6Dw-\U00010D70mysql -u r -pFfPAdmDq9", []string{"85K3a49M3xzN|7SHdkgq", "wQwkzRGS6Dw-", "FfPAdmDq9"}, true},
		{"key=mXrFq7Lp2Zt9\U00010D40-Ɤnet use \\\\s\\x cPbjvkmbBYw6UuoK4Kx1m57i3B", []string{"mXrFq7Lp2Zt9", "cPbjvkmbBYw6UuoK4Kx1m57i3B"}, true},
	}
	check := func(in string, secrets []string, command bool) {
		t.Helper()
		py, native := rdTestReadings(t, in, command)
		refs := []string{py, native}
		hit := false
		for _, s := range secrets {
			hit = hit || rdLeakedWindow(in, refs, s) != ""
		}
		if !hit {
			t.Errorf("%q: neither reading redacts the secrets (py %q, go %q): the case shows nothing", in, py, native)
		}
		out, why := redact.RedactCredentialsWhy(in, command)
		if why != "" {
			if why != redact.RdRefuseDisagree {
				t.Errorf("%q refused with %q", in, why)
			}
			return
		}
		for _, s := range secrets {
			if w := rdLeakedWindow(out, refs, s); w != "" {
				t.Errorf("redact(%q, %v) = %q keeps %q (py %q, go %q)", in, command, out, w, py, native)
			}
		}
	}
	for _, c := range cases {
		check(c.in, c.secrets, c.command)
	}

	rdSeedPatterns(t, filepath.Join(home, ".claude"), `{"patterns": [{"regex": "\\bMYCO-[A-Za-z0-9.]{8,}\\b", "label": "myco"}]}`, "")
	if st, why := redact.RdCustomLoad(); why != "" || len(st.Patterns) != 1 {
		t.Fatalf("load: why=%q", why)
	}
	in := "x MYCO-abcdefgh.SECRETTAILzzꟋ y"
	check(in, []string{"abcdefgh.SECRETTAILzz"}, false)
	long := strings.Repeat("filler words here ", 4) + in + " and " + strings.Repeat("more text ", 10)
	out, why := redact.RdRedactForCutWhy(long, 20, 10, nil)
	if strings.Contains(out, "SECRETTAIL") || (why != "" && why != "the redactor refused ("+redact.RdRefuseDisagree+")") {
		t.Errorf("rdRedactForCutWhy: %q %q", out, why)
	}
}

// TestRedactNewerLetterFuzz: random text mixing secrets and newer letters is
// never stored with a window of a secret either reading redacts. The tracked
// pass gives the untracked text, and its origins point at equal runes, in order.
func TestRedactNewerLetterFuzz(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	e, err := redact.RdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	newer := append([]string{"Ꟍ"}, rdNewerLetters...)
	seps := []string{" ", ".", "-", "/", "=", ":", "@", "\n", "_", "+", "'", "\"", "&", "?", "|", "x", "Q", "9", "(", "$"}
	heads := []string{"Bearer ", "bearer ", "Authorization: Bearer ", "password=", "API_KEY=", "token: ", "--password ", "--token ",
		"-u ", "sshpass -p ", "mysql -u r -p", "PGPASSWORD=", "aws_secret_access_key=", "?access_token=", "https://", "postgres://u:",
		"echo ", "net use \\\\s\\x ", "/pass:", "key=", "secret: ", "redis-cli -a ", "mariadb -p", "xapp-1-", "eyJ", "sk-", "ghp_", "AIza", "ya29.",
		"[CREDENTIAL REDACTED: ", "İ "}
	r := rand.New(rand.NewSource(20261210))
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	rnd := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = alpha[r.Intn(len(alpha))]
		}
		return string(b)
	}
	const runs = 1500
	refused := 0
	for it := 0; it < runs; it++ {
		var b strings.Builder
		var secrets []string
		for p := 1 + r.Intn(4); p > 0; p-- {
			if r.Intn(2) == 0 {
				b.WriteString(newer[r.Intn(len(newer))])
			}
			b.WriteString(heads[r.Intn(len(heads))])
			sec := rnd(8 + r.Intn(40))
			for k := r.Intn(3); k > 0; k-- {
				ins := seps[r.Intn(len(seps))]
				if r.Intn(2) == 0 {
					ins = newer[r.Intn(len(newer))]
				}
				pos := r.Intn(len(sec))
				for !utf8.RuneStart(sec[pos]) {
					pos--
				}
				sec = sec[:pos] + ins + sec[pos:]
			}
			if r.Intn(3) == 0 {
				sec += "@h" + rnd(4)
			}
			b.WriteString(sec)
			secrets = append(secrets, sec)
			if r.Intn(2) == 0 {
				b.WriteString(newer[r.Intn(len(newer))])
			}
			b.WriteString(seps[r.Intn(len(seps))])
		}
		in := b.String()
		command := r.Intn(2) == 0
		py, native := rdTestReadings(t, in, command)
		tr, org, err := e.RedactT(in, command, true)
		if err != nil || tr != native {
			t.Fatalf("tracked pass on %q: %q %v, untracked %q", in, tr, err, native)
		}
		ir, tro, last := []rune(in), []rune(tr), int32(-1)
		if len(org) != len(tro) {
			t.Fatalf("tracked pass on %q: %d origins for %d runes", in, len(org), len(tro))
		}
		for i, o := range org {
			if o < 0 {
				continue
			}
			if o <= last || ir[o] != tro[i] {
				t.Fatalf("tracked pass on %q: rune %d has origin %d (after %d)", in, i, o, last)
			}
			last = o
		}
		out, why := redact.RedactCredentialsWhy(in, command)
		if why != "" {
			if why != redact.RdRefuseDisagree {
				t.Fatalf("%q refused with %q", in, why)
			}
			refused++
			continue
		}
		for _, s := range secrets {
			if w := rdLeakedWindow(out, []string{py, native}, s); w != "" {
				t.Errorf("LEAK %q, command=%v\n in  %q\n py  %q\n go  %q\n out %q", w, command, in, py, native, out)
			}
		}
	}
	t.Logf("%d runs, %d refused (%s)", runs, refused, unicodeDisagreePct(refused, runs))
}

func unicodeDisagreePct(n, of int) string {
	return strconv.FormatFloat(100*float64(n)/float64(of), 'f', 1, 64) + "%"
}

// TestRedactNoNewerLetterUnchanged: text without a newer letter takes the one
// Go-table pass, and the tracked pass gives the same text.
func TestRedactNoNewerLetterUnchanged(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	e, err := redact.RdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	for _, command := range []bool{false, true} {
		fams := rdMaskFamilies
		if command {
			fams = append(append(fams[:0:0], fams...), rdMaskCommandFamilies...)
		}
		for _, c := range fams {
			in := "x " + c.text + " [CREDENTIAL REDACTED: Bearer abcdefghijklmnop1234] é"
			want, err := e.Redact(in, command)
			if err != nil {
				t.Fatal(err)
			}
			if got := rdMust(t, in, command); got != want {
				t.Errorf("redact(%q) = %q, want %q", in, got, want)
			}
			if tr, _, err := e.RedactT(in, command, true); err != nil || tr != want {
				t.Errorf("tracked redact(%q) = %q %v, want %q", in, tr, err, want)
			}
		}
	}
}

// TestRedactDottedCapitalI: U+0130 (whose Python lowercase is two characters)
// keeps the assignment search aligned with the text, and, as in Python (which
// then searches the keywords with re.I), lets U+017F stand for "s" and U+0131
// for "i" in a keyword. Without U+0130 Python's str.find path does not.
func TestRedactDottedCapitalI(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	const ph = "[CREDENTIAL REDACTED: Secret assignment]"
	for in, want := range map[string]string{
		"İİİ token=FAKEtokVal7 İ":         "İİİ token=" + ph + " İ",
		"İ paſſword=FAKEsecretVal9":       "İ paſſword=" + ph,
		"İ credentıal: FAKEsecretVal9":    "İ credentıal: " + ph,
		"credentİal=FAKEsecretVal9":       "credentİal=" + ph,
		"İstanbul api_key=FAKEkeyVal5 ok": "İstanbul api_key=" + ph + " ok",
		"paſſword=FAKEsecretVal9":         "paſſword=FAKEsecretVal9",
	} {
		if got := rdMust(t, in, false); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// TestRedactNewerLetterPassThrough: text with newer letters and no secret
// comes back byte for byte.
func TestRedactNewerLetterPassThrough(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	benign := "Garay \U00010D50\U00010D70 Sunuwar \U00011BC0 digits \U00010D40\U00010D41 rams Ɤ, " +
		"café 世界 \U0001F389, the token count is 500, key: 5, Ɤbearer of news,\n" +
		"https://example.com/list?page=2Ɤ and \U000F0000 private use \U00011DB0"
	for _, command := range []bool{false, true} {
		if got := rdMust(t, benign, command); got != benign {
			t.Errorf("command=%v: benign text changed:\n got %q\nwant %q", command, got, benign)
		}
	}
}

// TestRedactNewerLetterSpans: the redaction replaces exactly the secret, with
// multi-byte text (and private-use code points the mask must avoid) before it.
func TestRedactNewerLetterSpans(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	pre := "Привет, 世界 \U0001F389 é \U000F0000\U000F0001Ɤ"
	post := "\U00010D50 конец ✓ Ɤ\U000F0002"
	ghp := "ghp_" + strings.Repeat("Q", 36)
	for in, want := range map[string]string{
		pre + "Bearer abcdefghijklmnop1234" + post: pre + "[CREDENTIAL REDACTED: Bearer token]" + post,
		pre + ghp + post: pre + "[CREDENTIAL REDACTED: GitHub PAT classic]" + post,
		pre + " " + ghp + " mid\U00011BC0Bearer abcdefghijklmnop1234" + post: pre + " [CREDENTIAL REDACTED: GitHub PAT classic] mid\U00011BC0[CREDENTIAL REDACTED: Bearer token]" + post,
		pre + "[CREDENTIAL REDACTED: xꟋy] " + ghp + post:                     pre + "[CREDENTIAL REDACTED: xꟋy] [CREDENTIAL REDACTED: GitHub PAT classic]" + post,
	} {
		if got := rdMust(t, in, false); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

// TestRedactRefusalReasons: invalid UTF-8 is still refused (fail closed), and
// the refusal says why.
func TestRedactRefusalReasons(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(redact.RdCustomReset)
	for _, s := range []string{"a\xffb token=x", "Ɤ\xfe Bearer abcdefghijklmnop1234", "\xed\xa0\x80"} {
		if out, why := redact.RedactCredentialsWhy(s, false); why != redact.RdRefuseUTF8 || out != "" {
			t.Errorf("redactCredentialsWhy(%q) = %q, %q; want refusal %q", s, out, why, redact.RdRefuseUTF8)
		}
		if _, ok := redact.RedactCredentials(s, false); ok {
			t.Errorf("redactCredentials(%q) ok=true", s)
		}
		if got := redact.RdRefusalTag(); got != "redact:"+redact.RdRefuseUTF8 {
			t.Errorf("rdRefusalTag() = %q", got)
		}
	}
	if _, why := redact.RdRedactForCutWhy("a\xffb", redact.RdNoCut, redact.RdCutMargin, nil); why != "the redactor refused ("+redact.RdRefuseUTF8+")" {
		t.Errorf("rdRedactForCutWhy reason = %q", why)
	}
}

// TestRdMaskBijection: distinct newer letters get distinct private-use code
// points that were not in the text or the labels, and map back exactly.
func TestRdMaskBijection(t *testing.T) {
	s := "\U000F0000aꟋ\U00010D50Ɤ\U000F0001\U00010D40"
	masked, back, err := redact.RdMask(s, []string{"\U000F0002 label"})
	if err != nil {
		t.Fatal(err)
	}
	ms, orig := []rune(masked), []rune(s)
	if len(ms) != len(orig) || len(back) != 3 {
		t.Fatalf("masked %q back %v", masked, back)
	}
	for i, r := range ms {
		o, swapped := back[r]
		switch {
		case swapped && (o != orig[i] || r < 0xF0003):
			t.Errorf("rune %d: %U for %U", i, r, orig[i])
		case !swapped && r != orig[i]:
			t.Errorf("rune %d changed: %U -> %U", i, orig[i], r)
		}
		if redact.RdHasNewer(string(r)) {
			t.Errorf("rune %d still newer: %U", i, r)
		}
	}
}

// TestRdCustomNewerLetters: a custom label may hold a newer letter, and a
// custom pattern bounded by \b catches a value glued to one, also on the
// cut path (redact_for_cut runs custom patterns over the whole text first).
func TestRdCustomNewerLetters(t *testing.T) {
	home := rdIsolateHome(t)
	claude := filepath.Join(home, ".claude")
	t.Cleanup(redact.RdCustomReset)
	rdSeedPatterns(t, claude, `{"patterns": [{"regex": "\\bMYCO-[0-9]{8}\\b", "label": "Ɤ id"}]}`, "")
	if st, why := redact.RdCustomLoad(); why != "" || len(st.Patterns) != 1 {
		t.Fatalf("load: why=%q", why)
	}
	in := "xꟋMYCO-12345678\U00010D50y"
	if got, want := rdMust(t, in, false), "xꟋ[CREDENTIAL REDACTED: Ɤ id]\U00010D50y"; got != want {
		t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
	}
	long := strings.Repeat("filler words here ", 4) + in + " and " + strings.Repeat("more text ", 10)
	out, why := redact.RdRedactForCutWhy(long, 20, 10, nil)
	if why != "" || strings.Contains(out, "12345678") {
		t.Errorf("rdRedactForCutWhy: %q %q", out, why)
	}
}
