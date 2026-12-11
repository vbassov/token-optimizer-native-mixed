package main

// col_ctx.go (P2): the `tokopt compute` context built natively, in place of
// native_compute._write_ctx (native_compute.py:111-193): rate cards per model
// string (col_ctx_price.go), the installed skills sessions._resolve_installed_skill
// reads (the skills half of audit.measure_components, audit.py:762-860, with
// runtime._skill_scan_dirs / _project_claude_dir, runtime.py:766-806), and the
// UTC-offset table of native_compute._tz_table built from Go's time.Local
// (Windows: GetTimeZoneInformation, the current rule for every year, as the
// C runtime's localtime does), or from the C runtime's own reading of TZ when
// that is set (platform.ColTZWall, mt_crttz_windows.go).
//
// One context per process (collect is one process): cards are added for the
// model strings transcript.ComputeSession asks for, and transcript.ComputeCtx.prepare re-run.

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/prices"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/store"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/transcript"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// colCtxState is the process's context and what it was built from.
type colCtxState struct {
	e      *store.ColEnv
	ctx    *transcript.ComputeCtx
	tier   string
	cards  prices.ColPrices // PRICING_TIERS, loaded on the first card
	loaded bool
}

var colCtxCur *colCtxState

func (s *colCtxState) prices() prices.ColPrices {
	if !s.loaded {
		s.cards = prices.ColLoadPrices(s.e)
		s.loaded = true
	}
	return s.cards
}

// colCtxFor is the context state of e (built on first use).
func colCtxFor(e *store.ColEnv) *colCtxState {
	if colCtxCur != nil && colCtxCur.e == e {
		return colCtxCur
	}
	wall := platform.ColTZWall(e.LookupEnv("TZ")) // a TZ the C runtime reads itself
	s := &colCtxState{e: e, tier: pricingTier(e.Env)}
	ctx := &transcript.ComputeCtx{V: 1, Models: map[string]*transcript.PriceCard{}}
	ctx.Skills.OK, ctx.Skills.Names, ctx.Skills.NameToDir = colScanSkills(e)
	ctx.TZ, ctx.TZMax = colTZTable(wall, e.Now)
	ctx.Prepare()
	s.ctx = ctx
	colCtxCur = s
	return s
}

// colBuildComputeCtx is the context for e with cards for models (added to
// the cards it already has).
func colBuildComputeCtx(e *store.ColEnv, models []string) *transcript.ComputeCtx {
	s := colCtxFor(e)
	added := false
	for _, m := range models {
		if _, ok := s.ctx.Models[m]; !ok {
			s.ctx.Models[m] = s.prices().Card(m, s.tier)
			added = true
		}
	}
	if added {
		s.ctx.Prepare()
	}
	return s.ctx
}

// ---- time zone ------------------------------------------------------------------

// colTZTable is native_compute._tz_table() at now: [first second, UTC offset]
// from 2015-01-01 UTC, stepping one day and bisecting each change. wall is
// platform.ColTZWall's local time for a TZ the C runtime reads itself; nil is Go's
// time.Local (TZ unset or empty: the Windows zone the C runtime asks for).
func colTZTable(wall func(int64) int64, now time.Time) ([][2]int64, int64) {
	offset := func(t int64) int64 {
		if wall != nil {
			return wall(t) - t
		}
		_, o := time.Unix(t, 0).In(time.Local).Zone()
		return int64(o)
	}
	start := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	end := (colFloorDiv(now.Unix(), 86400) + 401) * 86400
	t, cur := start, offset(start)
	table := [][2]int64{{start, cur}}
	for t < end {
		nxt := t + 86400
		if o := offset(nxt); o != cur {
			lo, hi := t, nxt
			for hi-lo > 1 {
				mid := colFloorDiv(lo+hi, 2)
				if offset(mid) == cur {
					lo = mid
				} else {
					hi = mid
				}
			}
			table = append(table, [2]int64{hi, o})
			cur = o
		}
		t = nxt
	}
	return table, end
}

func colFloorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// ---- installed skills -------------------------------------------------------------

// colSkillScanDirs is runtime._skill_scan_dirs().
func colSkillScanDirs(e *store.ColEnv) []string {
	dirs := []string{filepath.Join(e.ClaudeDir, "skills")}
	if e.Cwd == "" {
		return dirs
	}
	proj := filepath.Join(e.Cwd, ".claude")
	lst, lerr := os.Lstat(proj)
	if !colIsDir(proj) || lerr != nil || lst.Mode()&os.ModeSymlink != 0 {
		return dirs
	}
	if !colSamePath(colResolve(proj), colResolve(e.ClaudeDir)) {
		dirs = append(dirs, filepath.Join(proj, "skills"))
	}
	return dirs
}

