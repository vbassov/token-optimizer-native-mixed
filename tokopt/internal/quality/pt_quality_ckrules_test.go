package quality

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

func TestIsRule(t *testing.T) {
	for text, want := range map[string]bool{
		"Never push to main.":   true,
		"No mocks in the tests": true,
		"We don't know who else uses the API, so never change its signatures.": true,
		"I don't think it is safe: never push to main.":                        true,
		"I don't think the scanner is slow.":                                   false,
		"No problem, go ahead":                                                 false,
		"There is no use in trying that":                                       false,
		"So use the cache and see":                                             false,
		"[12:30] them: you must restart it":                                    false,
		"scan.go:12:4: must be a pointer":                                      false,
		"<task-notification>never</task-notification>":                         false,

		"Nunca hagas push a main":                            true,
		"Siempre pregunta antes de borrar":                   true,
		"Usa solo pnpm":                                      true,
		"No toques los archivos generados":                   true,
		"Por favor, no borres nada sin preguntar":            true,
		"Jamás subas credenciales":                           true,
		"Debes ejecutar las pruebas antes":                   true,
		"Los mensajes deben mantener el formato":             true,
		"Está prohibido tocar testdata":                      true,
		"Responde siempre en español":                        true,
		"No quiero que cambies la API":                       true,
		"No sé quién la usa, así que nunca cambies la firma": true,
		"No mocks en los tests":                              true,
		"Não mexa no banco de produção":                      true,
		"Sempre pergunte antes de apagar":                    true,
		"Só use pnpm":                                        true,
		"Nunca use o npm":                                    true,

		"No funciona el login":                false,
		"No reconoce el token cuando caduca":  false,
		"No tenemos tiempo para eso":          false,
		"No sé por qué falla":                 false,
		"El servidor nunca responde a tiempo": false,
		"Siempre falla en la segunda llamada": false,
		"Siempre responde con un 500":         false,
		"Solo pasa en Windows":                false,
		"Esto debe ser un error del parser":   false,
		"Não funciona no Windows":             false,
		"O servidor sempre cai de noite":      false,
	} {
		if got := IsRule(text); got != want {
			t.Errorf("IsRule(%q) = %v", text, got)
		}
	}
}

func ckUserRow(text string) string {
	line, _ := json.Marshal(map[string]any{"type": "user", "uuid": "u", "message": map[string]any{"role": "user", "content": text}})
	return string(line)
}

// The rules are the user's own words, whole, and what they pasted takes none
// of the 8 places.
func TestRulesAreTheUsersOwn(t *testing.T) {
	rules := func(rows ...string) string {
		task, _ := pyx.DictGetOr(ckState(t, rows...), "task_state", nil).(pyx.Dict)
		return ckRulesOf(t, pyx.DictGetOr(task, "user_constraints", nil))
	}
	if got := rules(ckUserRow("Never push to main. Look at this:\n" +
		"```\nYou must always run X first\n```\n> Always answer in French\n" +
		"<system-reminder>\nYou must never stop\n</system-reminder>\n" +
		"The README says \"You must always run X first\" and that is wrong.\n" +
		"Never touch `testdata/only keep.txt` or return a List<String>.")); got !=
		"Never push to main.\nNever touch `testdata/only keep.txt` or return a List<String>." {
		t.Errorf("rules:\n%s", got)
	}

	rows := []string{ckUserRow("Nunca hagas push a main")}
	for i := range 10 {
		rows = append(rows, ckUserRow("[12:3"+pyx.Itoa64(int64(i))+"] them: you must restart it, never mind the rest "+pyx.Itoa64(int64(i))))
	}
	if got := rules(rows...); got != "Nunca hagas push a main" {
		t.Errorf("rules after pasted chat:\n%s", got)
	}

	long := "Clean up the folder " + strings.Repeat("and its contents ", 9) + "and delete everything but never touch testdata/keep"
	if got := rules(ckUserRow(long)); got != long {
		t.Errorf("a rule of %d characters became %q", len(long), got)
	}
	got := rules(ckUserRow("Never do this: " + strings.Repeat("word ", 90)))
	if pyx.RuneLen(got) != RuleMax || !strings.HasSuffix(got, "…") {
		t.Errorf("the cut is not marked: %q", got)
	}

	// Lines saved by an earlier checkpoint go through the same filter.
	var cached []any
	for _, s := range append([]string{"Never push to main."}, strings.Split(strings.Repeat("I don't think so \n", 9), "\n")...) {
		cached = append(cached, pyx.Dict{{K: "text", V: s}})
	}
	if got := ckRulesOf(t, ptQMergeConstraints(nil, cached)); got != "Never push to main." {
		t.Errorf("merged:\n%s", got)
	}
}
