//go:build windows

package cmdmisc

// mc_toolorig_windows.go: `tokopt tool-original <archive-key> [--session <id>]`,
// for the desktop app's "View original output" menu row. A compressed Bash
// result keeps its full original in the tool archive under an archive key (the
// `original` field of its tool note, the key `tokopt expand` takes). This
// writes that original to a temp file and opens it with the default app.
//
// Exit 0 once opened, 1 when there is no such archive (nothing is written).
// Unlike `expand` it books no recovery debit: the person looks, the model does
// not read it.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/hooks/posttool"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

// toolOriginalKeyMax bounds a key; archive keys are 16 hex characters.
const toolOriginalKeyMax = 128

// openWithDefaultApp opens a file the way a double click does. A seam: tests
// stub it.
var openWithDefaultApp = func(path string) error {
	file, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("open")
	return windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWNORMAL)
}

// toolOriginalEntry is the original text archived under key, "" with ok=false
// when there is none (or the archive cannot be read).
func toolOriginalEntry(key, session string) (text string, ok bool) {
	defer func() {
		if recover() != nil {
			text, ok = "", false
		}
	}()
	entry := exFindEntry(exArchiveRoots(), key, session, true)
	if entry == "" {
		return "", false
	}
	raw, err := os.ReadFile(entry)
	if err != nil {
		return "", false
	}
	var data struct {
		Response string `json:"response"`
	}
	if json.Unmarshal(raw, &data) != nil || data.Response == "" {
		return "", false
	}
	return data.Response, true
}

func RunToolOriginal(args []string) int {
	key, session := "", ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--session" && i+1 < len(args):
			session = args[i+1]
			i++
		case strings.HasPrefix(args[i], "-") || key != "":
			fmt.Fprintln(os.Stderr, "[Error] tool-original: unexpected argument: "+args[i])
			return 1
		default:
			key = args[i]
		}
	}
	// The key becomes part of a file name: the archive's own alphabet and nothing else.
	if key == "" || len(key) > toolOriginalKeyMax || !posttool.ExpandWord(key) {
		fmt.Fprintln(os.Stderr, "[Error] tool-original: no valid archive key.")
		return 1
	}
	text, ok := toolOriginalEntry(key, session)
	if !ok {
		fmt.Fprintln(os.Stderr, "[Error] tool-original: no archived original for "+key+".")
		return 1
	}
	path := filepath.Join(os.TempDir(), "token-optimizer-original-"+key+".txt")
	if platform.WriteStringAtomic(path, text, 0o600) != nil {
		fmt.Fprintln(os.Stderr, "[Error] tool-original: could not write "+path+".")
		return 1
	}
	if err := openWithDefaultApp(path); err != nil {
		fmt.Fprintln(os.Stderr, "[Error] tool-original: could not open "+path+".")
		return 1
	}
	return 0
}
