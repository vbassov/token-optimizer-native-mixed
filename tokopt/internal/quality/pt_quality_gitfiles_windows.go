//go:build windows

package quality

// pt_quality_gitfiles_windows.go: `git rev-parse HEAD --abbrev-ref HEAD`
// without spawning git (~100 ms per capture), for the shapes whose answer the
// repository files give exactly. ok=false for everything else, and the caller
// asks git: a variable that moves discovery or ref lookup (GIT_DIR, ...), a
// path git would see differently (junction, subst, 8.3 name, UNC, long), a
// .git that is a link, a gitfile that is not a linked worktree (submodule,
// --separate-git-dir), a bare or nested git directory on the way up, a repo
// not owned by the current user (safe.directory), repository extensions
// (reftable, sha256, worktreeConfig) or config includes, an unborn branch, a
// symbolic ref, a branch name outside a plain ASCII set, an abbreviation git
// could print differently (a tag, remote or top-level ref with the same short
// name), and any read error or format surprise.
//
// What git prints for the shapes kept here:
//   - HEAD "ref: refs/heads/<name>": the 40-hex id of the loose ref (or of its
//     packed-refs line), then <name> (strict --abbrev-ref, which is unambiguous
//     when none of <name>, refs/<name>, refs/tags/<name>, refs/remotes/<name>,
//     refs/remotes/<name>/HEAD exists).
//   - HEAD "<40 hex>" (detached): the id, then "HEAD".
//   - no .git and no git directory from cwd up to the drive root: git fails,
//     so nils.

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

// ptQGitEnvBlock: variables that change where git looks or what it resolves.
var ptQGitEnvBlock = []string{
	"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_CEILING_DIRECTORIES",
	"GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_NAMESPACE", "GIT_OBJECT_DIRECTORY",
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_TEST_ASSUME_DIFFERENT_OWNER",
	"GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT", "GIT_CONFIG_GLOBAL",
	"GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "GIT_REF_PARANOIA",
	"GIT_DEFAULT_REF_FORMAT", "GIT_DEFAULT_HASH",
}

const ptQGitMaxFile = 1 << 20 // a HEAD, gitfile or config larger than this is not ours to read

func ptQGitFiles(cwd string) (branch, sha *string, ok bool) {
	for _, k := range ptQGitEnvBlock {
		if _, set := os.LookupEnv(k); set {
			return nil, nil, false
		}
	}
	// No git on PATH: the spawn fails and gives nils; let it.
	if _, err := exec.LookPath("git"); err != nil {
		return nil, nil, false
	}
	start := cwd
	if start == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, nil, false
		}
		start = wd
	}
	if fi, err := os.Stat(start); err != nil || !fi.IsDir() {
		return nil, nil, false
	}
	abs, err := filepath.Abs(start)
	if err != nil {
		return nil, nil, false
	}
	// Git for Windows walks up from the final path of its working directory.
	real, good := ptQGitFinalPath(abs)
	if !good || !strings.EqualFold(filepath.Clean(abs), real) || len(real) > 200 {
		return nil, nil, false
	}
	if len(real) < 3 || real[1] != ':' || real[2] != '\\' {
		return nil, nil, false
	}
	dir := real
	for {
		dotgit := filepath.Join(dir, ".git")
		fi, err := os.Lstat(dotgit)
		if err == nil {
			return ptQGitRepo(dir, dotgit, fi)
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, false
		}
		// A bare repository or a git directory on the way: git may stop here.
		if _, err := os.Lstat(filepath.Join(dir, "HEAD")); !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, false
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, nil, true // not a repository: git fails, nils
		}
		dir = parent
	}
}

