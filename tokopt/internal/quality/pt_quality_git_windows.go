//go:build windows

package quality

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

// PtQGitPrefetch runs the capture's git query ahead of time. A caller that
// plans a capture with a dry run and then runs it live puts one in
// PtQCaptureArgs.Git for both calls: a dry run that got as far as the live
// run's git query starts it in the background (so git runs while the rest of
// the plan and the live capture work), and the live run waits for it there.
// A dry run that stops earlier starts nothing, and the live run then asks git
// itself, as without a prefetch. The query, its timeout and its result are
// ptQGitState's.
type PtQGitPrefetch struct {
	once        sync.Once
	done        chan struct{}
	branch, sha *string
}

// NewPtQGitPrefetch is an unstarted prefetch.
func NewPtQGitPrefetch() *PtQGitPrefetch { return &PtQGitPrefetch{done: make(chan struct{})} }

// start runs the query in the background once (later calls do nothing). A
// panic in the query leaves branch and sha nil (no git state) instead of
// killing the hook from a goroutine nothing recovers.
func (g *PtQGitPrefetch) start(cwd string) {
	g.once.Do(func() {
		go func() {
			defer close(g.done)
			defer func() {
				if recover() != nil {
					g.branch, g.sha = nil, nil
				}
			}()
			g.branch, g.sha = ptQGitState(cwd)
		}()
	})
}

// wait is the query's result, started now if no dry run started it.
func (g *PtQGitPrefetch) wait(cwd string) (branch, sha *string) {
	g.start(cwd)
	<-g.done
	return g.branch, g.sha
}

// ptQGitState is continuity._capture_git_state(cwd): (branch, short sha) or
// nils, what `git rev-parse HEAD --abbrev-ref HEAD` prints. The common
// shapes (a checkout or linked worktree on a local drive, HEAD on a branch or
// detached, refs in files) are read from the repository files
// (ptQGitFiles); anything else asks git (2 s timeout).
func ptQGitState(cwd string) (branch, sha *string) {
	if b, s, ok := ptQGitFiles(cwd); ok {
		return b, s
	}
	return ptQGitExec(cwd)
}

// ptQGitExec spawns git: the reference behaviour ptQGitFiles reproduces.
func ptQGitExec(cwd string) (branch, sha *string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "HEAD", "--abbrev-ref", "HEAD")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: PtQCreateNoWindow}
	if cwd != "" {
		cmd.Dir = cwd
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return nil, nil
	}
	lines := strings.Split(strings.ReplaceAll(out.String(), "\r\n", "\n"), "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	if len(lines) < 2 {
		return nil, nil
	}
	if b := strings.TrimSpace(lines[1]); b != "" {
		branch = &b
	}
	if s := strings.TrimSpace(lines[0]); s != "" {
		if len(s) > 7 {
			s = s[:7]
		}
		sha = &s
	}
	return branch, sha
}
