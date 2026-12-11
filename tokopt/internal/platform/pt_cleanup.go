package platform

import (
	"strings"
)

func PtNormcase(p string) string {
	return strings.ToLower(strings.ReplaceAll(p, "/", `\`))
}