// ptQGitRepo reads the repository whose work tree is top.
func ptQGitRepo(top, dotgit string, fi fs.FileInfo) (branch, sha *string, ok bool) {
	gitdir, gitfile := "", ""
	switch {
	case fi.Mode().IsDir():
		gitdir = dotgit
	case fi.Mode().IsRegular():
		gitfile = dotgit
		b, good := ptQGitRead(dotgit)
		if !good || !strings.HasPrefix(b, "gitdir: ") {
			return nil, nil, false
		}
		p := strings.TrimSuffix(strings.TrimSuffix(b[len("gitdir: "):], "\n"), "\r")
		if p == "" || strings.ContainsAny(p, "\r\n\x00") {
			return nil, nil, false
		}
		p = filepath.FromSlash(p)
		if !filepath.IsAbs(p) {
			p = filepath.Join(top, p)
		}
		gitdir = filepath.Clean(p)
	default:
		return nil, nil, false
	}
	common := gitdir
	if b, good := ptQGitRead(filepath.Join(gitdir, "commondir")); good {
		c := strings.TrimSuffix(strings.TrimSuffix(b, "\n"), "\r")
		if c == "" || strings.ContainsAny(c, "\r\n\x00") {
			return nil, nil, false
		}
		c = filepath.FromSlash(c)
		if !filepath.IsAbs(c) {
			c = filepath.Join(gitdir, c)
		}
		common = filepath.Clean(c)
	} else if !ptQGitMissing(filepath.Join(gitdir, "commondir")) {
		return nil, nil, false
	}
	if gitfile != "" && common == gitdir {
		return nil, nil, false // submodule or --separate-git-dir
	}
	if !ptQGitIsDir(filepath.Join(common, "objects")) || !ptQGitIsDir(filepath.Join(common, "refs")) ||
		!ptQGitMissing(filepath.Join(common, "reftable")) || !ptQGitMissing(filepath.Join(gitdir, "reftable")) {
		return nil, nil, false
	}
	if !ptQGitPlainConfig(filepath.Join(common, "config")) {
		return nil, nil, false
	}
	if !ptQGitOwned(top) || !ptQGitOwned(gitdir) || (gitfile != "" && !ptQGitOwned(gitfile)) {
		return nil, nil, false
	}
	head, good := ptQGitRead(filepath.Join(gitdir, "HEAD"))
	if !good {
		return nil, nil, false
	}
	head = strings.TrimSuffix(head, "\n")
	if ptQGitHex(head) {
		b, s := "HEAD", head[:7]
		return &b, &s, true
	}
	name, isRef := strings.CutPrefix(head, "ref: refs/heads/")
	if !isRef || !ptQGitSafeName(name) {
		return nil, nil, false
	}
	packed, good := ptQGitPacked(common)
	if !good {
		return nil, nil, false
	}
	id := ""
	loose := filepath.Join(common, "refs", "heads", filepath.FromSlash(name))
	if b, good := ptQGitRead(loose); good {
		b = strings.TrimSuffix(b, "\n")
		if !ptQGitHex(b) {
			return nil, nil, false // a symbolic ref or a damaged file
		}
		id = b
	} else if !ptQGitMissing(loose) {
		return nil, nil, false
	} else if id = packed["refs/heads/"+name]; id == "" {
		return nil, nil, false // unborn: git fails; let it
	}
	// Strict --abbrev-ref: <name> only when no other rule resolves it.
	for _, cand := range []string{name, "refs/" + name, "refs/tags/" + name, "refs/remotes/" + name, "refs/remotes/" + name + "/HEAD"} {
		for _, root := range []string{gitdir, common} {
			if !ptQGitMissing(filepath.Join(root, filepath.FromSlash(cand))) {
				return nil, nil, false
			}
		}
		for ref := range packed {
			if strings.EqualFold(ref, cand) {
				return nil, nil, false
			}
		}
	}
	b, s := name, id[:7]
	return &b, &s, true
}

