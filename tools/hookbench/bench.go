package main

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"
)

// Report is the JSON written after a run.
type Report struct {
	Mode     string       `json:"mode"`
	Runs     int          `json:"runs"`
	Warmup   int          `json:"warmup"`
	Started  time.Time    `json:"started"`
	Finished time.Time    `json:"finished"`
	Sides    []*Side      `json:"sides"`
	Hooks    []HookResult `json:"hooks"`
}

// HookResult holds the samples of one hook; Samples[i] are side i's runs in
// round order, so Samples[0][k] and Samples[1][k] ran back to back.
type HookResult struct {
	Hook     string            `json:"hook"`
	Samples  [][]Sample        `json:"samples"`
	Stats    []Stats           `json:"stats"`
	Paired   Paired            `json:"paired"`
	Profiles map[string]string `json:"profiles,omitempty"`
	Killed   int               `json:"workers_stopped"`
}

type Stats struct {
	Median, Min, P90, Mean, Stdev, CPUMedian float64
	NonZeroExit                              int
}

// Paired compares B with A round by round.
type Paired struct {
	MedianDeltaMS float64 `json:"median_delta_ms"` // median of B-A
	Ratio         float64 `json:"ratio"`           // median(B)/median(A)
	BFaster       int     `json:"b_faster_rounds"`
	Rounds        int     `json:"rounds"`
	CILowMS       float64 `json:"ci95_low_ms"` // bootstrap CI of the median delta
	CIHighMS      float64 `json:"ci95_high_ms"`
}

func benchHook(cfg *Config, lanes *Lanes, sides []*Side, hook, mode string, runs, warmup int, profile bool, stamp string) (HookResult, error) {
	hr := HookResult{Hook: hook, Samples: make([][]Sample, len(sides))}
	var profFiles [][]string
	if profile {
		profFiles = make([][]string, len(sides))
	}
	prepare := func(s *Side) error {
		hr.Killed += killWorkers(sides)
		if err := lanes.activate(s); err != nil {
			return err
		}
		return copySettings(cfg)
	}
	one := func(s *Side, idx int, timed bool, k int) error {
		if mode == "first" {
			hr.Killed += killWorkers(sides)
			if err := lanes.reset(s); err != nil {
				return err
			}
		}
		if err := prepare(s); err != nil {
			return err
		}
		pf := ""
		if profile && timed {
			pf = filepath.Join(cfg.Out, "prof", fmt.Sprintf("%s-%s-%s-%d.pprof", stamp, hook, s.Name, k))
			os.MkdirAll(filepath.Dir(pf), 0o755)
		}
		smp, err := runHook(cfg, s, hook, pf)
		if err != nil {
			return err
		}
		if timed {
			hr.Samples[idx] = append(hr.Samples[idx], smp)
			if pf != "" {
				if _, err := os.Stat(pf); err == nil {
					profFiles[idx] = append(profFiles[idx], pf)
				}
			}
		}
		return nil
	}
	// Steady: both sides start from the pristine state once, then warm up.
	if mode == "steady" {
		for _, s := range sides {
			hr.Killed += killWorkers(sides)
			if err := lanes.activate(s); err != nil {
				return hr, err
			}
			if err := lanes.reset(s); err != nil {
				return hr, err
			}
		}
		for w := 0; w < warmup; w++ {
			for i, s := range sides {
				if err := one(s, i, false, 0); err != nil {
					return hr, err
				}
			}
		}
	}
	for k := 0; k < runs; k++ {
		order := []int{0, 1}
		if k%2 == 1 {
			order = []int{1, 0}
		}
		for _, i := range order {
			if err := one(sides[i], i, true, k); err != nil {
				return hr, err
			}
		}
	}
	for i := range sides {
		hr.Stats = append(hr.Stats, stats(hr.Samples[i]))
	}
	hr.Paired = paired(hr.Samples[0], hr.Samples[1])
	if profile {
		hr.Profiles = map[string]string{}
		for i, s := range sides {
			if len(profFiles[i]) == 0 {
				continue
			}
			out := filepath.Join(cfg.Out, fmt.Sprintf("prof-%s-%s-%s-%s.pprof", stamp, mode, hook, s.Name))
			args := append([]string{"tool", "pprof", "-proto", "-output", out}, profFiles[i]...)
			if err := exec.Command("go", args...).Run(); err == nil {
				hr.Profiles[s.Name] = out
				for _, f := range profFiles[i] {
					os.Remove(f)
				}
			}
		}
	}
	return hr, nil
}

