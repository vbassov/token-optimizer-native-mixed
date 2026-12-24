package hookmisc

// Which built-in tools can wait behind ToolSearch (upstream 45577bed0, result
// only). Claude Code sends the full schema of every tool it keeps in front on
// every request. The flush worker counts, over the last 30 days of main
// transcripts, which of those tools were hardly ever called and writes their
// names to tool-loading.json. The desktop mod (src/tool-loading.ts) moves them;
// it does nothing without a fresh file.
//
// Transcripts only grow, so each is read from where the last run stopped. The
// policy is written only when every recent transcript has been read to its end:
// half the evidence could move a tool the other half uses.
//
// TOKEN_OPTIMIZER_TOOL_LOADING=0 stops this step and the mod's half.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/platform"
)

const (
	tlPolicyFile  = "tool-loading.json"
	tlStateFile   = "tool-loading-sessions.json"
	tlReceiptDir  = "tool-loading-receipts"
	tlWindow      = 30 * 24 * time.Hour
	tlReceiptKeep = 60 * 24 * time.Hour
	tlRefresh     = 7 * 24 * time.Hour
	tlBudget      = 3 * time.Second

	// A tool moves when at most 5% of 20 or more sessions that carried it
	// called it, or none of 10 or more. It comes back above 10%: the gap keeps
	// it from flapping, since each change costs a cold tool list.
	tlEnterSessions = 20
	tlNeverSessions = 10

	// A side request (a title, a summary) carries few or no tools.
	tlSideRequestTools = 3
)

// tlKeep stays in front whatever the counts say (KEEP in src/tool-loading.ts).
var tlKeep = []string{"Bash", "Read", "Edit", "Write", "Skill", "ToolSearch", "ReadNotifications", "StructuredOutput"}

