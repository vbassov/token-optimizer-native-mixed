package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// Side is one plugin root under test.
type Side struct {
	Name       string `json:"name"`
	Root       string `json:"root"`
	Exe        string `json:"exe"`
	ExeHash    string `json:"exe_sha256"`
	Digest     string `json:"digest"`      // tokopt.exe.digest
	DigestNote string `json:"digest_note"` // source digest check result
	DataDir    string `json:"data_dir"`    // this side's plugin data dir
}

func parseSide(spec string, cfg *Config) (*Side, error) {
	name, root, ok := strings.Cut(spec, "=")
	if !ok || name == "" || root == "" {
		return nil, fmt.Errorf("side %q: want name=plugin-root", spec)
	}
	for _, r := range name {
		if !(r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return nil, fmt.Errorf("side name %q: letters, digits, - and _ only", name)
		}
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	s := &Side{Name: name, Root: root, Exe: filepath.Join(root, "tokopt", "bin", "tokopt.exe")}
	s.DataDir = filepath.Join(cfg.Home, ".claude", "plugins", "data", "hb-"+name)
	return s, nil
}

// identify hashes the binary and checks that its .digest marker matches the
// sources next to it: a mismatch makes the front door treat the binary as stale.
func (s *Side) identify(checkDigest bool) error {
	f, err := os.Open(s.Exe)
	if err != nil {
		return fmt.Errorf("side %s: %w", s.Name, err)
	}
	h := sha256.New()
	_, err = io.Copy(h, f)
	f.Close()
	if err != nil {
		return err
	}
	s.ExeHash = hex.EncodeToString(h.Sum(nil))
	raw, err := os.ReadFile(s.Exe + ".digest")
	if err != nil {
		s.DigestNote = "(no .digest marker: the binary always runs)"
		return nil
	}
	s.Digest = strings.TrimSpace(string(raw))
	if !checkDigest {
		s.DigestNote = "(digest not checked)"
		return nil
	}
	bash, err := findBash()
	if err != nil {
		s.DigestNote = "(digest not checked: " + err.Error() + ")"
		return nil
	}
	cmd := exec.Command(bash, "./source-digest.sh", ".")
	cmd.Dir = filepath.Join(s.Root, "tokopt")
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("side %s: source-digest.sh: %w", s.Name, err)
	}
	src := strings.TrimSpace(string(out))
	if src != s.Digest {
		return fmt.Errorf("side %s: binary digest %s does not match its sources %s: rebuild it and rewrite the .digest marker", s.Name, short(s.Digest), short(src))
	}
	s.DigestNote = "(matches sources)"
	return nil
}

func findBash() (string, error) {
	for _, p := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`} {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	// Not PATH first: C:\Windows\System32\bash.exe is WSL.
	p, err := exec.LookPath("bash")
	if err != nil || strings.Contains(strings.ToLower(p), `\windows\system32\`) {
		return "", fmt.Errorf("Git Bash not found")
	}
	return p, nil
}
