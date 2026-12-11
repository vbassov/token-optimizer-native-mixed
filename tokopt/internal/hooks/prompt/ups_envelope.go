package prompt

// ups_envelope.go: the stdout envelope of the UserPromptSubmit runner
// (_measure/continuity.py _collapse_hook_stdout / _emit_hook_stdout_envelope
// with event "UserPromptSubmit"): every subcommand's stdout folded into at
// most one host-valid JSON object.

import (
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const upsEvent = "UserPromptSubmit"

// upsSanitize is _sanitize_hook_output_payload(obj, event): ok=false for None.
func upsSanitize(obj pyx.JsonObj) (pyx.JsonObj, bool) {
	out := pyx.JsonObj{}
	for _, key := range []string{"continue", "stopReason", "suppressOutput", "systemMessage"} {
		v, has := pyx.JsonObjGet(obj, key)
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
	if hso, isObj := pyx.PtQGet(obj, "hookSpecificOutput", nil).(pyx.JsonObj); isObj {
		clean := pyx.JsonObj{{K: "hookEventName", V: upsEvent}}
		if ctx, isStr := pyx.PtQGet(hso, "additionalContext", nil).(string); isStr && pyx.StripSpace(ctx) != "" {
			clean = quality.JsonObjSet(clean, "additionalContext", ctx)
		}
		out = quality.JsonObjSet(out, "hookSpecificOutput", clean)
	}
	return out, len(out) > 0
}

// upsCollapse is _collapse_hook_stdout(text, "UserPromptSubmit"): ok=false
// for None (nothing to print).
func upsCollapse(text string) (pyx.JsonObj, bool) {
	text = pyx.StripSpace(text)
	if text == "" {
		return nil, false
	}
	whole, err := pyx.JsonLoads(text)
	if err == pyx.ErrPyJSONUnsure {
		pyx.PtQFail("hook stdout JSON this port cannot judge")
	}
	if err == nil {
		if obj, isObj := whole.(pyx.JsonObj); isObj {
			return upsSanitize(obj)
		}
	}

	var plain, systemMessages, contexts []string
	carried := pyx.JsonObj{}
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
		var obj pyx.JsonObj
		if stripped[0] == '{' || stripped[0] == '[' {
			v, err := pyx.JsonLoads(stripped)
			if err == pyx.ErrPyJSONUnsure {
				pyx.PtQFail("hook stdout JSON this port cannot judge")
			}
			if o, isObj := v.(pyx.JsonObj); err == nil && isObj {
				obj = o
			}
		}
		if obj == nil {
			plain = append(plain, line)
			continue
		}
		flush()
		if msg, isStr := pyx.PtQGet(obj, "systemMessage", nil).(string); isStr && pyx.StripSpace(msg) != "" {
			systemMessages = append(systemMessages, pyx.StripSpace(msg))
		}
		if hso, isObj := pyx.PtQGet(obj, "hookSpecificOutput", nil).(pyx.JsonObj); isObj {
			if ctx, isStr := pyx.PtQGet(hso, "additionalContext", nil).(string); isStr && pyx.StripSpace(ctx) != "" {
				contexts = append(contexts, pyx.StripSpace(ctx))
			}
		}
		for _, key := range []string{"continue", "stopReason", "suppressOutput"} {
			v, has := pyx.JsonObjGet(obj, key)
			if !has {
				continue
			}
			if _, done := pyx.JsonObjGet(carried, key); done {
				continue
			}
			switch key {
			case "continue", "suppressOutput":
				if b, isBool := v.(bool); isBool {
					carried = append(carried, pyx.JsonKV{K: key, V: b})
				}
			default:
				if s, isStr := v.(string); isStr {
					carried = append(carried, pyx.JsonKV{K: key, V: s})
				}
			}
		}
	}
	flush()

	payload := carried
	if len(systemMessages) > 0 {
		payload = append(payload, pyx.JsonKV{K: "systemMessage", V: strings.Join(systemMessages, "\n\n")})
	}
	if len(contexts) > 0 {
		payload = append(payload, pyx.JsonKV{K: "hookSpecificOutput", V: pyx.JsonObj{
			{K: "hookEventName", V: upsEvent},
			{K: "additionalContext", V: strings.Join(contexts, "\n\n")},
		}})
	}
	if len(payload) == 0 {
		return nil, false
	}
	if _, has := pyx.JsonObjGet(payload, "continue"); !has {
		payload = append(payload, pyx.JsonKV{K: "continue", V: true})
	}
	return payload, true
}

// upsEnvelope is _emit_stdout_envelope: the buffers joined by newlines, then
// printed as one JSON line (print adds "\n").
func upsEnvelope(bufs []string) string {
	var parts []string
	for _, b := range bufs {
		if b != "" && pyx.StripSpace(b) != "" {
			parts = append(parts, b)
		}
	}
	combined := strings.Join(parts, "\n")
	if pyx.StripSpace(combined) == "" {
		return ""
	}
	payload, ok := upsCollapse(combined)
	if !ok {
		return ""
	}
	return pyx.JsonDumps(payload, true, false) + "\n"
}
