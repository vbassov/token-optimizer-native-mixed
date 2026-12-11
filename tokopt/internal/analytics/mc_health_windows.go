//go:build windows

package analytics

import (
	"context"
	"encoding/csv"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

var mcElectronMarkers = [][]string{{"resources", "app.asar"}, {"icudtl.dat"}, {"chrome_100_percent.pak"}, {"resources.pak"}}

var mcTerminalParents = McSet("cmd.exe powershell.exe pwsh.exe bash.exe sh.exe zsh.exe wt.exe windowsterminal.exe " +
	"conhost.exe openconsole.exe mintty.exe wezterm-gui.exe alacritty.exe")

var mcHeadlessFlags = []string{"--output-format", "--input-format", "--sdk-url", "--print", "--ide"}

var mcHeadlessSubs = McSet("mcp doctor update install config migrate-installer remote-control plugin agents " +
	"setup-token login logout")

var mcStableRoots = McSet("explorer.exe winlogon.exe wininit.exe sihost.exe system csrss.exe smss.exe")

var mcServiceHosts = McSet("svchost.exe services.exe taskeng.exe taskhostw.exe taskhost.exe")

const mcAncestryMaxHops = 16

func McSet(words string) map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(words) {
		m[w] = true
	}
	return m
}

func McHidden(timeout time.Duration, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	return strings.ToValidUTF8(string(out), "�"), err == nil
}

type McName struct {
	Ppid uint32
	Name string // lower-cased image name
}

type McDetail struct {
	Ppid          uint32
	Path, Cmdline string
}

