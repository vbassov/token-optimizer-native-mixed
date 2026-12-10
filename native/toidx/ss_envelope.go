package main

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
)

const ssEvent = "SessionStart"

// ssSanitize is _sanitize_hook_output_payload(obj, event): ok=false for None.
func ssSanitize(obj jsonObj) (jsonObj, bool) {
	out := jsonObj{}
	for _, key := range []string{"continue", "stopReason", "suppressOutput", "systemMessage"} {
		v, has := jsonObjGet(obj, key)
		if !has {
			continue
		}
		switch key {
		case "continue", "suppressOutput":
			if b, isBool := v.(bool); isBool {
				out = jsonObjSet(out, key, b)
			}
		default:
			if s, isStr := v.(string); isStr {
				out = jsonObjSet(out, key, s)
			}
		}
	}
	if hso, isObj := ptQGet(obj, "hookSpecificOutput", nil).(jsonObj); isObj {
		clean := jsonObj{{"hookEventName", ssEvent}}
		if ctx, isStr := ptQGet(hso, "additionalContext", nil).(string); isStr && stripSpace(ctx) != "" {
			clean = jsonObjSet(clean, "additionalContext", ctx)
		}
		out = jsonObjSet(out, "hookSpecificOutput", clean)
	}
	return out, len(out) > 0
}

// ssCollapse is _collapse_hook_stdout(text, "SessionStart"): ok=false for None
// (nothing to print).
func ssCollapse(text string) (jsonObj, bool) {
	text = stripSpace(text)
	if text == "" {
		return nil, false
	}
	whole, err := jsonLoads(text)
	if err == errPyJSONUnsure {
		ptQFail("hook stdout JSON this port cannot judge")
	}
	if err == nil {
		if obj, isObj := whole.(jsonObj); isObj {
			return ssSanitize(obj)
		}
	}

	var plain, systemMessages, contexts []string
	carried := jsonObj{}
	flush := func() {
		if t := stripSpace(strings.Join(plain, "\n")); t != "" {
			contexts = append(contexts, t)
		}
		plain = nil
	}
	for _, line := range splitLines(text) {
		stripped := stripSpace(line)
		if stripped == "" {
			continue
		}
		var obj jsonObj
		if stripped[0] == '{' || stripped[0] == '[' {
			v, err := jsonLoads(stripped)
			if err == errPyJSONUnsure {
				ptQFail("hook stdout JSON this port cannot judge")
			}
			if o, isObj := v.(jsonObj); err == nil && isObj {
				obj = o
			}
		}
		if obj == nil {
			plain = append(plain, line)
			continue
		}
		flush()
		if msg, isStr := ptQGet(obj, "systemMessage", nil).(string); isStr && stripSpace(msg) != "" {
			systemMessages = append(systemMessages, stripSpace(msg))
		}
		if hso, isObj := ptQGet(obj, "hookSpecificOutput", nil).(jsonObj); isObj {
			if ctx, isStr := ptQGet(hso, "additionalContext", nil).(string); isStr && stripSpace(ctx) != "" {
				contexts = append(contexts, stripSpace(ctx))
			}
		}
		for _, key := range []string{"continue", "stopReason", "suppressOutput"} {
			v, has := jsonObjGet(obj, key)
			if !has {
				continue
			}
			if _, done := jsonObjGet(carried, key); done {
				continue
			}
			switch key {
			case "continue", "suppressOutput":
				if b, isBool := v.(bool); isBool {
					carried = append(carried, jsonKV{key, b})
				}
			default:
				if s, isStr := v.(string); isStr {
					carried = append(carried, jsonKV{key, s})
				}
			}
		}
	}
	flush()

	payload := carried
	if len(systemMessages) > 0 {
		payload = append(payload, jsonKV{"systemMessage", strings.Join(systemMessages, "\n\n")})
	}
	if len(contexts) > 0 {
		payload = append(payload, jsonKV{"hookSpecificOutput", jsonObj{
			{"hookEventName", ssEvent},
			{"additionalContext", strings.Join(contexts, "\n\n")},
		}})
	}
	if len(payload) == 0 {
		return nil, false
	}
	if _, has := jsonObjGet(payload, "continue"); !has {
		payload = append(payload, jsonKV{"continue", true})
	}
	return payload, true
}

// ssEnvelope is _emit_session_start_stdout: the parts joined by newlines, then
// printed as one JSON line (print adds "\n"). "" = nothing to print.
func ssEnvelope(parts []string) string {
	var keep []string
	for _, b := range parts {
		if b != "" && stripSpace(b) != "" {
			keep = append(keep, b)
		}
	}
	combined := strings.Join(keep, "\n")
	if stripSpace(combined) == "" {
		return ""
	}
	payload, ok := ssCollapse(combined)
	if !ok {
		return ""
	}
	return jsonDumps(payload, true, false) + "\n"
}
