package main

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Lanes keeps one copy of every state dir per side. The side that runs has its
// copy at the real path; the other copy waits beside it as <path>.hb-<side>.
// Swapping is two renames, so interleaving costs nothing.
type Lanes struct {
	cfg     *Config
	sides   []*Side
	entries []*laneEntry
	active  *Side
}

type laneEntry struct {
	path    string // the real path under home
	base    string // pristine copy
	pre     string // what was at path before hookbench ran
	hadPre  bool
	holding map[string]string // side name -> parked path
}

func newLanes(cfg *Config, sides []*Side) (*Lanes, error) {
	l, err := newLanesRaw(cfg, sides)
	if err != nil {
		l.close() // put back what was already moved
		return nil, err
	}
	return l, nil
}

func newLanesRaw(cfg *Config, sides []*Side) (*Lanes, error) {
	l := &Lanes{cfg: cfg, sides: sides}
	killWorkers(sides) // left over from an earlier bench, they hold state dirs open
	for i, st := range cfg.State {
		if st.Path == "" || filepath.IsAbs(st.Path) || strings.Contains(st.Path, "..") {
			return l, fmt.Errorf("state path %q: want a path relative to home", st.Path)
		}
		e := &laneEntry{path: filepath.Join(cfg.Home, st.Path), base: st.Base, holding: map[string]string{}}
		e.pre = e.path + ".hb-pre"
		for _, s := range sides {
			e.holding[s.Name] = e.path + ".hb-" + s.Name
		}
		if _, err := os.Stat(e.pre); err == nil {
			return l, fmt.Errorf("%s exists: an earlier run did not finish; move it back to %s by hand", e.pre, e.path)
		}
		if e.base == "" {
			e.base = filepath.Join(cfg.Out, "lanes", fmt.Sprintf("base-%d", i))
			if err := os.MkdirAll(e.path, 0o755); err != nil {
				return l, err
			}
			if err := mirror(e.path, e.base); err != nil {
				return l, err
			}
		}
		if _, err := os.Stat(e.path); err == nil {
			if err := rename(e.path, e.pre); err != nil {
				return l, err
			}
			e.hadPre = true
		}
		l.entries = append(l.entries, e)
	}
	return l, nil
}

// reset restores side s to the pristine state: its plugin data dir and its copy
// of every state dir.
func (l *Lanes) reset(s *Side) error {
	if err := mirror(l.cfg.PluginDataBase, s.DataDir); err != nil {
		return err
	}
	for _, e := range l.entries {
		dst := e.holding[s.Name]
		if l.active == s {
			dst = e.path
		}
		if err := mirror(e.base, dst); err != nil {
			return err
		}
	}
	return nil
}

// activate puts side s's state dirs at the real paths.
func (l *Lanes) activate(s *Side) error {
	if l.active == s {
		return nil
	}
	for _, e := range l.entries {
		if l.active != nil {
			if err := rename(e.path, e.holding[l.active.Name]); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(e.holding[s.Name], 0o755); err != nil {
			return err
		}
		if err := rename(e.holding[s.Name], e.path); err != nil {
			return err
		}
	}
	l.active = s
	return nil
}

// close parks the active side and puts back what was there before. The
// parked copies are bench scratch and are removed.
func (l *Lanes) close() {
	killWorkers(l.sides)
	for _, e := range l.entries {
		if l.active != nil {
			if err := rename(e.path, e.holding[l.active.Name]); err != nil {
				fmt.Fprintln(os.Stderr, "hookbench: restore:", err)
				continue
			}
		}
		if e.hadPre {
			if err := rename(e.pre, e.path); err != nil {
				fmt.Fprintln(os.Stderr, "hookbench: restore:", err)
			}
		}
		for _, h := range e.holding {
			if strings.HasPrefix(strings.ToLower(h), strings.ToLower(l.cfg.Home)+`\`) && strings.Contains(filepath.Base(h), ".hb-") {
				os.RemoveAll(h)
			}
		}
	}
	l.active = nil
}

// rename retries briefly: a process that just exited, an indexer or an
// antivirus scan can hold a handle for a moment.
func rename(from, to string) error {
	return retry(func() error { return os.Rename(from, to) })
}

// mirror makes dst an exact copy of src, like robocopy /MIR: files whose size
// or mtime differ are copied, files missing from src are removed.
func mirror(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	keep := map[string]bool{}
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		keep[strings.ToLower(rel)] = true
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		si, err := d.Info()
		if err != nil {
			return err
		}
		if ti, err := os.Stat(target); err == nil && !ti.IsDir() && ti.Size() == si.Size() && ti.ModTime().Equal(si.ModTime()) {
			return nil
		}
		return retry(func() error { return copyFile(p, target, si) })
	})
	if err != nil {
		return err
	}
	var extra []string
	filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, _ := filepath.Rel(dst, p)
		if rel != "." && !keep[strings.ToLower(rel)] {
			extra = append(extra, p)
			if d.IsDir() {
				return filepath.SkipDir
			}
		}
		return nil
	})
	for _, p := range extra {
		os.Chmod(p, 0o666)
		if err := retry(func() error { return os.RemoveAll(p) }); err != nil {
			return err
		}
	}
	return nil
}

// retry runs f until it succeeds, for about 2 s: a SQLite -shm file stays
// mapped for a moment after the process that mapped it was stopped.
func retry(f func() error) error {
	var err error
	for i := 0; i < 40; i++ {
		if err = f(); err == nil {
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return err
}

func copyFile(src, dst string, si fs.FileInfo) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if ti, err := os.Stat(dst); err == nil && ti.IsDir() {
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
	}
	os.Chmod(dst, 0o666)
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, si.ModTime(), si.ModTime())
}