// McCmdlineTokens is _windows_cmdline_tokens (the MSVC runtime's split).
func McCmdlineTokens(cmdline string) []string {
	text := []rune(cmdline)
	n, pos := len(text), 0
	var tokens []string
	space := func(r rune) bool { return r == ' ' || r == '\t' }
	for pos < n && space(text[pos]) {
		pos++
	}
	if pos < n {
		var buf []rune
		quote := false
		for pos < n && (quote || !space(text[pos])) {
			if text[pos] == '"' {
				quote = !quote
			} else {
				buf = append(buf, text[pos])
			}
			pos++
		}
		tokens = append(tokens, string(buf))
	}
	for {
		for pos < n && space(text[pos]) {
			pos++
		}
		if pos >= n {
			return tokens
		}
		var buf []rune
		quote, started := false, false
		for pos < n {
			ch := text[pos]
			if ch == '\\' {
				k := pos
				for k < n && text[k] == '\\' {
					k++
				}
				slashes := k - pos
				if k < n && text[k] == '"' {
					buf = append(buf, []rune(strings.Repeat(`\`, slashes/2))...)
					if slashes%2 != 0 {
						buf = append(buf, '"')
						pos = k + 1
					} else {
						pos = k
					}
				} else {
					buf = append(buf, []rune(strings.Repeat(`\`, slashes))...)
					pos = k
				}
				started = true
				continue
			}
			if ch == '"' {
				if quote && pos+1 < n && text[pos+1] == '"' {
					buf = append(buf, '"')
					pos += 2
				} else {
					quote = !quote
					pos++
				}
				started = true
				continue
			}
			if space(ch) && !quote {
				break
			}
			buf = append(buf, ch)
			started = true
			pos++
		}
		if started {
			tokens = append(tokens, string(buf))
		}
	}
}

func McOptionArgs(cmdline string) []string {
	args := McCmdlineTokens(cmdline)
	if len(args) > 0 {
		args = args[1:]
	}
	for i, a := range args {
		if a == "--" {
			return args[:i]
		}
	}
	return args
}

func McHasTypeArg(args []string) bool {
	for _, a := range args {
		if strings.HasPrefix(strings.ToLower(a), "--type=") {
			return true
		}
	}
	return false
}

// mcElectronDir: known=false when the directory cannot be judged.
func mcElectronDir(exePath string) (is, known bool) {
	if exePath == "" {
		return false, true
	}
	base := filepath.Dir(exePath)
	if _, err := os.Stat(base); err != nil {
		return false, false
	}
	for _, marker := range mcElectronMarkers {
		_, err := os.Stat(filepath.Join(append([]string{base}, marker...)...))
		switch {
		case err == nil:
			is = true
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		default:
			return false, false
		}
	}
	return is, true
}

func mcAncestryState(pid uint32, names map[uint32]McName, electron map[uint32]bool) string {
	seen := map[uint32]bool{pid: true}
	cur := pid
	for range mcAncestryMaxHops {
		entry, ok := names[cur]
		if !ok {
			return "incomplete"
		}
		ppid := entry.Ppid
		if ppid == 0 {
			return "complete"
		}
		if seen[ppid] {
			return "incomplete"
		}
		if electron[ppid] {
			return "hosted"
		}
		parent, ok := names[ppid]
		switch {
		case !ok:
			return "incomplete"
		case strings.HasPrefix(parent.Name, "claude"):
			return "hosted"
		case mcServiceHosts[parent.Name]:
			return "incomplete"
		case mcStableRoots[parent.Name]:
			return "complete"
		}
		seen[ppid] = true
		cur = ppid
	}
	return "incomplete"
}

// McClassify is _classify_windows_claude_process.
func McClassify(image string, pid uint32, d *McDetail, electron map[uint32]bool, names map[uint32]McName) string {
	image = strings.ToLower(pyx.StripSpace(image))
	if image != "claude" && image != "claude.exe" {
		return "helper"
	}
	if d == nil || d.Cmdline == "" || strings.ContainsRune(d.Cmdline, '�') || strings.ContainsRune(d.Path, '�') {
		return "unknown"
	}
	args := McOptionArgs(d.Cmdline)
	if McHasTypeArg(args) {
		return "helper"
	}
	if electron[pid] {
		return "desktop_app"
	}
	is, known := mcElectronDir(d.Path)
	if !known {
		return "unknown"
	}
	if is {
		return "desktop_app"
	}
	if d.Path == "" || len(names) == 0 {
		return "unknown"
	}
	switch mcAncestryState(pid, names, electron) {
	case "hosted":
		return "embedded_session"
	case "complete":
	default:
		return "unknown"
	}
	for _, a := range args {
		a = strings.ToLower(a)
		head, _, _ := strings.Cut(a, "=")
		if len(a) > 1 && a[0] == '-' && a[1] != '-' && strings.Contains(head, "p") {
			return "embedded_session"
		}
		for _, f := range mcHeadlessFlags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return "embedded_session"
			}
		}
	}
	for _, a := range args {
		if mcHeadlessSubs[strings.ToLower(a)] {
			return "embedded_session"
		}
	}
	entry, has := names[pid]
	if has && d.Ppid != entry.Ppid {
		return "unknown"
	}
	if has && mcTerminalParents[names[entry.Ppid].Name] {
		return "terminal_cli"
	}
	return "unknown"
}

func McProcessNames(list []platform.Proc) map[uint32]McName {
	names := map[uint32]McName{}
	for _, p := range list {
		names[p.Pid] = McName{p.Ppid, strings.ToLower(pyx.StripSpace(p.Name))}
	}
	return names
}

func McFormatElapsed(seconds int64) string {
	d := func(n int64) string { return strconv.FormatInt(n, 10) }
	if seconds < 3600 {
		return d(seconds/60) + "m"
	}
	hours := seconds / 3600
	if hours < 24 {
		return d(hours) + "h " + d(seconds%3600/60) + "m"
	}
	return d(hours/24) + "d " + d(hours%24) + "h"
}

func McPlural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// McAutomatedTasksOK is mcAutomatedTasks; ok=false when schtasks did not answer.
func McAutomatedTasksOK() ([]string, bool) {
	out, ok := McHidden(10*time.Second, "schtasks", "/Query", "/FO", "CSV", "/NH")
	if !ok {
		return nil, false
	}
	r := csv.NewReader(strings.NewReader(out))
	r.FieldsPerRecord, r.LazyQuotes = -1, true
	var found []string
	for {
		row, err := r.Read()
		if err != nil {
			return found, true
		}
		if len(row) == 0 {
			continue
		}
		name := strings.ToLower(row[0])
		for _, tok := range []string{"claude", "token-optimizer", "tokenoptimizer", "anthropic"} {
			if strings.Contains(name, tok) {
				found = append(found, pyx.StripSpace(row[0]))
				break
			}
		}
	}
}

func McVersionBelow(a, b []int) bool {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return len(a) < len(b)
}
