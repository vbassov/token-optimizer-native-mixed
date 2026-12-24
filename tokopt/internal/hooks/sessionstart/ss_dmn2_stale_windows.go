//go:build windows

package sessionstart

// ss_dmn2_stale_windows.go: replace a dashboard daemon of an older version of
// this plugin that keeps serving after an update.
//
// ssDmn2MoveTask re-points the Scheduled Task, but it reads only the task: a
// daemon that the task did not start (daemon-revive's direct spawn, a manual
// `tokopt serve`) survives `schtasks /End`, keeps the port, and the new task's
// install then finds the port bound. And daemon_ensure counts any live daemon
// as healthy, whatever version it serves. So after the move, the version the
// daemon reports on /api/health is compared with this plugin's: when it is
// older, the task is stopped, the listener is terminated if it is still bound
// and is this plugin's own older binary, and the task runs again. The port and
// the token file (in the shared data folder) stay as they are.
//
// A process is terminated only when all of these hold, checked on the same
// handle that terminates it (so a reused PID cannot be hit): its image is
// tokopt.exe, it is not this version's binary, it sits in
// <plugin cache>\<version>\<dir>\bin\ next to this version's folder, and
// that version is older than this one. The one exception is a hung daemon
// (ssDmn2SilentListener): tokopt.exe of any version of this plugin that has
// held the port without answering for ssDmn2HungAfter.

import (
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/quality"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/settings"
	"golang.org/x/sys/windows"
)

const ssDmn2StaleStamp = "last_daemon_stale_replace_attempt"

// Seams: tests replace them.
var (
	// ssDmn2KillIf terminates pid when ok accepts its image path; true when it
	// was terminated (and has exited, or 5 s passed).
	ssDmn2KillIf = ssDmn2TerminateIf
	// ssDmn2ImageOf is pid's image path, "" when it cannot be read.
	ssDmn2ImageOf = ssDmn2ReadImage
)

func ssDmn2ReadImage(pid uint32) string {
	h, ok := platform.OpenLimited(pid)
	if !ok {
		return ""
	}
	defer syscall.CloseHandle(h)
	return platform.ImagePath(h)
}

// ssDmn2ListenerPID is the PID listening on the daemon port, from netstat; 0
// when none (or netstat failed).
func ssDmn2ListenerPID() uint32 {
	out, ok := ssDmn2Netstat()
	if !ok {
		return 0
	}
	suffix := ":" + strconv.Itoa(Dmn2Port)
	for _, line := range pyx.SplitLines(out) {
		f := strings.Fields(line)
		// Proto, Local Address, Foreign Address, State, PID
		if len(f) < 5 || !strings.EqualFold(f[3], "LISTENING") || !strings.HasSuffix(f[1], suffix) {
			continue
		}
		if pid, err := strconv.ParseUint(f[len(f)-1], 10, 32); err == nil && pid > 0 {
			return uint32(pid)
		}
	}
	return 0
}

// ssDmn2StaleOwnImage: image is this plugin's binary from an older version
// folder (see the top of the file).
func ssDmn2StaleOwnImage(c *settings.SsCtx, image, version string) bool {
	folder, ok := ssDmn2SiblingImage(c, image)
	if !ok {
		return false
	}
	have, ok := ssParseSemver(folder)
	mine, okMine := ssParseSemver(version)
	return ok && okMine && ssSemverGreater(mine, have)
}

// ssDmn2SiblingImage: image is tokopt.exe of another version folder next to
// this plugin's, whose name it returns.
func ssDmn2SiblingImage(c *settings.SsCtx, image string) (string, bool) {
	if image == "" || !strings.EqualFold(filepath.Base(image), "tokopt.exe") {
		return "", false
	}
	want, _ := ssDmn2GoServeAction(c)
	if platform.SamePath(image, want) {
		return "", false
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(image)))
	if !strings.EqualFold(filepath.Base(filepath.Dir(image)), "bin") ||
		!platform.SamePath(filepath.Dir(root), filepath.Dir(c.Plan.Root)) {
		return "", false
	}
	return filepath.Base(root), true
}

// ssDmn2OwnImage: image is this plugin's binary, of any version.
func ssDmn2OwnImage(c *settings.SsCtx, image string) bool {
	if want, _ := ssDmn2GoServeAction(c); image != "" && platform.SamePath(image, want) {
		return true
	}
	folder, ok := ssDmn2SiblingImage(c, image)
	if ok {
		_, ok = ssParseSemver(folder)
	}
	return ok
}

// ssDmn2Newer: served is a later version than mine.
func ssDmn2Newer(served, mine string) bool {
	have, ok := ssParseSemver(served)
	ours, okOurs := ssParseSemver(mine)
	return ok && okOurs && ssSemverGreater(have, ours)
}

// ssDmn2SilentStamp is "<pid> <unix seconds>": since when our daemon has held
// the port without answering; "" after it answered.
const ssDmn2SilentStamp = "daemon_unresponsive_since"

// ssDmn2HungAfter is how long a silent daemon of ours counts as slow. Every
// SessionStart looks again (daemon-revive), so a hung one ends at the first
// session this long after it was first seen.
const ssDmn2HungAfter = 10 * 60 // seconds

