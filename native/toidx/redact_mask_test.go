package main

import (
	"path/filepath"
	"strings"
	"testing"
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
		if !pyreVersionRiskyRune(r) {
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
	t.Cleanup(rdCustomReset)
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
	e, err := rdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []string{"ꟋBearer abcdefghijklmnop1234Ɤ", "\U00010D50mysql -u root -pS3cretPass"} {
		if out, err := e.redact(in, false); err != nil || out != in {
			t.Errorf("Go-table pass alone on %q: %q %v (the test no longer shows the gap)", in, out, err)
		}
	}
	for _, in := range []string{"\U00011BC0--token FlagFAKEtoken5", "\U00011BC0echo PipedFAKEsecret77 | x"} {
		if out, err := e.redact(in, true); err != nil || out != in {
			t.Errorf("Go-table pass alone on %q: %q %v", in, out, err)
		}
	}
}

// TestRedactNewerLetterNeverLess: what the Go-table pass redacts stays
// redacted (here a value a non-word reading would exclude as a number).
func TestRedactNewerLetterNeverLess(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(rdCustomReset)
	for _, in := range []string{"password=1234Ɤabcdef", "user\U00010D70name:pw1234@host.example.com"} {
		e, _ := rdEngineGet()
		native, err := e.redact(in, true)
		if err != nil {
			t.Fatal(err)
		}
		if got := rdMust(t, in, true); got != native {
			t.Errorf("redact(%q) = %q, want at least the Go-table result %q", in, got, native)
		}
	}
	if got := rdMust(t, "password=1234Ɤabcdef", false); strings.Contains(got, "1234") {
		t.Errorf("numeric-looking value glued to a newer letter survived: %q", got)
	}
}

// TestRedactNewerLetterPassThrough: text with newer letters and no secret
// comes back byte for byte.
func TestRedactNewerLetterPassThrough(t *testing.T) {
	rdIsolateHome(t)
	t.Cleanup(rdCustomReset)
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
	t.Cleanup(rdCustomReset)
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
	t.Cleanup(rdCustomReset)
	for _, s := range []string{"a\xffb token=x", "Ɤ\xfe Bearer abcdefghijklmnop1234", "\xed\xa0\x80"} {
		if out, why := redactCredentialsWhy(s, false); why != rdRefuseUTF8 || out != "" {
			t.Errorf("redactCredentialsWhy(%q) = %q, %q; want refusal %q", s, out, why, rdRefuseUTF8)
		}
		if _, ok := redactCredentials(s, false); ok {
			t.Errorf("redactCredentials(%q) ok=true", s)
		}
		if got := rdRefusalTag(); got != "redact:"+rdRefuseUTF8 {
			t.Errorf("rdRefusalTag() = %q", got)
		}
	}
	if _, why := rdRedactForCutWhy("a\xffb", rdNoCut, rdCutMargin, nil); why != "the redactor refused ("+rdRefuseUTF8+")" {
		t.Errorf("rdRedactForCutWhy reason = %q", why)
	}
}

// TestRdMaskBijection: distinct newer letters get distinct private-use code
// points that were not in the text or the labels, and map back exactly.
func TestRdMaskBijection(t *testing.T) {
	s := "\U000F0000aꟋ\U00010D50Ɤ\U000F0001\U00010D40"
	masked, back, err := rdMask(s, []string{"\U000F0002 label"})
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
		if rdHasNewer(string(r)) {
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
	t.Cleanup(rdCustomReset)
	rdSeedPatterns(t, claude, `{"patterns": [{"regex": "\\bMYCO-[0-9]{8}\\b", "label": "Ɤ id"}]}`, "")
	if st, why := rdCustomLoad(); why != "" || len(st.patterns) != 1 {
		t.Fatalf("load: why=%q", why)
	}
	in := "xꟋMYCO-12345678\U00010D50y"
	if got, want := rdMust(t, in, false), "xꟋ[CREDENTIAL REDACTED: Ɤ id]\U00010D50y"; got != want {
		t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
	}
	long := strings.Repeat("filler words here ", 4) + in + " and " + strings.Repeat("more text ", 10)
	out, why := rdRedactForCutWhy(long, 20, 10, nil)
	if why != "" || strings.Contains(out, "12345678") {
		t.Errorf("rdRedactForCutWhy: %q %q", out, why)
	}
}
