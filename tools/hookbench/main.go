// Command hookbench times tokopt hooks of two plugin roots against each other
// (A/B) on a sandbox copy of real data. It replaces the PowerShell bench
// scripts: the roots are explicit, the binary of each side is checked before
// anything runs, and the two sides run interleaved (A B, B A, A B, ...) so a
// change in machine load hits both sides alike.
//
// Each side keeps its own state: its own plugin data dir, and its own copy of
// every state dir in the config (swapped in by renaming, which is instant), so
// one side never reads what the other wrote.
//
// It never touches the real home: every path comes from the config, and it
// only stops tokopt processes whose image lies under one of the two roots.
//
//	hookbench -config bench.json -a old=C:\x\plugin -b new=C:\x\wt-main
//	hookbench -config bench.json -a ... -b ... -mode first -runs 6
//	hookbench -config bench.json -a ... -b ... -hooks stop,ups -profile
//
// Windows only. Build: go build -o hookbench.exe . (in tools/hookbench).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Config holds the machine-specific paths (keep it out of the repo).
type Config struct {
	Home           string       `json:"home"`             // sandbox home (USERPROFILE)
	Work           string       `json:"work"`             // cwd of the hooks
	Stdin          string       `json:"stdin"`            // dir of <payload>.json files
	PluginDataBase string       `json:"plugin_data_base"` // pristine plugin data dir
	SettingsBackup string       `json:"settings_backup"`  // copied to <home>\.claude\settings.json before each run
	Out            string       `json:"out"`              // results, profiles, lane state
	Affinity       string       `json:"affinity"`         // CPU mask, e.g. "0xFF" (P-cores)
	State          []StateEntry `json:"state"`            // per-side state dirs under home
}

// StateEntry is a dir under home that hooks write. Base is its pristine copy;
// empty means "as it is when hookbench starts".
type StateEntry struct {
	Path string `json:"path"` // relative to home
	Base string `json:"base"`
}

type hookDef struct {
	args    []string
	payload string
}

var hookDefs = map[string]hookDef{
	"pretool-read":       {[]string{"read-cache", "--quiet"}, "pretool-read"},
	"posttool-read":      {[]string{"post-tool-use"}, "posttool-read"},
	"posttool-bash":      {[]string{"post-tool-use"}, "posttool-bash"},
	"ups":                {[]string{"user-prompt-submit"}, "ups"},
	"stop":               {[]string{"stop"}, "stop"},
	"sessionstart":       {[]string{"session-start"}, "sessionstart"},
	"precompact-capture": {[]string{"measure", "compact-capture", "--trigger", "auto", "--quiet"}, "precompact"},
	"postcompact":        {[]string{"measure", "quality-cache", "--force", "--quiet"}, "postcompact"},
}

var steadyOrder = []string{"pretool-read", "posttool-read", "posttool-bash", "ups", "stop", "sessionstart", "precompact-capture", "postcompact"}
var firstOrder = []string{"stop", "sessionstart", "ups"}

func main() {
	cfgPath := flag.String("config", "", "config JSON (required)")
	aSpec := flag.String("a", "", "side A: name=plugin-root")
	bSpec := flag.String("b", "", "side B: name=plugin-root")
	mode := flag.String("mode", "steady", "steady (warm state) or first (state restored before every run)")
	runs := flag.Int("runs", 10, "timed runs per side and hook")
	warmup := flag.Int("warmup", 2, "untimed runs per side and hook (steady mode)")
	hooksFlag := flag.String("hooks", "", "comma-separated hooks (default: all in steady, stop,sessionstart,ups in first)")
	profile := flag.Bool("profile", false, "write a merged CPU profile per side and hook (slows the runs)")
	allowSame := flag.Bool("allow-same", false, "allow both sides to run the same binary (A/A noise check)")
	noDigest := flag.Bool("no-digest-check", false, "skip the source-digest check")
	flag.Parse()

	if err := run(*cfgPath, *aSpec, *bSpec, *mode, *runs, *warmup, *hooksFlag, *profile, *allowSame, *noDigest); err != nil {
		fmt.Fprintln(os.Stderr, "hookbench:", err)
		os.Exit(1)
	}
}

func run(cfgPath, aSpec, bSpec, mode string, runs, warmup int, hooksFlag string, profile, allowSame, noDigest bool) error {
	if cfgPath == "" || aSpec == "" || bSpec == "" {
		return fmt.Errorf("-config, -a and -b are required")
	}
	if mode != "steady" && mode != "first" {
		return fmt.Errorf("-mode must be steady or first")
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		return err
	}
	a, err := parseSide(aSpec, cfg)
	if err != nil {
		return err
	}
	b, err := parseSide(bSpec, cfg)
	if err != nil {
		return err
	}
	if a.Name == b.Name {
		return fmt.Errorf("the two sides need different names")
	}
	sides := []*Side{a, b}
	for _, s := range sides {
		if err := s.identify(!noDigest); err != nil {
			return err
		}
		fmt.Printf("side %-6s root=%s exe-sha256=%s digest=%s %s\n", s.Name, s.Root, s.ExeHash[:12], short(s.Digest), s.DigestNote)
	}
	if a.ExeHash == b.ExeHash && !allowSame {
		return fmt.Errorf("both sides run the same binary (sha256 %s); pass -allow-same for an A/A check", a.ExeHash[:12])
	}

	hooks := steadyOrder
	if mode == "first" {
		hooks = firstOrder
	}
	if hooksFlag != "" {
		hooks = nil
		for _, h := range strings.Split(hooksFlag, ",") {
			h = strings.TrimSpace(h)
			if _, ok := hookDefs[h]; !ok {
				return fmt.Errorf("unknown hook %q", h)
			}
			hooks = append(hooks, h)
		}
	}

	if err := pinSelf(cfg.Affinity); err != nil {
		return err
	}
	lanes, err := newLanes(cfg, sides)
	if err != nil {
		return err
	}
	defer lanes.close()

	stamp := time.Now().Format("20060102-150405")
	report := Report{Mode: mode, Runs: runs, Warmup: warmup, Started: time.Now(), Sides: sides}
	fmt.Printf("mode=%s runs=%d warmup=%d hooks=%s\n", mode, runs, warmup, strings.Join(hooks, ","))
	for _, h := range hooks {
		hr, err := benchHook(cfg, lanes, sides, h, mode, runs, warmup, profile, stamp)
		if err != nil {
			return fmt.Errorf("%s: %w", h, err)
		}
		report.Hooks = append(report.Hooks, hr)
		printHook(hr, a.Name, b.Name)
	}
	report.Finished = time.Now()
	path := filepath.Join(cfg.Out, fmt.Sprintf("hookbench-%s-%s-%s-vs-%s.json", stamp, mode, a.Name, b.Name))
	if err := writeJSON(path, report); err != nil {
		return err
	}
	fmt.Println("results:", path)
	return nil
}

func loadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for name, v := range map[string]string{"home": c.Home, "work": c.Work, "stdin": c.Stdin, "plugin_data_base": c.PluginDataBase, "out": c.Out} {
		if v == "" {
			return nil, fmt.Errorf("config: %s is required", name)
		}
	}
	real, _ := os.UserHomeDir()
	if real != "" && strings.EqualFold(filepath.Clean(real), filepath.Clean(c.Home)) {
		return nil, fmt.Errorf("config: home is the real home %s; use a sandbox copy", real)
	}
	return &c, os.MkdirAll(c.Out, 0o755)
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, raw, 0o644)
}

func short(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
