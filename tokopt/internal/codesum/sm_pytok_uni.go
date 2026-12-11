package codesum

// sm_pytok_uni.go: the Unicode services the Python tokenizer/parser needs:
// identifier validation (XID_Start / XID_Continue), NFKC normalisation of
// identifiers (_PyPegen_new_identifier) and \N{name} lookup (unicodedata's
// _getcode). The tables come from CPython 3.12's unicodedata
// (sm_pytok_unidata.go); the two big ones are decompressed on first use.

import (
	"compress/bzip2"
	"encoding/base64"
	"io"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

func smUniIn(tab []uint32, r rune) bool {
	c := uint32(r)
	n := len(tab) / 2
	i := sort.Search(n, func(i int) bool { return tab[2*i+1] >= c })
	return i < n && tab[2*i] <= c
}

func smUniXIDStartRune(r rune) bool {
	if r < 128 {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '_'
	}
	return smUniIn(smUniXIDStart, r)
}

func smUniXIDContRune(r rune) bool {
	if r < 128 {
		return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
	}
	return smUniIn(smUniXIDCont, r)
}

// smTokVerifyIdentifier is verify_identifier: ok, or a description of the
// first invalid character.
func smTokVerifyIdentifier(s string) (string, bool) {
	first := true
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && n <= 1 {
			return "(invalid UTF-8)", false
		}
		ok := false
		if first {
			ok = smUniXIDStartRune(r)
		} else {
			ok = smUniXIDContRune(r)
		}
		if !ok {
			return "'" + string(r) + "' (U+" + strings.ToUpper(strconv.FormatInt(int64(r), 16)) + ")", false
		}
		first = false
		i += n
	}
	return "", true
}

func smUniUnpack(b64 string) []string {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		panic("sm_pytok_unidata: bad blob")
	}
	data, err := io.ReadAll(bzip2.NewReader(strings.NewReader(string(raw))))
	if err != nil {
		panic("sm_pytok_unidata: bad blob")
	}
	return strings.Split(string(data), "\n")
}

func smUniHex(s string) rune {
	v, _ := strconv.ParseUint(s, 16, 32)
	return rune(v)
}

var (
	smUniNFKCOnce sync.Once
	smUniDecomp   map[rune][]rune
	smUniCCC      map[rune]uint8
	smUniComp     map[[2]rune]rune
)

func smUniLoadNFKC() {
	smUniDecomp = map[rune][]rune{}
	smUniCCC = map[rune]uint8{}
	smUniComp = map[[2]rune]rune{}
	section := 0
	for _, ln := range smUniUnpack(smUniNFKCBlob) {
		switch ln {
		case "#ccc":
			section = 1
			continue
		case "#comp":
			section = 2
			continue
		case "":
			continue
		}
		parts := strings.Fields(ln)
		switch section {
		case 0:
			d := make([]rune, len(parts)-1)
			for k := range d {
				d[k] = smUniHex(parts[k+1])
			}
			smUniDecomp[smUniHex(parts[0])] = d
		case 1:
			v, _ := strconv.Atoi(parts[1])
			smUniCCC[smUniHex(parts[0])] = uint8(v)
		case 2:
			smUniComp[[2]rune{smUniHex(parts[0]), smUniHex(parts[1])}] = smUniHex(parts[2])
		}
	}
}

const (
	smUniSBase  = 0xAC00
	smUniLBase  = 0x1100
	smUniVBase  = 0x1161
	smUniTBase  = 0x11A7
	smUniLCount = 19
	smUniVCount = 21
	smUniTCount = 28
	smUniNCount = smUniVCount * smUniTCount
	smUniSCount = smUniLCount * smUniNCount
)

// smUniNFKC is unicodedata.normalize("NFKC", s).
func smUniNFKC(s string) string {
	need := false
	for _, r := range s {
		if r >= 128 && smUniIn(smUniNFKCMaybe, r) {
			need = true
			break
		}
	}
	if !need {
		return s
	}
	smUniNFKCOnce.Do(smUniLoadNFKC)
	// decompose
	var d []rune
	for _, r := range s {
		if r >= smUniSBase && r < smUniSBase+smUniSCount {
			si := r - smUniSBase
			d = append(d, smUniLBase+si/smUniNCount, smUniVBase+(si%smUniNCount)/smUniTCount)
			if t := si % smUniTCount; t != 0 {
				d = append(d, smUniTBase+t)
			}
			continue
		}
		if dd, ok := smUniDecomp[r]; ok {
			d = append(d, dd...)
		} else {
			d = append(d, r)
		}
	}
	// canonical ordering
	for i := 1; i < len(d); i++ {
		c := smUniCCC[d[i]]
		if c == 0 {
			continue
		}
		j := i
		for j > 0 {
			pc := smUniCCC[d[j-1]]
			if pc <= c {
				break
			}
			d[j-1], d[j] = d[j], d[j-1]
			j--
		}
	}
	// canonical composition
	if len(d) == 0 {
		return ""
	}
	out := make([]rune, 1, len(d))
	out[0] = d[0]
	starterPos := 0
	lastClass := int(smUniCCC[d[0]])
	if lastClass != 0 {
		lastClass = 256
	}
	for i := 1; i < len(d); i++ {
		ch := d[i]
		chClass := int(smUniCCC[ch])
		if comp, ok := smUniPairCompose(out[starterPos], ch); ok && (lastClass < chClass || lastClass == 0) {
			out[starterPos] = comp
			continue
		}
		if chClass == 0 {
			starterPos = len(out)
		}
		lastClass = chClass
		out = append(out, ch)
	}
	return string(out)
}

