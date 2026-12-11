package pyx

import (
	"encoding/json"
	"unicode/utf8"
)

func ValidJSON(b []byte) bool { return utf8.Valid(b) && json.Valid(b) }