// colResolve is Path.resolve() (strict=False).
func colResolve(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if a, err := filepath.Abs(p); err == nil {
		return a
	}
	return p
}

// colScanSkills is measure_components()["skills"] names / name_to_dir.
// ok=false is a scan that raises (an unlistable skills dir): Python's
// _resolve_installed_skill then resolves nothing.
func colScanSkills(e *store.ColEnv) (ok bool, names []string, nameToDir map[string]string) {
	nameToDir = map[string]string{}
	seen := map[string]bool{}
	for _, sdir := range colSkillScanDirs(e) {
		if _, err := os.Stat(sdir); err != nil {
			continue
		}
		ents, err := colListDir(sdir)
		if err != nil {
			return false, []string{}, map[string]string{}
		}
		// sorted(iterdir()): WindowsPath order compares lowered parts.
		sort.SliceStable(ents, func(a, b int) bool {
			return strings.ToLower(ents[a].Name()) < strings.ToLower(ents[b].Name())
		})
		for _, it := range ents {
			item := filepath.Join(sdir, it.Name())
			skillMD := filepath.Join(item, "SKILL.md")
			if !colIsDir(item) {
				continue
			}
			if _, err := os.Stat(skillMD); err != nil {
				continue
			}
			if !seen[it.Name()] {
				seen[it.Name()] = true
				names = append(names, it.Name())
			}
			content, readable := colReadTextPrefix(skillMD, 4000)
			if !readable || !strings.HasPrefix(content, "---") {
				continue
			}
			end := strings.Index(content[3:], "---")
			if end < 0 {
				continue
			}
			for _, line := range strings.Split(content[3:3+end], "\n") {
				stripped := pyx.StripSpace(line)
				if !strings.HasPrefix(stripped, "name:") {
					continue
				}
				fm := strings.Trim(strings.Trim(pyx.StripSpace(stripped[5:]), `"`), "'")
				if fm != "" && fm != it.Name() {
					nameToDir[fm] = it.Name()
				}
			}
		}
	}
	sort.Strings(names)
	if names == nil {
		names = []string{}
	}
	return true, names, nameToDir
}

// colReadTextPrefix is open(p, encoding="utf-8").read(n) (universal
// newlines): readable=false when Python raises OSError or
// UnicodeDecodeError. TextIOWrapper decodes 8192-byte chunks until it holds
// n characters, so only bytes in those chunks can raise.
func colReadTextPrefix(p string, n int) (string, bool) {
	f, err := os.Open(p)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var buf []byte
	chunk := make([]byte, 8192)
	good := 0 // bytes of buf that decode (a trailing partial sequence waits)
	for {
		k, err := io.ReadFull(f, chunk)
		eof := k == 0
		buf = append(buf, chunk[:k]...)
		for good < len(buf) {
			r, size := utf8.DecodeRune(buf[good:])
			if r == utf8.RuneError && size <= 1 {
				if !eof && !utf8.FullRune(buf[good:]) {
					break // incomplete at the chunk end: decoded with the next chunk
				}
				return "", false
			}
			good += size
		}
		if eof {
			if good < len(buf) {
				return "", false
			}
			break
		}
		text := colUniversalNewlines(string(buf[:good]))
		if strings.HasSuffix(text, "\n") && strings.HasSuffix(string(buf[:good]), "\r") {
			text = text[:len(text)-1] // a trailing "\r" waits for a possible "\n"
		}
		if utf8.RuneCountInString(text) >= n {
			break
		}
		if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
			return "", false
		}
	}
	return pyx.RuneHead(colUniversalNewlines(string(buf[:good])), n), true
}

// colUniversalNewlines is text-mode newline translation ("\r\n", "\r" -> "\n").
func colUniversalNewlines(s string) string {
	if !strings.Contains(s, "\r") {
		return s
	}
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// colReasonSlug turns a fallback reason into a hand-off reason suffix.
func colReasonSlug(s string) string {
	b := []byte(strings.ToLower(s))
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9') {
			b[i] = '_'
		}
	}
	if len(b) > 60 {
		b = b[:60]
	}
	return string(b)
}
