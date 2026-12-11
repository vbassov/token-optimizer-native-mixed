package sessionstart

// ss_envelope.go: the stdout envelope of the SessionStart runner
// (_measure/continuity.py _collapse_hook_stdout / _emit_hook_stdout_envelope
// with event "SessionStart"). sessionstart_runner._envelope_event always
// resolves to "SessionStart" (it returns the payload's event only when that
// already equals "SessionStart"), so the event name is a constant here.
//
// The folding rules are the UserPromptSubmit ones (ups_envelope.go); this copy
// keeps the two hooks independent of each other.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const Event = "SessionStart"

// ssSanitize is _sanitize_hook_output_payload(obj, event): ok=false for None.
func ssSanitize(obj pyx.Dict) (pyx.Dict, bool) {
	out := pyx.Dict{}
	for _, key := range []string{"continue", "stopReason", "suppressOutput", "systemMessage"} {
		v, has := pyx.DictGet(obj, key)
		if !has {
			continue
		}
		switch key {
		case "continue", "suppressOutput":
			if b, isBool := v.(bool); isBool {
				out = quality.JsonObjSet(out, key, b)
			}
		default:
			if s, isStr := v.(string); isStr {
				out = quality.JsonObjSet(out, key, s)
			}
		}
	}
	if hso, isObj := pyx.DictGetOr(obj, "hookSpecificOutput", nil).(pyx.Dict); isObj {
		clean := pyx.Dict{{K: "hookEventName", V: Event}}
		if ctx, isStr := pyx.DictGetOr(hso, "additionalContext", nil).(string); isStr && pyx.StripSpace(ctx) != "" {
			clean = quality.JsonObjSet(clean, "additionalContext", ctx)
		}
		out = quality.JsonObjSet(out, "hookSpecificOutput", clean)
	}
	return out, len(out) > 0
}

// Collapse is _collapse_hook_stdout(text, "SessionStart"): ok=false for None
// (nothing to print).
func Collapse(text string) (pyx.Dict, bool) {
	text = pyx.StripSpace(text)
	if text == "" {
		return nil, false
	}
	whole, err := pyx.Loads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.Fail("hook stdout JSON this port cannot judge")
	}
	if err == nil {
		if obj, isObj := whole.(pyx.Dict); isObj {
			return ssSanitize(obj)
		}
	}

	var plain, systemMessages, contexts []string
	carried := pyx.Dict{}
	flush := func() {
		if t := pyx.StripSpace(strings.Join(plain, "\n")); t != "" {
			contexts = append(contexts, t)
		}
		plain = nil
	}
	for _, line := range pyx.SplitLines(text) {
		stripped := pyx.StripSpace(line)
		if stripped == "" {
			continue
		}
		var obj pyx.Dict
		if stripped[0] == '{' || stripped[0] == '[' {
			v, err := pyx.Loads(stripped)
			if err == pyx.ErrPyJSONUnsure {
				pyx.Fail("hook stdout JSON this port cannot judge")
			}
			if o, isObj := v.(pyx.Dict); err == nil && isObj {
				obj = o
			}
		}
		if obj == nil {
			plain = append(plain, line)
			continue
		}
		flush()
		if msg, isStr := pyx.DictGetOr(obj, "systemMessage", nil).(string); isStr && pyx.StripSpace(msg) != "" {
			systemMessages = append(systemMessages, pyx.StripSpace(msg))
		}
		if hso, isObj := pyx.DictGetOr(obj, "hookSpecificOutput", nil).(pyx.Dict); isObj {
			if ctx, isStr := pyx.DictGetOr(hso, "additionalContext", nil).(string); isStr && pyx.StripSpace(ctx) != "" {
				contexts = append(contexts, pyx.StripSpace(ctx))
			}
		}
		for _, key := range []string{"continue", "stopReason", "suppressOutput"} {
			v, has := pyx.DictGet(obj, key)
			if !has {
				continue
			}
			if _, done := pyx.DictGet(carried, key); done {
				continue
			}
			switch key {
			case "continue", "suppressOutput":
				if b, isBool := v.(bool); isBool {
					carried = append(carried, pyx.DictItem{K: key, V: b})
				}
			default:
				if s, isStr := v.(string); isStr {
					carried = append(carried, pyx.DictItem{K: key, V: s})
				}
			}
		}
	}
	flush()

	payload := carried
	if len(systemMessages) > 0 {
		payload = append(payload, pyx.DictItem{K: "systemMessage", V: strings.Join(systemMessages, "\n\n")})
	}
	if len(contexts) > 0 {
		payload = append(payload, pyx.DictItem{K: "hookSpecificOutput", V: pyx.Dict{
			{K: "hookEventName", V: Event},
			{K: "additionalContext", V: strings.Join(contexts, "\n\n")},
		}})
	}
	if len(payload) == 0 {
		return nil, false
	}
	if _, has := pyx.DictGet(payload, "continue"); !has {
		payload = append(payload, pyx.DictItem{K: "continue", V: true})
	}
	return payload, true
}

// ssEnvelope is _emit_session_start_stdout: the parts joined by newlines, then
// printed as one JSON line (print adds "\n"). "" = nothing to print.
func ssEnvelope(parts []string) string {
	var keep []string
	for _, b := range parts {
		if b != "" && pyx.StripSpace(b) != "" {
			keep = append(keep, b)
		}
	}
	combined := strings.Join(keep, "\n")
	if pyx.StripSpace(combined) == "" {
		return ""
	}
	payload, ok := Collapse(combined)
	if !ok {
		return ""
	}
	return pyx.Dumps(payload, true, false) + "\n"
}
