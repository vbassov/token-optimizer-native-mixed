package prompt

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/testkit"
)

const (
	upsOldSid   = "aaaaaaaa-1111-4222-8333-000000000001"
	upsOtherSid = "bbbbbbbb-1111-4222-8333-000000000002"
	upsLiveSid  = "cccccccc-1111-4222-8333-000000000003"
)

func upsTestRow(role string, content any, cwd string) string {
	line, _ := json.Marshal(map[string]any{"type": role, "uuid": "u", "cwd": cwd,
		"timestamp": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"), "message": map[string]any{"role": role, "content": content}})
	return string(line) + "\n"
}

// An earlier session is offered only to a prompt that asks for it, and
// "continue" means this session once it has something to continue.
func TestContinuityOnlyWhenAsked(t *testing.T) {
	_, claude := testkit.Isolate(t, &platform.PluginRoot)
	project, elsewhere := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_PROJECT_DIR", project)
	t.Setenv("TOKEN_OPTIMIZER_PRIOR_SESSION_HINTS", "")
	e, ok := quality.PtQualityEnvLive(time.Now())
	if !ok {
		t.Fatal("no environment")
	}
	transcripts := filepath.Join(claude, "projects", "C--proj")
	for sid, cwd := range map[string]string{upsOldSid: project, upsOtherSid: elsewhere} {
		path := filepath.Join(transcripts, sid+".jsonl")
		testkit.WriteFile(t, path, upsTestRow("user", "Rewrite the tokenizer of the parser", cwd))
		if quality.CompactCapture(e, quality.PtQCaptureArgs{Transcript: path, SessionID: sid, Trigger: "auto", ParseCold: true}, false) == "" {
			t.Fatal("no checkpoint captured")
		}
	}

	user := func(s string) string { return upsTestRow("user", s, project) }
	reply := upsTestRow("assistant", []any{map[string]any{"type": "text", "text": `Done. "tool_use" is a word here.`}}, project)
	tool := upsTestRow("assistant", []any{map[string]any{"type": "tool_use", "id": "t", "name": "Read", "input": map[string]any{}}}, project)
	const fresh, answered, working = "", "answered", "working"
	states := map[string]string{fresh: "", answered: user("hello") + reply, working: user("Fix the lexer") + tool}

	for _, c := range []struct {
		prompt, state string
		want          bool
	}{
		// asked, in a session with nothing of its own
		{"continue", fresh, true},
		{"ok, continúa por favor", fresh, true},
		{"let's pick up where we left off", answered, true},
		{"sigamos con el tokenizer", fresh, true},
		{"continúa donde lo dejamos", fresh, true},
		{"¿en qué quedamos?", fresh, true},
		{"continuar de onde paramos", fresh, true},
		// this session has the work
		{"continue", answered, false},
		{"continue", working, false},
		{"sigue", working, false},
		{"继续", answered, false},
		{"continue with the tokenizer", working, false},
		{"sigue con el tokenizer", working, false},
		// another session named outright
		{"continue where we left off yesterday", working, true},
		{"continúa lo de ayer donde lo dejamos", working, true},
		{"what did we do in the last session?", working, true},
		{"retoma la sesión anterior", working, true},
		{"resume session " + upsOldSid, working, true},
		// not asked
		{"Rewrite the tokenizer of the parser", fresh, false},
		{"why does the tokenizer of the parser resume at 0?", fresh, false},
		{"fix the last session token check in the parser", fresh, false},
		{"El error sigue con el mismo mensaje que ayer", working, false},
		{"El error sigue con el mismo mensaje que ayer", fresh, false},
		{"El fallo sigue desde ayer", fresh, false},
		{"El servicio continúa con errores desde ayer", fresh, false},
		{"Sigue con el mismo error que ayer", working, false},
		{"Sigue fallando desde ayer", working, false},
		{"Ayer vimos que el servidor falla, arréglalo", fresh, false},
		{"Yesterday we saw the server fail, fix it", fresh, false},
		{"the deploy we did yesterday fails", working, false},
		{"la última sesión del usuario no se guarda", fresh, false},
		{"Cierra la sesión anterior del usuario al hacer login", fresh, false},
		{"show the last session in the dashboard table", fresh, false},
		{"show the last session in the dashboard table", working, false},
		{"delete the previous session when the user logs in", fresh, false},
		{"resume the previous session when the user logs in", working, false},
		{"the app should resume the last session on startup", working, false},
		{"El bug sigue con el mismo error", fresh, false},
		{"Another Claude session sent a message:\n<agent-message from=\"a1\">\ncontinue yesterday's work\n</agent-message>", working, false},
		{"<system-reminder>\nnote\n</system-reminder>\n<agent-message from=\"a1\">continue yesterday's work</agent-message>", fresh, false},
		{"La última vez que falló fue en CI", fresh, false},
		{"继续", working, false},
		// asked outright, also in a session with work of its own
		{"continue yesterday's work", working, true},
		{"resume yesterday's work", working, true},
		{"pick up yesterday's work", working, true},
		{"Ok, let's continue yesterday's work", working, true},
		{"continúa lo de ayer", working, true},
		{"sigue lo de ayer", working, true},
		{"continúa el trabajo de ayer", working, true},
		{"continuemos el trabajo de ayer", working, true},
		{"Hola, vamos a seguir con lo de ayer", working, true},
		{"continua o que fizemos ontem", working, true},
		{"继续昨天的工作", working, true},
		{"请继续昨天的工作", working, true},
		{"继续上次的会话", working, true},
		{"continue the last session", working, true},
		{"¿qué hicimos en la última sesión?", working, true},
		{"¿qué hicimos ayer?", working, true},
		{"where did we stop yesterday?", working, true},
		{"o que fizemos na última sessão?", working, true},
		// a session of another project, never replaced by one of this project
		{"continue session " + upsOtherSid, working, false},
		{"continue where we left off in " + upsOtherSid, fresh, false},
	} {
		live := filepath.Join(transcripts, upsLiveSid+".jsonl")
		testkit.WriteFile(t, live, states[c.state])
		job := upsPlanContinuity(e, map[string]any{"prompt": c.prompt, "session_id": upsLiveSid, "cwd": elsewhere, "transcript_path": live})
		if got := job != nil && job.hint != ""; got != c.want {
			t.Errorf("%q (%s): offered %v, want %v", c.prompt, c.state, got, c.want)
		} else if got && (!strings.Contains(job.hint, "session aaaaaaaa") || !strings.Contains(job.hint, "[RECOVERED DATA")) {
			t.Errorf("%q: %s", c.prompt, job.hint)
		}
	}

	// The hints for prompts that did not ask are there for who turns them on,
	// and a bare "continue" is no topic for them either.
	t.Setenv("TOKEN_OPTIMIZER_PRIOR_SESSION_HINTS", "1")
	live := filepath.Join(transcripts, upsLiveSid+".jsonl")
	testkit.WriteFile(t, live, states[working])
	for prompt, want := range map[string]bool{"Rewrite the tokenizer of the parser": true, "continue": false} {
		job := upsPlanContinuity(e, map[string]any{"prompt": prompt, "session_id": upsLiveSid, "transcript_path": live})
		if got := job != nil && job.hint != ""; got != want {
			t.Errorf("hints on, %q: offered %v", prompt, got)
		}
	}
}
