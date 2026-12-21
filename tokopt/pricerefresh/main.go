// Command pricerefresh rebuilds the bundled Claude model price table,
// skills/token-optimizer/pricing/prices.json. It runs in CI
// (.github/workflows/refresh-prices.yml), never on a user's machine, and is not
// part of tokopt: the plugin only reads the generated file, so it makes no
// network calls at run time.
//
// Sources: Anthropic's pricing page (markdown), which wins, and the Anthropic
// entries of the LiteLLM community feed, which fill in when the page cannot be
// read.
//
// A model the sources stop listing keeps its last card: old transcripts still
// need it.
//
// Exit codes: 0 unchanged; 11 only new models, each on Anthropic's own page (CI
// may release it); 10 other small changes and 3 a rate moved beyond 2x or was
// removed (both go to a human, 3 with a warning); 1 error (nothing written);
// 2 bad arguments.
//
// "pricerefresh release" is the other half (release.go): it bumps the plugin's
// patch version for a refresh that exited 11.
//
// Run it from the repository root, or pass --prices.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	defaultPrices = "skills/token-optimizer/pricing/prices.json"
	litellmURL    = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	anthropicURL  = "https://platform.claude.com/docs/en/about-claude/pricing.md"

	maxDownloadBytes = 40 * 1024 * 1024
	schema           = 1
	maxRate          = 1000.0 // $/MTok; anything above is a parse error, not a price
	guardRatio       = 2.0    // a move beyond 2x either way needs a human
	minModels        = 3      // fewer means the sources could not be read (two retired cards are built in)
	longContextInput = 100_000
	longContextKeys  = "_above_100k_tokens" // LiteLLM field suffix
)

// ---- ordered cards -------------------------------------------------------------

// num is a rate. isInt keeps an integer written as one ("0", not "0.0").
type num struct {
	f     float64
	isInt bool
}

func (n num) String() string {
	if n.isInt {
		return strconv.FormatFloat(n.f, 'f', -1, 64)
	}
	if a := math.Abs(n.f); a != 0 && (a < 1e-4 || a >= 1e16) {
		return strconv.FormatFloat(n.f, 'e', -1, 64)
	}
	s := strconv.FormatFloat(n.f, 'f', -1, 64)
	if !strings.Contains(s, ".") {
		s += ".0"
	}
	return s
}

func flt(f float64) num { return num{f: f} }

// round6 rounds to 6 decimals, correctly (half-even on the exact binary value).
func round6(f float64) float64 {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'f', 6, 64), 64)
	return r
}

type field struct {
	name string
	v    num
}

// card is one model's rates, in the order they are written.
type card []field

func (c card) get(name string) (num, bool) {
	for _, f := range c {
		if f.name == name {
			return f.v, true
		}
	}
	return num{}, false
}

func (c *card) setDefault(name string, v num) {
	if _, ok := c.get(name); !ok {
		*c = append(*c, field{name, v})
	}
}

func (c card) equal(o card) bool {
	if len(c) != len(o) {
		return false
	}
	for _, f := range c {
		if v, ok := o.get(f.name); !ok || v.f != f.v.f {
			return false
		}
	}
	return true
}

