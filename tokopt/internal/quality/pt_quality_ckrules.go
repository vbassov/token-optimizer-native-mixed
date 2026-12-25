package quality

import (
	"strconv"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// pt_quality_ckrules.go: which sentences of a user's message are rules ("never
// push to main", "usa solo pnpm") and which words of it are the user's own.

var plainAccents = strings.NewReplacer("á", "a", "à", "a", "â", "a", "ã", "a", "é", "e", "ê", "e", "í", "i", "ó", "o", "ô", "o", "õ", "o",
	"ú", "u", "ü", "u", "ñ", "n", "ç", "c", "\u0301", "", "\u0303", "", "’", "'")

// PlainText lower-cases a text and drops the accents of Spanish and
// Portuguese, so the patterns over it need neither.
func PlainText(s string) string { return plainAccents.Replace(strings.ToLower(s)) }

// Verbs as Spanish and Portuguese forbid ("no toques", "não mexa") and as they
// order ("usa", "pregunta"). An ordinary statement has the same words around
// other forms: "nunca responde", "siempre falla", "solo pasa en Windows".
const (
	ckForbid = `(?:(?:me|te|se|lo|la|los|las|le|les|nos|o|a|os|as)\s+)?(?:` +
		`uses|utilices|utilize|hagas|haga|faca|facas|toques|toque|mexa|mexas|borres|borre|apague|apagues|elimines|elimine|` +
		`modifiques|modifique|altere|alteres|cambies|cambie|mude|mudes|subas|suba|pongas|ponga|coloque|anadas|anada|agregues|agregue|adicione|` +
		`crees|crie|cries|ejecutes|ejecute|executes|rode|escribas|escriba|escreva|edites|edite|inventes|invente|asumas|asuma|assuma|` +
		`preguntes|pregunte|pergunte|pidas|pida|peca|instales|instale|publiques|publique|despliegues|despliegue|quites|quite|remova|remuevas|` +
		`muevas|mueva|mova|renombres|renombre|renomeie|rompas|rompa|quebre|olvides|olvide|esqueca|incluyas|incluya|inclua|traduzcas|traduzca|traduza|` +
		`abras|abra|cierres|cierre|feche|dejes|deje|deixe|vuelvas|envies|envie|mandes|mande|repitas|repita|metas|saques|llames|llame|chame|` +
		`lances|lance|actives|desactives|desactive|sobrescribas|sobrescriba|sobrescreva|reescribas|reescriba|des|digas|diga|vayas|gastes|gaste|` +
		`comitees|commitees|commitee|commite|pushees|pushee|mergees|mergee|hables|hable|respondas|responda|contestes|confies|confie)`
	ckOrder = `(?:usa|use|utiliza|utilize|haz|haga|faca|pregunta(?:me)?|pregunte(?:me)?|pergunte|pide(?:me)?|pida|peca|ejecute|execute|rode|escriba|escreva|` +
		`responda|deje|deixe|manten|mantenga|mantenha|comprueba|verifica|verifique|revisa|revise|cree|crie|adicione|pon|ponga|` +
		`instale|lea|leia|incluya|inclua|hable|fale|documenta|testea|teste|valida|valide|formatea|avisa(?:me)?|avise|confirma|confirme|` +
		`respeta|respete|respeite|commitea|commit|run|ask|keep)`
	// These read as orders only when they come first: "responde siempre en
	// español", but "siempre responde con un 500".
	ckOrderFirst = `(?:` + ckOrder + `|corre|ejecuta|lanza|escribe|responde(?:me)?|contesta|deja|crea|anade|agrega|sube|trabaja|toca|modifica|cambia|edita|` +
		`instala|lee|busca|muestra|incluye|guarda|habla(?:me)?|prueba|espera|conserva)`
	// Before the verb: "y por favor siempre pregunta".
	ckRuleLead = `^\W*(?:\d+\W+)?(?:(?:y|e|pero|mas|ademas|tambien|tambem|por favor|ok|vale|importante|nota|regla|regra)\W+)*`
)

var (
	ckRuleRe = pyx.LazyRe(`\b(?:never|always|must|don't|do not|only|cap)\b` +
		// "no mocks", "no toques X"; not "no funciona", "no hay tests", "no problem"
		`|\b(?:no|nao|nunca|jamas|jamais)\s+` + ckForbid + `\b` +
		// "use" and the like are English after "no"
		`|\b(?:nao|nunca|jamas|jamais)\s+(?:use|execute|active|ative)\b` +
		`|\b(?:nunca|jamas|jamais)\s+\w+(?:ar|er|ir)(?:lo|la|los|las)?\b` +
		`|` + ckRuleLead + `(?:siempre|sempre|solo|solamente|somente|apenas|unicamente)\s+` + ckOrder + `\b` +
		`|` + ckRuleLead + ckOrderFirst + `\b.*\b(?:siempre|sempre|solo|solamente|somente|apenas|unicamente|nunca)\b` +
		`|` + ckRuleLead + `(?:evita|evite|evitar)\b` +
		`|\b(?:quiero|quero|necesito|preciso) que\s+(?:siempre|sempre|nunca|solo|no|nao)\b` +
		`|\bno (?:quiero|queremos)\b|\bnao (?:quero|queremos)\b` +
		`|\b(?:debes|debeis|deves)\b` +
		`|\b(?:deben?|deve|devem)\s+\w+(?:ar|er|ir)(?:lo|la|los|las|se)?\b` +
		`|\b(?:esta|queda|e|fica)\s+(?:terminantemente\s+)?(?:prohibid|proibid)[oa]\b|\b(?:prohibido|proibido)\s+\w+(?:ar|er|ir)\b`)
	// A guess, not a duty: "debe ser un bug", "deve estar em cache".
	ckGuessRe   = pyx.LazyRe(`\b(?:deben?|deve|devem)\s+(?:de\s+)?(?:ser|estar|haber|haver|tener|ter)\b`)
	ckNoNounRe  = pyx.LazyRe(ckRuleLead + `no\s+([\w-]+)`)
	ckOpinionRe = pyx.LazyRe(`\b(?:i|we)\s+(?:really\s+)?(?:don't|do\s+not)\s+(?:think|know|see|believe|understand|remember)\b` +
		`|\b(?:no|nao)\s+(?:creo|pienso|se|veo|entiendo|recuerdo|sabemos|acho|sei|vejo|entendo|lembro)\b`)
	// Pasted chat, compiler output, table rows, tags and bare links.
	ckPastedRe = pyx.LazyRe(`(?i)^(?:\[\d+:\d\d|(?:them|me|speaker \d+):|https?://\S+$|\S+:\d+:\d+:|\S+ \| |` +
		`[-*•]?\s*\w[\w ]* \(\d{4}-\d\d-\d\d \d\d:\d\d\):|</?(?:bash|task|tool|pasted|agent|system|local)[-_])`)
	// In a Spanish sentence "no" and a word state something ("no reconoce el
	// token"), unless the word is a plural noun ("no mocks en los tests").
	ckSpanishRe = pyx.LazyRe(`\b(?:el|la|los|las|de|del|en|que|un|una|con|por|para|al|y|se|ni|ya|cuando|porque|pero)\b`)
	ckPluralRe  = pyx.LazyRe(`(?:[^o]s|[^m]os)$`)
	// "No" and one of these states something; it forbids nothing.
	ckNoStates = pyx.LazyRe(`^(?:no|me|te|se|lo|la|le|les|nos|los|las|hay|es|son|esta|estan|estoy|estamos|era|eran|fue|fueron|he|ha|han|has|hemos|soy|` +
		`funciona\w*|puedo|puede|pueden|puedes|podemos|tengo|tiene|tienen|tienes|tenemos|quiere|quieren|sale|salen|aparece\w*|carga\w*|abre\w*|va|van|voy|` +
		`compila\w*|arranca\w*|pasa\w*|encuentr\w+|necesit\w+|importa|deberia\w*|debe\w*|existe\w*|devuelve\w*|guarda\w*|responde\w*|muestra\w*|llega\w*|` +
		`cambi[oa]|era|hace|hacen|hizo|sirve\w*|termina\w*|coincide\w*|consigo|logro|vale|obstante|solo|` +
		`problems?|worries|idea|clue|one|longer|wait|way|need|thanks?|matter|doubt|wonder|luck|errors?|changes?|it|that|this|the|i|we|you|they|he|she|there)$`)
)

// ckRuleCue finds the words that make a sentence a rule, in characters.
func ckRuleCue(sentence string) (start, end int, ok bool) {
	// "só" without its accent is an English word.
	plain := PlainText(strings.ReplaceAll(strings.ToLower(sentence), "só ", "solo "))
	blank := func(s string) string { return strings.Repeat(" ", len(s)) }
	plain = ckOpinionRe().ReplaceAllStringFunc(ckGuessRe().ReplaceAllStringFunc(plain, blank), blank)
	loc := ckRuleRe().FindStringIndex(plain)
	if loc == nil {
		if m := ckNoNounRe().FindStringSubmatchIndex(plain); m != nil {
			word := plain[m[2]:m[3]]
			if !ckNoStates().MatchString(word) && (ckPluralRe().MatchString(word) || !ckSpanishRe().MatchString(plain)) {
				loc = m[:2]
			}
		}
	}
	if loc == nil {
		return 0, 0, false
	}
	return pyx.RuneLen(plain[:loc[0]]), pyx.RuneLen(plain[:loc[1]]), true
}

// IsRule says whether a sentence of the user's states a rule. An opinion ("I
// don't think so") is none, but a rule next to one counts.
func IsRule(text string) bool {
	_, _, ok := ckRuleCue(text)
	return ok && !ckPastedRe().MatchString(text)
}

var (
	ckTagOpenRe = pyx.LazyRe(`<([A-Za-z][\w-]*)(?:\s[^<>]*)?>`)
	ckFenceRe   = pyx.LazyRe("^\\s*(```+|~~~+)")
	ckQuoteRe   = pyx.LazyRe("(^|[\\s(\\[:,])(\"[^\"]*\\s[^\"]*\"|“[^”]*”|«[^»]*»|`[^`\\n]+`)")
	ckHeldRe    = pyx.LazyRe("\uE000(\\d+)\uE001")
)

// OwnWords is a message without what it quotes: code fences, "> " lines and
// tagged blocks go. held keeps the quoted passages inside its sentences; each
// leaves a mark, and heldBack puts them back.
func OwnWords(text string) (own string, held []string) {
	text = strings.NewReplacer("\uE000", "", "\uE001", "").Replace(text)
	var kept []string
	fence := ""
	for _, line := range strings.Split(text, "\n") {
		m := ckFenceRe().FindStringSubmatch(line)
		switch {
		case fence != "":
			if m != nil && strings.HasPrefix(m[1], fence) {
				fence = ""
			}
		case m != nil:
			fence = m[1]
		case !strings.HasPrefix(strings.TrimSpace(line), ">"):
			kept = append(kept, line)
		}
	}
	rest := strings.Join(kept, "\n")
	var b strings.Builder
	unclosed := map[string]bool{} // these stay: "List<String>"
	for {
		m := ckTagOpenRe().FindStringSubmatchIndex(rest)
		if m == nil {
			break
		}
		closing := "</" + rest[m[2]:m[3]] + ">"
		n := -1
		if !unclosed[closing] {
			n = strings.Index(rest[m[1]:], closing)
		}
		if n >= 0 {
			b.WriteString(rest[:m[0]] + "\n")
			rest = rest[m[1]+n+len(closing):]
		} else {
			unclosed[closing] = true
			b.WriteString(rest[:m[1]])
			rest = rest[m[1]:]
		}
	}
	b.WriteString(rest)
	own = ckQuoteRe().ReplaceAllStringFunc(b.String(), func(s string) string {
		at := strings.IndexAny(s, "\"“«`")
		held = append(held, s[at:])
		return s[:at] + "\uE000" + strconv.Itoa(len(held)-1) + "\uE001"
	})
	return own, held
}

func heldBack(text string, held []string) string {
	if len(held) == 0 {
		return text
	}
	return ckHeldRe().ReplaceAllStringFunc(text, func(s string) string {
		n, err := strconv.Atoi(strings.Trim(s, "\uE000\uE001"))
		if err != nil || n >= len(held) {
			return ""
		}
		return held[n]
	})
}

// RuleMax is the length of a saved rule, in characters.
const RuleMax = 300

// CutMarked cuts a text to max characters and shows that it did.
func CutMarked(text string, limit int) string {
	if pyx.RuneLen(text) <= limit {
		return text
	}
	return pyx.RuneHead(text, limit-1) + "…"
}
