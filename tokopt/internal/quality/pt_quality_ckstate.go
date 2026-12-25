package quality

// pt_quality_ckstate.go: checkpoint_state.build_task_state and
// result_excerpt (skills/token-optimizer/scripts/checkpoint_state.py), the
// versioned task_state of a session checkpoint (compact_capture). Pure: every
// input is already redacted.

import (
	"slices"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var (
	ptQConstraintRe = pyx.LazyPy(`\b(?:must(?:n['’]t|\s+not)?|never|always|do(?:es)?\s+not|don['’]t|`+
		`should(?:\s+not|n['’]t)?|cannot|can['’]t|won['’]t|shall|required|`+
		`requirement|constraint|forbidden|avoid|only|no\s+more\s+than|`+
		`at\s+most|exactly|without|cap|no|must\s+keep|do\s+not\s+dare)\b`, pyx.ReI)
	ptQAssumptionRe = pyx.LazyPy(`\b(?:i\s+assume|assuming|presumably|probably|i\s+think|i\s+believe|`+
		`might|may\s+be|not\s+sure|unclear|appears\s+to|seems\s+to|guess)\b`, pyx.ReI)
	ptQVerifyRe = pyx.LazyPy(`(?:^|[;&|])\s*(?:env\s+)?(?:[A-Za-z_]\w*=\S+\s+)*`+
		`(?:[^\s;|&]*[/\\])?(?:`+
		`python(?:\d+(?:\.\d+)*)?\s+-m\s+(?:pytest|unittest)|`+
		`pytest|py\.test|ctest|rspec|jest|vitest|mypy|eslint|ruff\s+check|`+
		`(?:npm|pnpm|yarn|bun)\s+(?:test|build|lint|check|run\s+(?:test|build|lint|check))|`+
		`(?:npx|pnpm\s+exec|bunx)\s+(?:jest|vitest|eslint|tsc)|`+
		`cargo\s+(?:test|check|build|clippy)|go\s+(?:test|build|vet)|`+
		`make\s+(?:test|check|build|lint|all)|mvn\s+(?:test|verify|package)|`+
		`gradle\s+(?:test|check|build)|tsc)(?=\s|$)`, pyx.ReI)
	ptQCkFailRe = pyx.LazyPy(`traceback \(most recent call last\)|\bcommand not found\b|`+
		`\bcannot find\b|\b[1-9]\d*\s+failed\b|\bFAILED\b|\berror:\s|`+
		`\bexit(?:ed)?\s+(?:with\s+)?(?:code\s+)?[1-9]`, pyx.ReI)
	ptQCkPassRe = pyx.LazyPy(`\b\d+\s+passed\b|\b0\s+failed\b|\btest result:\s*ok\b|`+
		`^\s*(?:all (?:checks|tests) passed|BUILD SUCCESS(?:FUL)?|Build succeeded)\b|`+
		`^\s*PASS(?:\s|$)|^ok\s+\S+|^OK\s*$|^Found 0 errors\b`, pyx.ReI|pyx.ReM)
	ptQSentenceSplitRe = pyx.LazyPy(`(?<=[.!?])\s+|\n+`, 0)
)

// ptQClip is checkpoint_state._clip(text, limit) for a str.
func ptQClip(s string, limit int) string {
	return pyx.RuneHead(strings.Join(strings.FieldsFunc(s, pyx.IsPySpace), " "), limit)
}

func ptQNorm(s string) string {
	return strings.Join(strings.FieldsFunc(pyx.PyLower(s), pyx.IsPySpace), " ")
}

func ptQSrc(kind string, id any) pyx.Dict {
	if id == nil {
		return pyx.Dict{{K: "kind", V: kind}, {K: "id", V: nil}}
	}
	return pyx.Dict{{K: "kind", V: kind}, {K: "id", V: PtQPyStr(id)}}
}

func ptQSentences(text string) []string {
	var out []string
	for _, s := range pyx.ReSplit(ptQSentenceSplitRe(), text) {
		if t := pyx.StripSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ptQResultExcerpt is checkpoint_state.result_excerpt.
func ptQResultExcerpt(text string) string {
	if pyx.RuneLen(text) <= 2000 {
		return text
	}
	return pyx.RuneHead(text, 500) + "\n…\n" + pyx.RuneTail(text, 1500)
}

// ptQCheckOutcome is _check_outcome(is_error, exit_code=None, text).
func ptQCheckOutcome(isError bool, text string) (string, bool) {
	if isError {
		return "failed", false
	}
	t := pyx.RuneTail(text, 1500)
	fail := len(pyx.ReFindAll(ptQCkFailRe(), t))
	pass := len(pyx.ReFindAll(ptQCkPassRe(), t))
	if fail > 0 && fail >= pass {
		return "failed", false
	}
	if pass > 0 {
		return "completed", true
	}
	return "unknown", false
}

type ptQTextSrc struct {
	text string
	sid  any
}

type ptQToolCall struct{ id, name, target string }

type ptQToolResultObs struct {
	toolUseID string
	isError   bool
	text      string
}

type ptQTodo struct {
	content string
	status  any
}

type ptQChanged struct{ path, op string }

const ptQMaxChanged = 20 // changed_files of one task state

// ptQBuildTaskState is build_task_state(...) with archive_pointers=() (the
// caller sets them afterwards).
func ptQBuildTaskState(userTexts, assistantTexts []ptQTextSrc, calls []ptQToolCall, results []ptQToolResultObs,
	todos []ptQTodo, changed []ptQChanged, objective pyx.Dict) pyx.Dict {
	var users []ptQTextSrc
	for _, u := range userTexts {
		if t := pyx.StripSpace(u.text); t != "" {
			users = append(users, ptQTextSrc{t, u.sid})
		}
	}
	var assistants []ptQTextSrc
	for _, a := range assistantTexts {
		if c := ptQClip(a.text, 500); c != "" {
			assistants = append(assistants, ptQTextSrc{c, a.sid})
		}
	}
	var validCalls []ptQToolCall
	for _, c := range calls {
		if c.id != "" {
			validCalls = append(validCalls, c)
		}
	}
	type todo struct{ text, status string }
	var tds []todo
	for _, t := range todos {
		if c := ptQClip(t.content, 160); c != "" {
			tds = append(tds, todo{c, pyx.PyLower(pyx.StripSpace(PtQPyStr(PtQOr(t.status, ""))))})
		}
	}

	objText := ""
	if objective != nil {
		if s, _ := pyx.DictGetOr(objective, "text", nil).(string); s != "" {
			objText = s
		}
	}
	var objectiveObj any
	var objSource any
	switch {
	case objText != "":
		src := pyx.DictGetOr(objective, "source", nil)
		if !pyx.PtQTruthy(src) {
			src = ptQSrc("user_message", nil)
		}
		objSource = src
		objectiveObj = pyx.Dict{{K: "text", V: ptQClip(objText, 1500)}, {K: "source", V: src}}
	case len(users) > 0:
		objectiveObj = pyx.Dict{{K: "text", V: ptQClip(users[0].text, 1500)}, {K: "source", V: ptQSrc("user_message", users[0].sid)}}
	}

	type cinput struct {
		text   string
		source any
	}
	var cinputs []cinput
	if objText != "" {
		cinputs = append(cinputs, cinput{objText, objSource})
	}
	for _, u := range users {
		cinputs = append(cinputs, cinput{u.text, ptQSrc("user_message", u.sid)})
	}
	constraints := []any{}
	seenC := map[string]bool{}
outer:
	for _, in := range cinputs {
		for _, sent := range ptQSentences(in.text) {
			sent = strings.Join(strings.FieldsFunc(sent, pyx.IsPySpace), " ")
			cue := pyx.ReSearch(ptQConstraintRe(), sent)
			if cue == nil {
				continue
			}
			start := 0
			if cue.RuneIndex+cue.RuneLength > 300 {
				start = max(0, cue.RuneIndex-60)
			}
			prefix := ""
			if start > 0 {
				prefix = "… "
			}
			clip := ptQClip(prefix+pyx.RuneSliceFrom(sent, start), 300)
			key := ptQNorm(clip)
			if seenC[key] {
				continue
			}
			seenC[key] = true
			constraints = append(constraints, pyx.Dict{{K: "text", V: clip}, {K: "source", V: in.source}})
			if len(constraints) >= 8 {
				break outer
			}
		}
	}

	// Open tasks first: the cap drops finished ones before them.
	requirements := []any{}
	var ordered []todo
	for _, done := range []bool{false, true} {
		for _, t := range tds {
			if TaskDone(t.status) == done {
				ordered = append(ordered, t)
			}
		}
	}
	for i, t := range ordered {
		if i >= 20 {
			break
		}
		st := t.status
		if st == "" {
			st = "unknown"
		}
		requirements = append(requirements, pyx.Dict{{K: "text", V: t.text}, {K: "status", V: st}, {K: "source", V: ptQSrc("todo_snapshot", nil)}})
	}

	// results_by_id (exit_code is never set by the extractor: only the
	// first two branches apply).
	type res struct {
		isError bool
		text    string
	}
	byID := map[string]*res{}
	for _, r := range results {
		if r.toolUseID == "" {
			continue
		}
		prev, ok := byID[r.toolUseID]
		if !ok {
			byID[r.toolUseID] = &res{r.isError, r.text}
			continue
		}
		text := r.text
		if text == "" {
			text = prev.text
		}
		byID[r.toolUseID] = &res{r.isError || prev.isError, text}
	}

	type check struct {
		tool, target, outcome string
		explicit              bool
		id                    string
	}
	var checks []check
	succeeded := map[string]bool{}
	start := 0
	if len(validCalls) > 40 {
		start = len(validCalls) - 40
	}
	for _, c := range validCalls[start:] {
		r := byID[c.id]
		isErr, text := false, ""
		if r != nil {
			isErr, text = r.isError, r.text
		}
		outcome, explicit := ptQCheckOutcome(isErr, text)
		target := ptQClip(c.target, 200)
		checks = append(checks, check{ptQClip(c.name, 60), target, outcome, explicit, c.id})
		if outcome == "completed" {
			succeeded[ptQNorm(c.name+" "+target)] = true
			succeeded[ptQNorm(target)] = true
		}
	}
	if len(checks) > 15 {
		checks = checks[len(checks)-15:]
	}
	checksOut := []any{}
	for _, c := range checks {
		checksOut = append(checksOut, pyx.Dict{{K: "tool", V: c.tool}, {K: "target", V: c.target}, {K: "outcome", V: c.outcome},
			{K: "explicit_success", V: c.explicit}, {K: "source_id", V: c.id}, {K: "source", V: ptQSrc("tool_result", c.id)}})
	}

	facts := []any{}
	seenF := map[string]bool{}
	for _, c := range checks {
		if c.outcome != "completed" || !c.explicit || pyx.ReSearch(ptQVerifyRe(), c.target) == nil {
			continue
		}
		label := c.target
		if label == "" {
			label = c.tool
		}
		text := ptQClip(c.tool+": "+label+" — passed", 300)
		key := ptQNorm(text)
		if seenF[key] {
			continue
		}
		seenF[key] = true
		facts = append(facts, pyx.Dict{{K: "text", V: text}, {K: "source", V: ptQSrc("tool_result", c.id)}})
		if len(facts) >= 8 {
			break
		}
	}

	dead := []any{}
	seenD := map[string]bool{}
	for _, c := range slices.Backward(checks) {
		if c.outcome != "failed" {
			continue
		}
		tn, tt := ptQNorm(c.tool+" "+c.target), ptQNorm(c.target)
		if succeeded[tn] || (tt != "" && succeeded[tt]) {
			continue
		}
		text := ptQClip("failed: "+c.tool+" "+c.target, 300)
		key := ptQNorm(text)
		if seenD[key] {
			continue
		}
		seenD[key] = true
		dead = append(dead, pyx.Dict{{K: "text", V: text}, {K: "tool", V: c.tool}, {K: "target", V: c.target}, {K: "source", V: ptQSrc("tool_result", c.id)}})
		if len(dead) >= 8 { // the latest ones
			break
		}
	}
	slices.Reverse(dead)

	assumptions := []any{}
	seenA := map[string]bool{}
assume:
	for _, a := range assistants {
		for _, sent := range ptQSentences(a.text) {
			if pyx.ReSearch(ptQAssumptionRe(), sent) == nil {
				continue
			}
			clip := ptQClip(sent, 300)
			key := ptQNorm(clip)
			if seenA[key] {
				continue
			}
			seenA[key] = true
			assumptions = append(assumptions, pyx.Dict{{K: "text", V: clip}, {K: "source", V: ptQSrc("assistant_message", a.sid)}})
			if len(assumptions) >= 8 {
				break assume
			}
		}
	}

	changedOut := []any{}
	for i, c := range changed {
		if i >= ptQMaxChanged {
			break
		}
		p := ptQClip(c.path, 400)
		if p == "" {
			continue
		}
		op := ptQClip(c.op, 40)
		if op == "" {
			op = "modified"
		}
		changedOut = append(changedOut, pyx.Dict{{K: "path", V: p}, {K: "op", V: op}, {K: "source", V: ptQSrc("tool_use", nil)}})
	}

	var next any
	for _, wanted := range []map[string]bool{
		{"in_progress": true, "in-progress": true, "in progress": true},
		{"pending": true, "todo": true, "open": true},
	} {
		for _, r := range requirements {
			ro := r.(pyx.Dict)
			st, _ := pyx.DictGetOr(ro, "status", "").(string)
			if wanted[pyx.PyLower(st)] {
				next = pyx.Dict{{K: "text", V: ptQClip(pyx.DictGetOr(ro, "text", "").(string), 300)}, {K: "basis", V: "requirements"},
					{K: "source", V: pyx.DictGetOr(ro, "source", nil)}}
				break
			}
		}
		if next != nil {
			break
		}
	}
	if next == nil && len(assistants) > 0 {
		last := assistants[len(assistants)-1]
		next = pyx.Dict{{K: "text", V: ptQClip(last.text, 300)}, {K: "basis", V: "assistant_statement"},
			{K: "source", V: ptQSrc("assistant_message", last.sid)}}
	}

	var done any
	if len(tds) > 0 {
		if !slices.ContainsFunc(tds, func(t todo) bool { return !TaskDone(t.status) }) {
			done = pyx.Dict{{K: "text", V: "all " + pyx.Itoa64(int64(len(tds))) + " tracked requirements marked completed"},
				{K: "basis", V: "todo_snapshot"}, {K: "source", V: ptQSrc("todo_snapshot", nil)}}
		}
	}

	unknown := []any{}
	if objectiveObj == nil {
		unknown = append(unknown, "objective")
	}
	if len(cinputs) == 0 {
		unknown = append(unknown, "user_constraints")
	}
	if len(tds) == 0 {
		unknown = append(unknown, "requirements")
	}
	if next == nil {
		unknown = append(unknown, "next_action")
	}
	if done == nil {
		unknown = append(unknown, "done_condition")
	}
	if len(assumptions) == 0 {
		unknown = append(unknown, "assumptions")
	}
	return pyx.Dict{{K: "version", V: int64(2)}, {K: "objective", V: objectiveObj}, {K: "user_constraints", V: constraints},
		{K: "requirements", V: requirements}, {K: "verified_facts", V: facts}, {K: "assumptions", V: assumptions},
		{K: "changed_files", V: changedOut}, {K: "checks", V: checksOut}, {K: "dead_ends", V: dead}, {K: "next_action", V: next},
		{K: "done_condition", V: done}, {K: "archive_pointers", V: []any{}}, {K: "unknown_fields", V: unknown}}
}