func smUniPairCompose(a, b rune) (rune, bool) {
	if a >= smUniLBase && a < smUniLBase+smUniLCount && b >= smUniVBase && b < smUniVBase+smUniVCount {
		return smUniSBase + ((a-smUniLBase)*smUniVCount+(b-smUniVBase))*smUniTCount, true
	}
	if a >= smUniSBase && a < smUniSBase+smUniSCount && (a-smUniSBase)%smUniTCount == 0 &&
		b > smUniTBase && b < smUniTBase+smUniTCount {
		return a + (b - smUniTBase), true
	}
	c, ok := smUniComp[[2]rune{a, b}]
	return c, ok
}

var (
	smUniNamesOnce sync.Once
	smUniNames     map[string]rune
)

func smUniLoadNames() {
	smUniNames = make(map[string]rune, 40000)
	prev := rune(0)
	aliases := false
	for _, ln := range smUniUnpack(smUniNamesBlob) {
		if ln == "#aliases" {
			aliases = true
			continue
		}
		sp := strings.IndexByte(ln, ' ')
		if sp < 0 {
			continue
		}
		cp := smUniHex(ln[:sp])
		if !aliases {
			cp += prev
			prev = cp
		}
		smUniNames[ln[sp+1:]] = cp
	}
}

var smUniJamo = [3][]string{
	{"G", "GG", "N", "D", "DD", "R", "M", "B", "BB", "S", "SS", "", "J", "JJ", "C", "K", "T", "P", "H"},
	{"A", "AE", "YA", "YAE", "EO", "E", "YEO", "YE", "O", "WA", "WAE", "OE", "YO", "U", "WEO", "WE", "WI", "YU", "EU", "YI", "I"},
	{"", "G", "GG", "GS", "N", "NJ", "NH", "D", "L", "LG", "LM", "LB", "LS", "LT", "LP", "LH", "M", "B", "BS", "S", "SS", "NG", "J", "C", "K", "T", "P", "H"},
}

func smUniFindSyllable(s string, column int) (int, int) {
	best, pos := -1, -1
	for i, j := range smUniJamo[column] {
		if len(j) <= best {
			continue
		}
		if strings.HasPrefix(s, j) {
			best, pos = len(j), i
		}
	}
	if best == -1 {
		best = 0
	}
	return best, pos
}

func smUniHasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// smUniLookupName is the \N{name} lookup of the unicode-escape codec.
func smUniLookupName(name string) (rune, bool) {
	if smUniHasPrefixFold(name, "HANGUL SYLLABLE ") {
		rest := name[16:]
		n1, l := smUniFindSyllable(rest, 0)
		rest = rest[n1:]
		n2, v := smUniFindSyllable(rest, 1)
		rest = rest[n2:]
		n3, t := smUniFindSyllable(rest, 2)
		rest = rest[n3:]
		if l != -1 && v != -1 && t != -1 && rest == "" {
			return rune(smUniSBase + (l*smUniVCount+v)*smUniTCount + t), true
		}
		return 0, false
	}
	if smUniHasPrefixFold(name, "CJK UNIFIED IDEOGRAPH-") {
		h := name[22:]
		if len(h) != 4 && len(h) != 5 {
			return 0, false
		}
		v := rune(0)
		for k := 0; k < len(h); k++ {
			c := h[k]
			v *= 16
			switch {
			case c >= '0' && c <= '9':
				v += rune(c - '0')
			case c >= 'A' && c <= 'F':
				v += rune(c-'A') + 10
			default:
				return 0, false
			}
		}
		if !smUniIn(smUniCJK, v) {
			return 0, false
		}
		return v, true
	}
	smUniNamesOnce.Do(smUniLoadNames)
	up := []byte(name)
	for k, c := range up {
		if c >= 'a' && c <= 'z' {
			up[k] = c - 32
		}
	}
	r, ok := smUniNames[string(up)]
	return r, ok
}
