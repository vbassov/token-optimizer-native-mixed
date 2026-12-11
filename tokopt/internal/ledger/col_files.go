package ledger

import (
	"os"
	"path/filepath"
	"strings"
)

// ColGlobJSONL: pathlib's "*.jsonl" match on Windows (case-insensitive).
func ColGlobJSONL(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), ".jsonl")
}

func ColIsFile(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.Mode().IsRegular()
}

// ColPathSuffix is PurePath.suffix of a name.
func ColPathSuffix(name string) string {
	if i := strings.LastIndex(name, "."); i > 0 && i < len(name)-1 {
		return name[i:]
	}
	return ""
}

// ColSidechainPathReason is _sidechain_path_reason(path) ("" = None).
func ColSidechainPathReason(path string) string {
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return r == '\\' || r == '/' }) {
		if part == "subagents" {
			return "nested_path"
		}
	}
	name := filepath.Base(path)
	if strings.HasPrefix(name, "agent-") && ColPathSuffix(name) == ".jsonl" {
		return "nested_path"
	}
	return ""
}
