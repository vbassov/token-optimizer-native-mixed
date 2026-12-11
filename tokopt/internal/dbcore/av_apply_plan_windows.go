//go:build windows

package dbcore

import (
	"strings"
)

func (DbRunwayExc) AvClass() string { return "Exception" }

func (DbSvStoryExc) AvClass() string { return "Exception" }

func (e SsStructRaise) AvClass() string { return AvExcClass(e.What) }

// AvExcClass is the class name a "Class: detail" message starts with.
func AvExcClass(what string) string {
	if i := strings.IndexByte(what, ':'); i > 0 && !strings.ContainsAny(what[:i], " ") {
		return what[:i]
	}
	return "Exception"
}