func copySettings(cfg *Config) error {
	if cfg.SettingsBackup == "" {
		return nil
	}
	raw, err := os.ReadFile(cfg.SettingsBackup)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(cfg.Home, ".claude", "settings.json"), raw, 0o644)
}

func stats(ss []Sample) Stats {
	if len(ss) == 0 {
		return Stats{}
	}
	w := make([]float64, len(ss))
	c := make([]float64, len(ss))
	var st Stats
	for i, s := range ss {
		w[i], c[i] = s.WallMS, s.CPUMS
		st.Mean += s.WallMS
		if s.Exit != 0 {
			st.NonZeroExit++
		}
	}
	st.Mean /= float64(len(w))
	for _, v := range w {
		st.Stdev += (v - st.Mean) * (v - st.Mean)
	}
	if len(w) > 1 {
		st.Stdev = math.Sqrt(st.Stdev / float64(len(w)-1))
	}
	st.Median, st.Min, st.P90 = quantile(w, 0.5), slices.Min(w), quantile(w, 0.9)
	st.CPUMedian = quantile(c, 0.5)
	return st
}

func quantile(v []float64, q float64) float64 {
	s := slices.Clone(v)
	slices.Sort(s)
	pos := q * float64(len(s)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	return s[lo] + (s[hi]-s[lo])*(pos-float64(lo))
}

func paired(a, b []Sample) Paired {
	n := min(len(a), len(b))
	if n == 0 {
		return Paired{}
	}
	d := make([]float64, n)
	var aw, bw []float64
	p := Paired{Rounds: n}
	for i := 0; i < n; i++ {
		d[i] = b[i].WallMS - a[i].WallMS
		if d[i] < 0 {
			p.BFaster++
		}
		aw = append(aw, a[i].WallMS)
		bw = append(bw, b[i].WallMS)
	}
	p.MedianDeltaMS = quantile(d, 0.5)
	if ma := quantile(aw, 0.5); ma > 0 {
		p.Ratio = quantile(bw, 0.5) / ma
	}
	// Bootstrap the median delta (fixed seed: same data, same interval).
	rng := uint64(0x9E3779B97F4A7C15)
	next := func() int {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		return int(rng % uint64(n))
	}
	meds := make([]float64, 2000)
	buf := make([]float64, n)
	for r := range meds {
		for i := range buf {
			buf[i] = d[next()]
		}
		meds[r] = quantile(buf, 0.5)
	}
	p.CILowMS, p.CIHighMS = quantile(meds, 0.025), quantile(meds, 0.975)
	return p
}

func printHook(hr HookResult, an, bn string) {
	a, b, p := hr.Stats[0], hr.Stats[1], hr.Paired
	fmt.Printf("%-19s %s p50=%7.1f min=%7.1f cpu=%7.1f | %s p50=%7.1f min=%7.1f cpu=%7.1f | B-A %+7.1f ms [%+.1f, %+.1f] x%.2f, B faster %d/%d",
		hr.Hook, an, a.Median, a.Min, a.CPUMedian, bn, b.Median, b.Min, b.CPUMedian,
		p.MedianDeltaMS, p.CILowMS, p.CIHighMS, p.Ratio, p.BFaster, p.Rounds)
	if a.NonZeroExit+b.NonZeroExit > 0 {
		fmt.Printf("  NONZERO EXIT a=%d b=%d", a.NonZeroExit, b.NonZeroExit)
	}
	fmt.Println()
}
