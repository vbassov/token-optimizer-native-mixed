package testkit

// sandbox_windows.go: the helpers of the safety-net tests (sn_*_test.go in
// each package). Those tests pin what the code that deletes or rewrites user
// data does today (characterisation, not a spec), so a refactor that changes
// it shows up. Every test works in t.TempDir() with the home, config dir and
// snapshot dir pointed there (Isolate).

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"golang.org/x/sys/windows"
)

// Isolate points every location the commands resolve at a fresh temp tree
// and returns the fake home and its .claude dir. Each keep variable (the
// caller passes &platform.PluginRoot) is restored when the test ends.
func Isolate(t *testing.T, keep ...*string) (home, claudeDir string) {
	t.Helper()
	home = t.TempDir()
	claudeDir = filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("USERPROFILE", home)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CLAUDE_PLUGIN_ROOT", "")
	t.Setenv("CLAUDE_PLUGIN_DATA", "")
	t.Setenv("TOKEN_OPTIMIZER_PLUGIN_DATA", "")
	t.Setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", filepath.Join(home, "snap"))
	t.Setenv("TOKEN_OPTIMIZER_REMOTE_HOST", "local")
	for _, k := range []string{"CLAUDE_CODE_REMOTE_ENVIRONMENT_TYPE", "TOKEN_OPTIMIZER_CLOUD_KIT_VERSION",
		"CLAUDE_CODE_REMOTE_SESSION_ID", "CLAUDE_CODE_CONTAINER_ID", "CLAUDE_CODE_REMOTE"} {
		t.Setenv(k, "")
	}
	for _, p := range keep {
		saved := *p
		t.Cleanup(func() { *p = saved })
	}
	return home, claudeDir
}

// Capture runs fn with os.Stdout and os.Stderr redirected to temp files and
// returns what was written.
func Capture(t *testing.T, fn func()) (stdout, stderr string) {
	t.Helper()
	dir := t.TempDir()
	fo, err := os.Create(filepath.Join(dir, "out.txt"))
	if err != nil {
		t.Fatal(err)
	}
	fe, err := os.Create(filepath.Join(dir, "err.txt"))
	if err != nil {
		t.Fatal(err)
	}
	so, se := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = fo, fe
	func() {
		defer func() { os.Stdout, os.Stderr = so, se }()
		fn()
	}()
	fo.Close()
	fe.Close()
	ob, _ := os.ReadFile(fo.Name())
	eb, _ := os.ReadFile(fe.Name())
	return string(ob), string(eb)
}

// WriteFile writes a file (creating its directory).
func WriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ReadFile returns the file as a string; "" plus ok=false when it is missing.
func ReadFile(t *testing.T, path string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false
		}
		t.Fatal(err)
	}
	return string(b), true
}

// Lines splits text into lines, treating CRLF and LF alike, without the
// trailing empty element.
func Lines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimSuffix(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

// LinkDir makes link point at target: a symlink when the account may create
// one, else a junction (no privilege needed). The test is skipped when
// neither works.
func LinkDir(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err == nil {
		return
	}
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
		t.Skipf("cannot create a link or junction: %v %s", err, out)
	}
}

// Junction makes link a directory junction to target (no admin needed).
func Junction(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Mkdir(link, 0o777); err != nil {
		t.Fatal(err)
	}
	sub := utf16.Encode([]rune(`\??\` + target))
	prn := utf16.Encode([]rune(target))
	pathBytes := (len(sub) + 1 + len(prn) + 1) * 2
	buf := make([]byte, 16+pathBytes)
	binary.LittleEndian.PutUint32(buf[0:], 0xA0000003) // IO_REPARSE_TAG_MOUNT_POINT
	binary.LittleEndian.PutUint16(buf[4:], uint16(8+pathBytes))
	binary.LittleEndian.PutUint16(buf[8:], 0)
	binary.LittleEndian.PutUint16(buf[10:], uint16(len(sub)*2))
	binary.LittleEndian.PutUint16(buf[12:], uint16((len(sub)+1)*2))
	binary.LittleEndian.PutUint16(buf[14:], uint16(len(prn)*2))
	off := 16
	for _, u := range append(append(sub, 0), append(prn, 0)...) {
		binary.LittleEndian.PutUint16(buf[off:], u)
		off += 2
	}
	name, err := windows.UTF16PtrFromString(link)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Skipf("cannot open %s: %v", link, err)
	}
	defer windows.CloseHandle(h)
	var ret uint32
	const fsctlSetReparsePoint = 0x000900A4
	if err := windows.DeviceIoControl(h, fsctlSetReparsePoint, &buf[0], uint32(len(buf)), nil, 0, &ret, nil); err != nil {
		t.Skipf("cannot create a junction here: %v", err)
	}
}

// Parse decodes s as a JSON object or fails the test.
func Parse(t *testing.T, s string) pyx.Dict {
	t.Helper()
	v, err := pyx.Loads(s)
	if err != nil {
		t.Fatalf("not JSON: %v\n%s", err, s)
	}
	o, ok := v.(pyx.Dict)
	if !ok {
		t.Fatalf("not an object: %s", s)
	}
	return o
}

// MustRead returns the file as a string or fails the test when it is missing.
func MustRead(t *testing.T, p string) string {
	t.Helper()
	s, ok := ReadFile(t, p)
	if !ok {
		t.Fatalf("%s is missing", p)
	}
	return s
}

// Glob returns the files matching a pattern.
func Glob(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return m
}