// String is the form used in the change summary.
func (c card) String() string {
	parts := make([]string, len(c))
	for i, f := range c {
		parts[i] = "'" + f.name + "': " + f.v.String()
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

// table is a section: model key to card, in insertion order.
type table struct {
	keys  []string
	cards map[string]card
}

func newTable() *table { return &table{cards: map[string]card{}} }

func (t *table) put(key string, c card) {
	if _, ok := t.cards[key]; !ok {
		t.keys = append(t.keys, key)
	}
	t.cards[key] = c
}

func (t *table) delete(key string) {
	delete(t.cards, key)
	t.keys = slices.DeleteFunc(t.keys, func(k string) bool { return k == key })
}

type document struct{ anthropic, longContext *table }

type namedTable struct {
	name string
	t    *table
}

func (d document) sections() []namedTable {
	return []namedTable{{"anthropic", d.anthropic}, {"anthropic_long_context", d.longContext}}
}

// ---- JSON ----------------------------------------------------------------------

type member struct {
	key string
	raw json.RawMessage
}

// members is the key/value pairs of a JSON object, in file order.
func members(raw []byte) ([]member, error) {
	if !json.Valid(raw) {
		return nil, errors.New("invalid JSON")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, err := d.Token(); err != nil || t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out []member
	for d.More() {
		t, err := d.Token()
		if err != nil {
			return nil, err
		}
		key, ok := t.(string)
		if !ok {
			return nil, errors.New("object key is not a string")
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, member{key, v})
	}
	return out, nil
}

func parseNum(raw json.RawMessage) (num, bool) {
	s := string(bytes.TrimSpace(raw))
	if s == "" || !(s[0] == '-' || s[0] >= '0' && s[0] <= '9') {
		return num{}, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return num{}, false
	}
	return num{f, !strings.ContainsAny(s, ".eE")}, true
}

// readTable reads one section of a price file; null or missing is empty.
func readTable(raw json.RawMessage) (*table, error) {
	t := newTable()
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return t, nil
	}
	cards, err := members(raw)
	if err != nil {
		return nil, err
	}
	for _, m := range cards {
		fields, err := members(m.raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.key, err)
		}
		var c card
		for _, f := range fields {
			v, ok := parseNum(f.raw)
			if !ok {
				return nil, fmt.Errorf("%s.%s is not a number", m.key, f.key)
			}
			c = append(c, field{f.key, v})
		}
		t.put(m.key, c)
	}
	return t, nil
}

// readDocument reads a price file and its generated_at stamp.
func readDocument(raw []byte) (document, string, error) {
	top, err := members(raw)
	if err != nil {
		return document{}, "", err
	}
	byKey := map[string]json.RawMessage{}
	for _, m := range top {
		byKey[m.key] = m.raw
	}
	var d document
	if d.anthropic, err = readTable(byKey["anthropic"]); err != nil {
		return document{}, "", fmt.Errorf("anthropic: %w", err)
	}
	if d.longContext, err = readTable(byKey["anthropic_long_context"]); err != nil {
		return document{}, "", fmt.Errorf("anthropic_long_context: %w", err)
	}
	var stamp string
	_ = json.Unmarshal(byKey["generated_at"], &stamp)
	return d, stamp, nil
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// render is the file's exact text: one space per level, rates with a decimal point.
func render(d document, generatedAt string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "{\n \"schema\": %d,\n \"units\": \"USD per million tokens\",\n", schema)
	fmt.Fprintf(&b, " \"sources\": {\n  \"claude\": %s,\n  \"claude_fallback\": %s\n },\n", quote(anthropicURL), quote(litellmURL))
	fmt.Fprintf(&b, " \"thresholds\": {\n  \"anthropic_long_context_input\": %d\n },\n", longContextInput)
	for _, s := range d.sections() {
		fmt.Fprintf(&b, " %s: {", quote(s.name))
		for i, key := range s.t.keys {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, "\n  %s: {", quote(key))
			for j, f := range s.t.cards[key] {
				if j > 0 {
					b.WriteString(",")
				}
				fmt.Fprintf(&b, "\n   %s: %s", quote(f.name), f.v)
			}
			b.WriteString("\n  }")
		}
		if len(s.t.keys) > 0 {
			b.WriteString("\n ")
		}
		b.WriteString("},\n")
	}
	fmt.Fprintf(&b, " \"generated_at\": %s\n}\n", quote(generatedAt))
	return []byte(b.String())
}

// ---- sources -------------------------------------------------------------------

// Family fallback cards, used only for ids with no parseable generation (e.g. a
// bare "opus" alias). Kept on the long-standing representative so an alias never
// silently changes price when a new generation ships.
var familyRepresentatives = []struct{ family, model string }{
	{"fable", "claude-fable-5"},
	{"opus", "claude-opus-5"},
	{"sonnet", "claude-sonnet-5"},
	{"sonnet_legacy", "claude-sonnet-4-6"},
	{"haiku", "claude-haiku-4-5"},
}

func rates(input, output, cacheRead, cacheWrite, cacheWrite1h float64) card {
	return card{{"input", flt(input)}, {"output", flt(output)}, {"cache_read", flt(cacheRead)},
		{"cache_write", flt(cacheWrite)}, {"cache_write_1h", flt(cacheWrite1h)}}
}

// Retired models no source lists any more, at their final published rates, so
// old transcripts still price correctly. A live source always wins.
var retiredCards = []struct {
	key string
	c   card
}{
	{"opus_3", rates(15, 75, 1.5, 18.75, 30)},
	{"haiku_3", rates(0.25, 1.25, 0.03, 0.3, 0.5)},
}

var (
	claudeIDRe = regexp.MustCompile(`^claude-(fable|mythos|opus|sonnet|haiku)-(\d+)(?:-(\d{1,2}))?$`)
	// [\s\p{Z}] also takes the no-break spaces a web page may carry.
	rowRe    = regexp.MustCompile(`^\|[\s\p{Z}]*Claude ([A-Za-z]+) (\d+)(?:\.(\d+))?\b[^|]*\|(.*)\|[\s\p{Z}]*$`)
	lcRowRe  = regexp.MustCompile(`^\|[\s\p{Z}]*Claude ([A-Za-z]+) (\d+)(?:\.(\d+))?[^|]*?\(for prompts over 100,000 tokens\)[\s\p{Z}]*\|(.*)\|[\s\p{Z}]*$`)
	dollarRe = regexp.MustCompile(`\$([0-9]+(?:\.[0-9]+)?)`)
	keyRe    = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

func cardKey(family, major, minor string) string {
	if minor != "" {
		return family + "_" + major + "_" + minor
	}
	return family + "_" + major
}

func claudeCardKey(modelID string) (string, bool) {
	m := claudeIDRe.FindStringSubmatch(modelID)
	if m == nil {
		return "", false
	}
	return cardKey(m[1], m[2], m[3]), true
}

// perMTok turns the feed's USD per token into USD per million tokens.
func perMTok(raw json.RawMessage) (num, bool) {
	n, ok := parseNum(raw)
	if !ok || math.IsInf(n.f, 0) || n.f < 0 {
		return num{}, false
	}
	return num{round6(n.f * 1_000_000), n.isInt}, true
}

// litellmCards reads the feed's Anthropic entries; suffix selects the
// long-context fields.
func litellmCards(feed []member, suffix string) *table {
	out := newTable()
	for _, m := range feed {
		fields, err := members(m.raw)
		if err != nil {
			continue
		}
		entry := map[string]json.RawMessage{}
		for _, f := range fields {
			entry[f.key] = f.raw
		}
		var provider string
		if json.Unmarshal(entry["litellm_provider"], &provider) != nil || provider != "anthropic" {
			continue
		}
		key, ok := claudeCardKey(m.key)
		if !ok {
			continue
		}
		var c card
		for _, f := range []struct{ name, source string }{
			{"input", "input_cost_per_token"},
			{"output", "output_cost_per_token"},
			{"cache_read", "cache_read_input_token_cost"},
			{"cache_write", "cache_creation_input_token_cost"},
		} {
			if v, ok := perMTok(entry[f.source+suffix]); ok {
				c = append(c, field{f.name, v})
			}
		}
		input, hasInput := c.get("input")
		if _, hasOutput := c.get("output"); !hasInput || !hasOutput {
			continue
		}
		oneHour, ok := perMTok(entry["cache_creation_input_token_cost_above_1hr"+suffix])
		if !ok {
			oneHour = num{round6(input.f * 2), input.isInt}
		}
		c.setDefault("cache_write_1h", oneHour)
		c.setDefault("cache_read", flt(round6(input.f*0.1)))
		c.setDefault("cache_write", flt(round6(input.f*1.25)))
		out.put(key, c)
	}
	return out
}

// officialCards parses the page's model table: input | 5m write | 1h write |
// cache read | output. Long-context pricing is listed as sibling rows.
func officialCards(markdown string, longContext bool) *table {
	out := newTable()
	lines := strings.FieldsFunc(markdown, func(r rune) bool {
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			return true
		}
		return false
	})
	for _, line := range lines {
		re := rowRe
		if longContext {
			re = lcRowRe
		} else if strings.Contains(line, "(for prompts over") {
			continue
		}
		m := re.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		c := rowCard(m[4])
		if c == nil {
			continue // fast-mode, batch and other side tables have another shape
		}
		key := cardKey(strings.ToLower(m[1]), m[2], m[3])
		if _, seen := out.cards[key]; seen {
			continue // first table wins
		}
		out.put(key, c)
	}
	return out
}

// rowCard reads the five price cells of a model row, nil for any other shape.
func rowCard(rest string) card {
	var prices []float64
	cells := strings.Split(rest, "|")
	for _, cell := range cells {
		if found := dollarRe.FindStringSubmatch(cell); found != nil {
			p, _ := strconv.ParseFloat(found[1], 64)
			prices = append(prices, p)
		}
	}
	if len(cells) != 5 || len(prices) != 5 {
		return nil
	}
	return card{{"input", flt(prices[0])}, {"cache_write", flt(prices[1])}, {"cache_write_1h", flt(prices[2])},
		{"cache_read", flt(prices[3])}, {"output", flt(prices[4])}}
}

// ---- build, validate, guard ----------------------------------------------------

// override lays the official cards over the feed's, noting every disagreement.
func override(base, official *table, label string, notes *[]string) {
	for _, key := range official.keys {
		c := official.cards[key]
		if prior, ok := base.cards[key]; ok && slices.ContainsFunc(c, func(f field) bool {
			p, _ := prior.get(f.name)
			return math.Abs(p.f-f.v.f) > 1e-9
		}) {
			*notes = append(*notes, fmt.Sprintf("Claude %s%s: official page overrides LiteLLM %s -> %s", key, label, prior, c))
		}
		base.put(key, c)
	}
}

func build(feed []member, officialMD string) (document, []string) {
	var notes []string
	claude, lc := litellmCards(feed, ""), litellmCards(feed, longContextKeys)
	if officialMD != "" {
		official := officialCards(officialMD, false)
		if len(official.keys) < 5 {
			notes = append(notes, "Anthropic page parsed fewer than 5 models; kept the LiteLLM Claude rates.")
		} else {
			override(claude, official, "", &notes)
			override(lc, officialCards(officialMD, true), " long-context", &notes)
		}
	} else {
		notes = append(notes, "Anthropic pricing page unavailable; Claude rates from LiteLLM only.")
	}
	for _, r := range retiredCards {
		if _, ok := claude.cards[r.key]; !ok {
			claude.put(r.key, slices.Clone(r.c))
		}
	}
	for _, f := range familyRepresentatives {
		key, _ := claudeCardKey(f.model)
		if c, ok := claude.cards[key]; ok {
			claude.put(f.family, slices.Clone(c))
		}
	}
	slices.Sort(claude.keys)
	slices.Sort(lc.keys)
	d := document{claude, lc}
	return d, append(notes, dropBadCards(d)...)
}

func inRange(f float64) bool { return f >= 0 && f <= maxRate } // false for NaN

// dropBadCards drops cards with an absurd rate instead of failing the whole
// refresh. A dropped card that was already shipped trips the removal alarm.
func dropBadCards(d document) []string {
	var dropped []string
	for _, s := range d.sections() {
		for _, key := range slices.Clone(s.t.keys) {
			var bad []string
			for _, f := range s.t.cards[key] {
				if !inRange(f.v.f) {
					bad = append(bad, f.name)
				}
			}
			if bad != nil {
				dropped = append(dropped, droppedPrefix(s.name, key)+" out-of-range "+strings.Join(bad, ", "))
				s.t.delete(key)
			}
		}
	}
	return dropped
}

func droppedPrefix(section, key string) string {
	return fmt.Sprintf("dropped %s.%s:", section, key)
}

// keepRetired carries over the shipped cards of models no source lists any more.
// A card dropped for an absurd rate, or a long-context card whose model is still
// listed, is not a retirement: those stay missing, and guard reports them.
func keepRetired(old, updated document, notes []string) []string {
	retired := map[string]bool{}
	for _, key := range old.anthropic.keys {
		_, listed := updated.anthropic.cards[key]
		if !listed && !slices.ContainsFunc(notes, func(n string) bool {
			return strings.HasPrefix(n, droppedPrefix("anthropic", key))
		}) {
			retired[key] = true
			updated.anthropic.put(key, slices.Clone(old.anthropic.cards[key]))
		}
	}
	for _, key := range old.longContext.keys {
		if _, listed := updated.longContext.cards[key]; !listed && retired[key] {
			updated.longContext.put(key, slices.Clone(old.longContext.cards[key]))
		}
	}
	for _, s := range updated.sections() {
		slices.Sort(s.t.keys)
	}
	return slices.Sorted(maps.Keys(retired))
}

// releasable are the card keys tokopt looks up: "opus_5_0" would tie with
// "opus_5", and it does not know other families.
var releasable = regexp.MustCompile(`^(fable|mythos|opus|sonnet|haiku)_[1-9]\d?(_[1-9]\d?)?$`)

// plainlyPriced reports whether the page states one full price for a model: every
// five-price row agrees with its card, every rate is above zero, and a price by
// prompt length has the one threshold tokopt knows, with both halves read.
func plainlyPriced(officialMD, key string, c, longContext card) bool {
	for _, t := range []card{c, longContext} {
		for _, f := range t {
			if f.v.f <= 0 {
				return false
			}
		}
	}
	for line := range strings.Lines(officialMD) {
		m := rowRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil || cardKey(strings.ToLower(m[1]), m[2], m[3]) != key {
			continue
		}
		want := c
		if strings.Contains(line, "(for prompts") {
			if longContext == nil || !strings.Contains(line, "100,000 tokens)") {
				return false
			}
			if strings.Contains(line, "(for prompts over") {
				want = longContext
			}
		}
		if row := rowCard(m[4]); row != nil && !row.equal(want) {
			return false
		}
	}
	return true
}

// addedModels is the new models when the update adds cards and changes nothing
// else, nil otherwise. Every added card must equal the one on Anthropic's page:
// the community feed alone never ships without a human.
func addedModels(old, updated document, officialMD string) []string {
	var added []string
	newSections, official := updated.sections(), []*table{officialCards(officialMD, false), officialCards(officialMD, true)}
	for i, s := range old.sections() {
		n := newSections[i].t
		for _, key := range s.t.keys {
			if c, ok := n.cards[key]; !ok || !c.equal(s.t.cards[key]) {
				return nil
			}
		}
		for _, key := range n.keys {
			if _, had := s.t.cards[key]; had {
				continue
			}
			c, ok := official[i].cards[key]
			_, hadModel := old.anthropic.cards[key]
			if !ok || !c.equal(n.cards[key]) || hadModel {
				return nil // hadModel: a long-context price for a model that had none
			}
			if i == 0 {
				if !releasable.MatchString(key) || !plainlyPriced(officialMD, key, c, official[1].cards[key]) {
					return nil
				}
				added = append(added, key)
			}
		}
	}
	return added
}

func validate(d document) []string {
	var errs []string
	if len(d.anthropic.keys) < minModels {
		errs = append(errs, fmt.Sprintf("section anthropic has fewer than %d models; refusing to ship a gutted table", minModels))
	}
	for _, s := range d.sections() {
		for _, key := range s.t.keys {
			c := s.t.cards[key]
			if !keyRe.MatchString(key) {
				errs = append(errs, fmt.Sprintf("%s.%s: unsafe key", s.name, key))
			}
			for _, name := range []string{"input", "output"} {
				if _, ok := c.get(name); !ok {
					errs = append(errs, fmt.Sprintf("%s.%s: missing %s", s.name, key, name))
				}
			}
			for _, f := range c {
				if !inRange(f.v.f) {
					errs = append(errs, fmt.Sprintf("%s.%s.%s=%s out of range", s.name, key, f.name, f.v))
				}
			}
		}
	}
	for _, f := range familyRepresentatives {
		if _, ok := d.anthropic.cards[f.family]; !ok {
			errs = append(errs, fmt.Sprintf("anthropic family card %s missing", f.family))
		}
	}
	return errs
}

// guard lists the changes a human must approve: a model or rate removed, a rate
// dropping to zero, or a rate moving beyond 2x.
func guard(old, updated document) []string {
	var alarms []string
	newSections := updated.sections()
	for i, s := range old.sections() {
		for _, key := range s.t.keys {
			c, ok := newSections[i].t.cards[key]
			if !ok {
				alarms = append(alarms, fmt.Sprintf("%s.%s disappeared", s.name, key))
				continue
			}
			for _, before := range s.t.cards[key] {
				if before.v.f <= 0 {
					continue
				}
				// A dropped rate is re-derived by the loaders, and a zero usually
				// means a feed glitch, so neither ships unreviewed.
				after, has := c.get(before.name)
				shown := "None"
				if has {
					shown = after.String()
				}
				ratio := after.f / before.v.f
				if !has || after.f <= 0 || ratio > guardRatio || ratio < 1/guardRatio {
					alarms = append(alarms, fmt.Sprintf("%s.%s.%s: %s -> %s", s.name, key, before.name, before.v, shown))
				}
			}
		}
	}
	return alarms
}

func diffLines(old, updated document) []string {
	var lines []string
	newSections := updated.sections()
	for i, s := range old.sections() {
		o, n := s.t, newSections[i].t
		keys := slices.Concat(o.keys, n.keys)
		slices.Sort(keys)
		for _, key := range slices.Compact(keys) {
			before, had := o.cards[key]
			after, has := n.cards[key]
			if had && has && before.equal(after) {
				continue
			}
			show := func(c card, ok bool) string {
				if !ok {
					return "None"
				}
				return c.String()
			}
			lines = append(lines, fmt.Sprintf("%s.%s: %s -> %s", s.name, key, show(before, had), show(after, has)))
		}
	}
	return lines
}