var tlName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,199}$`)

// tlSession is what one main transcript showed so far.
type tlSession struct {
	Offset  int64    `json:"offset"`
	Carried []string `json:"carried"` // the first request's tools in front, and those the mod moved
	Used    []string `json:"used"`
}

type tlPolicy struct {
	V       int      `json:"v"`
	BuiltAt int64    `json:"built_at"`
	Tools   []string `json:"tools"`
}

func tlSwitchedOff() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TOKEN_OPTIMIZER_TOOL_LOADING"))) {
	case "0", "false", "off", "no":
		return true
	}
	return false
}

// toolLoading is the flush step.
func (c *flCtx) toolLoading() {
	flSwallow(func() {
		if c.snap == "" || c.home == "" || tlSwitchedOff() || !platform.PgIsRealDir(c.snap) {
			return
		}
		now := time.Now()
		stop := now.Add(tlBudget)
		if !c.end.IsZero() && c.end.Add(-time.Second).Before(stop) {
			stop = c.end.Add(-time.Second)
		}
		tlRun(filepath.Join(c.home, "projects"), c.snap, now, stop)
	})
}

func tlRun(projects, snap string, now, stop time.Time) {
	statePath := filepath.Join(snap, tlStateFile)
	old := map[string]*tlSession{}
	if data, err := os.ReadFile(statePath); err == nil {
		if json.Unmarshal(data, &old) != nil {
			old = map[string]*tlSession{}
		}
	}
	files := tlTranscripts(projects, now.Add(-tlWindow))
	sessions := make(map[string]*tlSession, len(files))
	complete := len(files) > 0
	for _, path := range files {
		s := old[path]
		if s == nil {
			s = &tlSession{}
		}
		if !s.read(path, stop) {
			complete = false
		}
		sessions[path] = s
	}
	if body, err := json.Marshal(sessions); err == nil {
		_ = platform.WriteStringAtomic(statePath, string(body), 0o600)
	}
	receipts := filepath.Join(snap, tlReceiptDir)
	tlPruneReceipts(receipts, now)
	if !complete {
		return
	}

	policyPath := filepath.Join(snap, tlPolicyFile)
	var held tlPolicy
	if data, err := os.ReadFile(policyPath); err == nil {
		_ = json.Unmarshal(data, &held)
	}
	facts := make([]tlSession, 0, len(sessions))
	for path, s := range sessions {
		moved := tlReceiptTools(receipts, strings.TrimSuffix(filepath.Base(path), ".jsonl"))
		facts = append(facts, tlSession{Carried: append(slices.Clone(s.Carried), moved...), Used: s.Used})
	}
	tools := tlDecide(facts, held.Tools)
	if held.V == 1 && slices.Equal(tools, held.Tools) && now.Sub(time.Unix(held.BuiltAt, 0)) < tlRefresh {
		return
	}
	if body, err := json.Marshal(tlPolicy{V: 1, BuiltAt: now.Unix(), Tools: tools}); err == nil {
		_ = platform.WriteStringAtomic(policyPath, string(body), 0o600)
	}
}

// tlDecide is the sorted list of tools to move, never nil. held is the list in
// force.
func tlDecide(sessions []tlSession, held []string) []string {
	carried, used := map[string]int{}, map[string]int{}
	for _, s := range sessions {
		names := slices.Clone(s.Carried)
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			carried[name]++
			if slices.Contains(s.Used, name) {
				used[name]++
			}
		}
	}
	out := []string{}
	for name, seen := range carried {
		if !tlMovable(name) {
			continue
		}
		hits := used[name]
		enters := seen >= tlEnterSessions && hits*20 <= seen || seen >= tlNeverSessions && hits == 0
		stays := seen >= tlNeverSessions && hits*10 <= seen && slices.Contains(held, name)
		if enters || stays {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// tlMovable: an MCP tool in front was put there by its server or the user.
func tlMovable(name string) bool {
	return tlName.MatchString(name) && !strings.HasPrefix(name, "mcp__") && !slices.Contains(tlKeep, name)
}

// tlTranscripts lists the main transcripts changed since cut.
func tlTranscripts(projects string, cut time.Time) []string {
	var out []string
	dirs, _ := os.ReadDir(projects)
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(projects, d.Name()))
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".jsonl") || strings.HasPrefix(f.Name(), "agent-") {
				continue
			}
			if info, err := f.Info(); err == nil && info.ModTime().After(cut) {
				out = append(out, filepath.Join(projects, d.Name(), f.Name()))
			}
		}
	}
	return out
}

var (
	tlMarkShape = []byte(`"api-request-shape"`)
	tlMarkUse   = []byte(`"tool_use"`)
)

// read goes on from s.Offset to the end of the file. false: stopped early, by
// the clock or an error; what was read counts and the next run goes on there.
func (s *tlSession) read(path string, stop time.Time) bool {
	f, err := os.Open(path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return false
	}
	if st.Size() < s.Offset { // rewritten, not appended to
		*s = tlSession{}
	}
	if st.Size() == s.Offset {
		return true
	}
	if _, err := f.Seek(s.Offset, io.SeekStart); err != nil {
		return false
	}
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		if !time.Now().Before(stop) {
			return false
		}
		line, err := r.ReadBytes('\n')
		if err != nil {
			return errors.Is(err, io.EOF) // a last line still being written waits for the next run
		}
		s.Offset += int64(len(line))
		s.note(line)
	}
}

// note takes the tools of one transcript line.
func (s *tlSession) note(line []byte) {
	shape := s.Carried == nil && bytes.Contains(line, tlMarkShape)
	if !shape && !bytes.Contains(line, tlMarkUse) {
		return
	}
	var row struct {
		Type        string `json:"type"`
		IsSidechain bool   `json:"isSidechain"`
		Shape       struct {
			Tools []struct {
				Name  string `json:"name"`
				Defer bool   `json:"defer_loading"`
			} `json:"tools"`
		} `json:"shape"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &row) != nil || row.IsSidechain {
		return
	}
	if shape && row.Type == "api-request-shape" {
		var front []string
		for _, t := range row.Shape.Tools {
			if !t.Defer {
				front = append(front, t.Name)
			}
		}
		if len(front) > tlSideRequestTools {
			s.Carried = front
		}
		return
	}
	if row.Type != "assistant" {
		return
	}
	var blocks []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(row.Message.Content, &blocks) != nil {
		return
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && b.Name != "" && !slices.Contains(s.Used, b.Name) {
			s.Used = append(s.Used, b.Name)
		}
	}
}

// tlReceiptTools is what the mod moved in one session: carried, though no
// longer in front.
func tlReceiptTools(dir, session string) []string {
	data, err := os.ReadFile(filepath.Join(dir, session+".json"))
	if err != nil {
		return nil
	}
	var receipt struct {
		V     int      `json:"v"`
		Tools []string `json:"tools"`
	}
	if json.Unmarshal(data, &receipt) != nil || receipt.V != 1 {
		return nil
	}
	return receipt.Tools
}

func tlPruneReceipts(dir string, now time.Time) {
	if !platform.PgIsRealDir(dir) {
		return
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		if info, err := f.Info(); err == nil && now.Sub(info.ModTime()) > tlReceiptKeep {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}