// ssDmn2SilentListener is the PID of a daemon of this plugin, not an older
// one, that holds the port without answering (0: no such daemon), and whether
// the same process has been silent for ssDmn2HungAfter. The first sight is
// recorded.
func ssDmn2SilentListener(c *settings.SsCtx, version string) (pid uint32, hung bool) {
	pid = ssDmn2ListenerPID()
	if pid == 0 || int(pid) == ssDmn2Getpid() {
		return 0, false
	}
	image := ssDmn2ImageOf(pid)
	if !ssDmn2OwnImage(c, image) || ssDmn2StaleOwnImage(c, image, version) {
		return 0, false
	}
	now := SsDmnNow().Unix()
	stamp, _ := c.ReadConfigFlag(ssDmn2SilentStamp, "").(string)
	who, when, _ := strings.Cut(stamp, " ")
	since, err := strconv.ParseInt(when, 10, 64)
	if who != strconv.FormatUint(uint64(pid), 10) || err != nil || since > now {
		c.WriteConfigFlag(ssDmn2SilentStamp, strconv.FormatUint(uint64(pid), 10)+" "+strconv.FormatInt(now, 10))
		return pid, false
	}
	return pid, now-since >= ssDmn2HungAfter
}

// ssDmn2ForgetSilent clears the silent stamp once the daemon answered.
func ssDmn2ForgetSilent(c *settings.SsCtx) {
	if s, _ := c.ReadConfigFlag(ssDmn2SilentStamp, "").(string); s != "" {
		c.WriteConfigFlag(ssDmn2SilentStamp, "")
	}
}

// ssDmn2EndStaleListener terminates the process still bound to the daemon
// port when it is this plugin's older binary, then waits (up to ~3 s) for
// the port to be free. True when it terminated one.
func ssDmn2EndStaleListener(c *settings.SsCtx, version string) bool {
	pid := ssDmn2ListenerPID()
	if pid == 0 || int(pid) == ssDmn2Getpid() {
		return false
	}
	return ssDmn2EndListener(pid, func(image string) bool { return ssDmn2StaleOwnImage(c, image, version) })
}

// ssDmn2EndHungListener terminates hung, a daemon of this plugin, if it still
// holds the port.
func ssDmn2EndHungListener(c *settings.SsCtx, hung uint32) bool {
	if ssDmn2ListenerPID() != hung {
		return false
	}
	return ssDmn2EndListener(hung, func(image string) bool { return ssDmn2OwnImage(c, image) })
}

func ssDmn2EndListener(pid uint32, ours func(image string) bool) bool {
	if !ssDmn2KillIf(pid, ours) {
		return false
	}
	for range 15 {
		if ssDmn2ListenerPID() == 0 {
			break
		}
		ssDmn2Sleep(200 * time.Millisecond)
	}
	return true
}

// ssDmn2TerminateIf opens pid once, asks ok about its image path on that
// handle and terminates it through the same handle.
func ssDmn2TerminateIf(pid uint32, ok func(image string) bool) bool {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, pid)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if !ok(platform.ImagePath(syscall.Handle(h))) {
		return false
	}
	if windows.TerminateProcess(h, 1) != nil {
		return false
	}
	_, _ = windows.WaitForSingleObject(h, 5000)
	return true
}

// ssDmn2ServedNow is one /api/health read: the version our daemon serves, ok
// false when nothing answers, a foreign listener answers, or no version.
func ssDmn2ServedNow() (string, bool) {
	body, ok := ssDmn2Health()
	if !ok {
		return "", false
	}
	v, err := pyx.Loads(body)
	obj, is := v.(pyx.Dict)
	if err != nil || !is {
		return "", false
	}
	if s, _ := pyx.DictGet(obj, "server"); s != "token-optimizer-daemon" {
		return "", false
	}
	ver, _ := pyx.DictGet(obj, "version")
	s, isStr := ver.(string)
	return s, isStr && s != ""
}

// ssDmn2ReplaceStale replaces a running daemon of an older version of this
// plugin once the task starts this version's binary (ssDmn2MoveTask ran
// first). It never touches a daemon of the same or a newer version, a
// disabled or missing task, or a foreign process.
func ssDmn2ReplaceStale(c *settings.SsCtx) {
	if DmnResurrectionBlocked(c) {
		return
	}
	command, has, enabled := ssDmnTaskAction()
	if !has || enabled == 0 {
		return
	}
	want, _ := ssDmn2GoServeAction(c)
	if !platform.SamePath(ssDmnCleanCommand(command), want) || !platform.IsFileFollow(want) {
		return // not moved yet: ssDmn2MoveTask owns that case
	}
	version := DmnVersion(c)
	served, ok := ssDmn2ServedNow()
	if !ok || served == version {
		return
	}
	have, okHave := ssParseSemver(served)
	mine, okMine := ssParseSemver(version)
	if !okHave || !okMine || !ssSemverGreater(mine, have) {
		return // a newer daemon, or a version this check cannot order
	}
	// Another install answering on the port (the upstream plugin's daemon, a
	// copy from another marketplace) is not ours to stop: act only when the
	// listener is this plugin's older binary.
	pid := ssDmn2ListenerPID()
	if pid == 0 || !ssDmn2StaleOwnImage(c, ssDmn2ImageOf(pid), version) {
		return
	}
	if Dmn2SchedulerRefused(c) || ssDmnThrottled(c, ssDmn2StaleStamp) {
		return
	}
	c.WriteConfigFlag(ssDmn2StaleStamp, SsDmnNow().Unix())
	ssDmn2Sch([]string{"/End", "/TN", quality.PtQDaemonTaskName}, 5*time.Second)
	ssDmn2Sleep(2 * time.Second)
	ssDmn2EndStaleListener(c, version)
	ssDmn2Sch([]string{"/Run", "/TN", quality.PtQDaemonTaskName}, 5*time.Second)
	if now, ok := ssDmn2ServedVersion(c); ok && now == version {
		c.WriteConfigFlag(ssDmn2StaleStamp, int64(0)) // the throttle holds back failures only
		c.Warn("  [Token Optimizer] Dashboard daemon v" + served + " replaced by v" + version + "\n")
	}
}
