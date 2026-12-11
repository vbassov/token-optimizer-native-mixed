package main

import (
	"io"
	"testing"
)

// When the credential redactor refuses a text (here: bytes that are not
// UTF-8), the checkpoint code stores nothing and says so; it no longer panics
// the whole hook into a skip.
func TestQualityRedactRefusalStoresNothing(t *testing.T) {
	old := rdWarnOut
	rdWarnOut = io.Discard
	defer func() { rdWarnOut = old }()

	state := jsonObj{{"task_state", jsonObj{{"current_direction", []any{"use token sk-ant-api03-\xff here"}}}}}
	var out any
	var ok bool
	if err := catchSkip(func() { out, ok = ptQRedactDeep(state) }); err != nil {
		t.Fatalf("ptQRedactDeep panicked into a skip: %v", err)
	}
	if ok || out != nil {
		t.Errorf("ptQRedactDeep of a refused text = %v, %v; want nil, false", out, ok)
	}
	clean := jsonObj{{"note", "plain text"}}
	if out, ok := ptQRedactDeep(clean); !ok || jsonDumps(out, false, false) != jsonDumps(clean, false, false) {
		t.Errorf("ptQRedactDeep of plain text = %v, %v", out, ok)
	}
}
