package main

// ss_dmn2_gen.go: the pure text generators of the Windows daemon install /
// refresh (skills/token-optimizer/scripts/_measure/daemon.py):
//
//	_generate_daemon_script   ssDmn2RenderScript (template in ss_dmn2_template.go)
//	_generate_schtasks_xml    ssDmn2SchtasksXML
//	repr(str)                 ssDmn2PyRepr
//
// No I/O here; the Windows glue is ss_dmn2_windows.go.

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	ssDmn2Port            = 24842                          // DAEMON_PORT
	ssDmn2Magic           = "token-optimizer-dashboard-v1" // DAEMON_IDENTITY_MAGIC
	ssDmn2TombstoneMarker = "uninstalled"                  // _UNINSTALL_TOMBSTONE_MARKER
	ssDmn2DefaultMarket   = "alexgreensh-token-optimizer"  // _generate_daemon_script's default
)

// ssDmn2PyRepr is repr(s) for a str. Non-printable characters (Python's
// str.isprintable: everything but the C*, Z* categories, space excepted)
// take \x / \u / \U escapes; invalid UTF-8 (a lone surrogate) is refused.
func ssDmn2PyRepr(s string) string {
	if !utf8.ValidString(s) {
		ptQFail("repr of a str with a lone surrogate")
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

// ssDmn2ScriptVals are the values _generate_daemon_script interpolates.
type ssDmn2ScriptVals struct {
	version     string // TOKEN_OPTIMIZER_VERSION
	dashboard   string // str(DASHBOARD_PATH)
	measurePy   string // str(Path(measure.__file__).resolve())
	marketplace string // the path part after "cache", else the default
	tokenPath   string // str(DAEMON_TOKEN_PATH)
	hostPath    string // str(DAEMON_HOST_PATH)
	thrashPath  string // str(DAEMON_THRASH_BREADCRUMB)
	logDir      string // str(DAEMON_LOG_DIR)
}

// ssDmn2RenderScript is _generate_daemon_script()'s return value ("\n" line
// ends; the text-mode write turns them into CRLF).
func ssDmn2RenderScript(v ssDmn2ScriptVals) string {
	return ssDmn2EvalFString(ssDmn2ScriptSrc, map[string]string{
		"_measure_facade.TOKEN_OPTIMIZER_VERSION": v.version,
		"_measure_facade.DAEMON_PORT":             strconv.Itoa(ssDmn2Port),
		"log_dir_literal":                         ssDmn2PyRepr(v.logDir),
		"dashboard_literal":                       ssDmn2PyRepr(v.dashboard),
		"token_path_literal":                      ssDmn2PyRepr(v.tokenPath),
		"host_path_literal":                       ssDmn2PyRepr(v.hostPath),
		"thrash_path_literal":                     ssDmn2PyRepr(v.thrashPath),
		"tombstone_marker_literal":                ssDmn2PyRepr(ssDmn2TombstoneMarker),
		"magic_literal":                           ssDmn2PyRepr(ssDmn2Magic),
		"measure_py_literal":                      ssDmn2PyRepr(v.measurePy),
		"measure_marketplace_literal":             ssDmn2PyRepr(v.marketplace),
	})
}

// ssDmn2Marketplace is the measure_marketplace of _generate_daemon_script:
// the path part right after the first part named "cache" (Path.parts of a
// Windows path: the drive/UNC anchor, then the components).
func ssDmn2Marketplace(measurePy, volume string) string {
	rest := measurePy[len(volume):]
	var parts []string
	for _, p := range strings.FieldsFunc(rest, func(r rune) bool { return r == '\\' || r == '/' }) {
		if p != "." {
			parts = append(parts, p)
		}
	}
	for i, p := range parts {
		if p == "cache" {
			if i+1 < len(parts) {
				return parts[i+1]
			}
			break
		}
	}
	return ssDmn2DefaultMarket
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
		"    <Description>Serves the Token Optimizer dashboard on http://localhost:" + strconv.Itoa(ssDmn2Port) + "/token-optimizer</Description>\n" +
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

// ssDmn2TextMode is a text-mode write's newline translation on Windows.
func ssDmn2TextMode(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }
