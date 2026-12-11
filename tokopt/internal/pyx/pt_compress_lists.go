package pyx

import (
	"strings"
)

func SplitSpace(s string) []string { return strings.FieldsFunc(s, IsPySpace) }
