package sessionstart

// ss_dmn2_gen.go: the pure text generators of the Windows daemon install:
//
//	_generate_schtasks_xml    ssDmn2SchtasksXML
//	repr(str)                 SsDmn2PyRepr
//
// No I/O here; the Windows glue is ss_dmn2_windows.go.

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

const (
	SsDmn2Port  = 24842                          // DAEMON_PORT
	SsDmn2Magic = "token-optimizer-dashboard-v1" // DAEMON_IDENTITY_MAGIC
)

// SsDmn2PyRepr is repr(s) for a str. Non-printable characters (Python's
// str.isprintable: everything but the C*, Z* categories, space excepted)
// take \x / \u / \U escapes; invalid UTF-8 (a lone surrogate) is refused.
func SsDmn2PyRepr(s string) string {
	if !utf8.ValidString(s) {
		pyx.PtQFail("repr of a str with a lone surrogate")
	}
	q := '\''
	if strings.ContainsRune(s, '\'') && !strings.ContainsRune(s, '"') {
		q = '"'
	}
	var b strings.Builder
	b.WriteRune(q)
	for _, r := range s {
		switch {
		case r == q || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x80 || unicode.IsPrint(r):
			b.WriteRune(r)
		case r < 0x100:
			fmt.Fprintf(&b, `\x%02x`, r)
		case r < 0x10000:
			fmt.Fprintf(&b, `\u%04x`, r)
		default:
			fmt.Fprintf(&b, `\U%08x`, r)
		}
	}
	b.WriteRune(q)
	return b.String()
}

// ssDmn2XMLEscape is saxutils.escape(s, {"'": "&apos;", '"': "&quot;"}).
func ssDmn2XMLEscape(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return strings.ReplaceAll(s, `"`, "&quot;")
}

// ssDmn2SchtasksXML is _generate_schtasks_xml(task_name, user_id, command,
// arguments): <Arguments> only when arguments is non-empty.
func ssDmn2SchtasksXML(userID, command, arguments string) string {
	args := ""
	if arguments != "" {
		args = "      <Arguments>" + ssDmn2XMLEscape(arguments) + "</Arguments>\n"
	}
	return "<?xml version=\"1.0\" encoding=\"UTF-16\"?>\n" +
		"<Task version=\"1.2\" xmlns=\"http://schemas.microsoft.com/windows/2004/02/mit/task\">\n" +
		"  <RegistrationInfo>\n" +
		"    <Description>Serves the Token Optimizer dashboard on http://localhost:" + strconv.Itoa(SsDmn2Port) + "/token-optimizer</Description>\n" +
		"  </RegistrationInfo>\n" +
		"  <Triggers>\n" +
		"    <LogonTrigger>\n" +
		"      <Enabled>true</Enabled>\n" +
		"      <UserId>" + ssDmn2XMLEscape(userID) + "</UserId>\n" +
		"    </LogonTrigger>\n" +
		"  </Triggers>\n" +
		"  <Principals>\n" +
		"    <Principal id=\"Author\">\n" +
		"      <UserId>" + ssDmn2XMLEscape(userID) + "</UserId>\n" +
		"      <LogonType>InteractiveToken</LogonType>\n" +
		"      <RunLevel>LeastPrivilege</RunLevel>\n" +
		"    </Principal>\n" +
		"  </Principals>\n" +
		"  <Settings>\n" +
		"    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>\n" +
		"    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\n" +
		"    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\n" +
		"    <AllowHardTerminate>true</AllowHardTerminate>\n" +
		"    <StartWhenAvailable>true</StartWhenAvailable>\n" +
		"    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>\n" +
		"    <IdleSettings>\n" +
		"      <StopOnIdleEnd>false</StopOnIdleEnd>\n" +
		"      <RestartOnIdle>false</RestartOnIdle>\n" +
		"    </IdleSettings>\n" +
		"    <AllowStartOnDemand>true</AllowStartOnDemand>\n" +
		"    <Enabled>true</Enabled>\n" +
		"    <Hidden>true</Hidden>\n" +
		"    <RunOnlyIfIdle>false</RunOnlyIfIdle>\n" +
		"    <WakeToRun>false</WakeToRun>\n" +
		"    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\n" +
		"    <Priority>7</Priority>\n" +
		"  </Settings>\n" +
		"  <Actions Context=\"Author\">\n" +
		"    <Exec>\n" +
		"      <Command>" + ssDmn2XMLEscape(command) + "</Command>\n" +
		args +
		"    </Exec>\n" +
		"  </Actions>\n" +
		"</Task>\n"
}

// ssDmn2UTF16LEBOM is b"\xff\xfe" + s.encode("utf-16-le").
func ssDmn2UTF16LEBOM(s string) []byte {
	units := utf16.Encode([]rune(s))
	out := make([]byte, 2, 2+2*len(units))
	out[0], out[1] = 0xff, 0xfe
	for _, u := range units {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}