// ptQGitRead reads a small regular file (not a link).
func ptQGitRead(p string) (string, bool) {
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > ptQGitMaxFile {
		return "", false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func ptQGitMissing(p string) bool {
	_, err := os.Lstat(p)
	return errors.Is(err, fs.ErrNotExist)
}

func ptQGitIsDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

// ptQGitHex: a full SHA-1 object id in lowercase hex.
func ptQGitHex(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ptQGitSafeName: a branch name of plain ASCII components that git prints as
// is and that maps 1:1 onto a loose ref path.
func ptQGitSafeName(n string) bool {
	if n == "" || len(n) > 150 {
		return false
	}
	for _, part := range strings.Split(n, "/") {
		if part == "" || part[0] == '.' || part[len(part)-1] == '.' || strings.HasSuffix(strings.ToLower(part), ".lock") {
			return false
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
				return false
			}
		}
	}
	return !strings.Contains(n, "..")
}

// ptQGitPacked parses common/packed-refs strictly: refname -> id. A missing
// file is an empty set; any line it does not know is a refusal.
func ptQGitPacked(common string) (map[string]string, bool) {
	p := filepath.Join(common, "packed-refs")
	out := map[string]string{}
	if ptQGitMissing(p) {
		return out, true
	}
	fi, err := os.Lstat(p)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 64<<20 {
		return nil, false
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	s := string(b)
	if s != "" && !strings.HasSuffix(s, "\n") {
		return nil, false
	}
	for i, line := range strings.Split(strings.TrimSuffix(s, "\n"), "\n") {
		switch {
		case s == "":
		case i == 0 && strings.HasPrefix(line, "# pack-refs with:"):
		case len(line) == 41 && line[0] == '^' && ptQGitHex(line[1:]):
		case len(line) > 41 && line[40] == ' ' && ptQGitHex(line[:40]):
			ref := line[41:]
			if ref == "" || strings.ContainsAny(ref, " \t\r\x00") {
				return nil, false
			}
			if _, dup := out[ref]; dup {
				return nil, false
			}
			out[ref] = line[:40]
		default:
			return nil, false
		}
	}
	return out, true
}

// ptQGitPlainConfig: the repository config exists and has no section that
// changes how the repository is read (extensions: reftable, sha256,
// worktreeConfig, ...) or pulls in other files, and a format version git 2.x
// reads.
func ptQGitPlainConfig(p string) bool {
	b, ok := ptQGitRead(p)
	if !ok {
		return false
	}
	for _, line := range strings.Split(b, "\n") {
		l := strings.ToLower(strings.TrimSpace(line))
		if strings.HasPrefix(l, "[extensions") || strings.HasPrefix(l, "[include") {
			return false
		}
		if v, is := strings.CutPrefix(l, "repositoryformatversion"); is {
			v = strings.TrimSpace(v)
			if v != "= 0" && v != "= 1" && v != "=0" && v != "=1" {
				return false
			}
		}
	}
	return true
}

// ptQGitFinalPath is what Git for Windows' getcwd gives for dir: its final
// path, without the \\?\ prefix; false for a UNC path or any failure.
func ptQGitFinalPath(dir string) (string, bool) {
	u, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return "", false
	}
	h, err := windows.CreateFile(u, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 512)
	n, err := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
	if err != nil || n == 0 || int(n) >= len(buf) {
		return "", false
	}
	s := windows.UTF16ToString(buf[:n])
	s, had := strings.CutPrefix(s, `\\?\`)
	if !had || strings.HasPrefix(s, `UNC\`) {
		return "", false
	}
	return s, true
}

var ptQGitUser = sync.OnceValue(func() *windows.SID {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || u.User.Sid == nil || !u.User.Sid.IsValid() {
		return nil
	}
	sid, err := u.User.Sid.Copy()
	if err != nil {
		return nil
	}
	return sid
})

// ptQGitOwned: p is owned by the current user, which Git for Windows'
// safe.directory check always accepts. Any other owner: let git decide.
func ptQGitOwned(p string) bool {
	user := ptQGitUser()
	if user == nil {
		return false
	}
	sd, err := windows.GetNamedSecurityInfo(p, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	owner, _, err := sd.Owner()
	return err == nil && owner != nil && owner.IsValid() && owner.Equals(user)
}