// ---- command -------------------------------------------------------------------

func fetch(url string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "token-optimizer-price-refresh")
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, resp.Status)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDownloadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxDownloadBytes {
		return nil, fmt.Errorf("%s exceeded %d bytes", url, maxDownloadBytes)
	}
	return data, nil
}

func load(file, url string) ([]byte, error) {
	if file != "" {
		return os.ReadFile(file)
	}
	return fetch(url)
}

// writeFile replaces path through a temp file, so a failure leaves it whole.
func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".prices-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // fails harmlessly after the rename
	_, err = tmp.Write(data)
	if err = errors.Join(err, tmp.Chmod(0o644), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pricerefresh", flag.ContinueOnError)
	fs.SetOutput(stderr)
	litellmFile := fs.String("litellm-file", "", "use a local LiteLLM JSON instead of downloading")
	anthropicFile := fs.String("anthropic-file", "", "use a local Anthropic pricing markdown")
	summaryFile := fs.String("summary", "", "write a markdown change summary here")
	dryRun := fs.Bool("dry-run", false, "report only, do not write the price table")
	prices := fs.String("prices", defaultPrices, "the price table to rebuild")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return 2
	}
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "ERROR: "+format+"\n", a...)
		return 1
	}

	raw, err := load(*litellmFile, litellmURL)
	if err != nil {
		return fail("could not load the LiteLLM feed: %v", err)
	}
	feed, err := members(bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})) // UTF-8 BOM
	if err != nil {
		return fail("could not load the LiteLLM feed: %v", err)
	}
	official, err := load(*anthropicFile, anthropicURL)
	if err != nil {
		fmt.Fprintf(stderr, "WARNING: Anthropic pricing page unavailable: %v\n", err)
		official = nil
	}

	doc, notes := build(feed, string(official))
	if len(doc.anthropic.keys) < minModels { // before keepRetired fills the gaps from the old table
		return fail("the sources list fewer than %d models; nothing written", minModels)
	}

	// The table is committed: a missing file means a wrong directory, and
	// writing one there would skip the guard.
	current, err := os.ReadFile(*prices)
	if err != nil {
		return fail("could not read the current price table: %v", err)
	}
	old, _, err := readDocument(current)
	if err != nil {
		return fail("could not read the current price table: %v", err)
	}
	retired := keepRetired(old, doc, notes)
	if errs := validate(doc); errs != nil {
		return fail("generated table failed validation; nothing written:\n  - %s", strings.Join(errs, "\n  - "))
	}
	changes, alarms := diffLines(old, doc), guard(old, doc)
	added := addedModels(old, doc, string(official))

	summary := []string{"# Model price refresh", ""}
	if notes == nil {
		summary = append(summary, "- sources read cleanly")
	}
	for _, n := range notes {
		summary = append(summary, "- "+n)
	}
	if len(retired) > 0 {
		summary = append(summary, "- no source lists these any more, last card kept: "+strings.Join(retired, ", "))
	}
	summary = append(summary, "", fmt.Sprintf("## %d change(s)", len(changes)), "")
	for _, c := range changes {
		summary = append(summary, "- "+c)
	}
	if alarms != nil {
		summary = append(summary, "", "## Needs review (moved beyond 2x or removed)", "")
		for _, a := range alarms {
			summary = append(summary, "- "+a)
		}
	}
	text := strings.Join(summary, "\n") + "\n"
	fmt.Fprintln(stdout, text)
	if *summaryFile != "" {
		if err := os.WriteFile(*summaryFile, []byte(text), 0o644); err != nil {
			return fail("could not write the summary: %v", err)
		}
	}

	if changes == nil {
		return 0
	}
	if !*dryRun {
		stamp := time.Now().UTC().Format("2006-01-02T15:04:05Z")
		if err := writeFile(*prices, render(doc, stamp)); err != nil {
			return fail("could not write the price table: %v", err)
		}
	}
	switch {
	case alarms != nil:
		return 3
	case added != nil:
		return 11
	}
	return 10
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "release" {
		os.Exit(runRelease(os.Args[2:], os.Stdout, os.Stderr))
	}
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
