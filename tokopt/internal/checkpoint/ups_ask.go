package checkpoint

import (
	"slices"
	"strings"

	"github.com/vbassov/token-optimizer-native-mixed/tokopt/internal/pyx"
)

// ups_ask.go: does a prompt ask for earlier work, and for the work of another
// session? "Last session", "yesterday" and "sigue" also stand in ordinary
// sentences about a program, so each needs a verb of going on or a question
// about "us" beside it. In doubt the answer is no.

const (
	// What may come before the verb of a request.
	upsLeadSrc = `^\W*(?:(?:please|ok|okay|now|yes|hi|hello|hey|so|and|then|let['’]?s|let us|can (?:you|we)|could (?:you|we)|i want to|` +
		`i['’]?d like to|we (?:should|need to|can)|por favor|porfa|hola|buenas|buenos d[íi]as|vale|dale|bueno|venga|s[íi]|y|ahora|entonces|pues|` +
		`quiero|queremos|vamos(?: a)?|podemos|puedes|hay que|necesito|ol[áa]|bom dia|agora|ent[ãa]o|quero|pode)\W+)*`
	// "Sigue con errores", "sigue fallando": something goes on by itself.
	upsGoesWrongSrc = `(?!\W+(?:sin|sem|igual|(?!trabajando|haciendo|trabalhando|fazendo)\w+ndo|` +
		`(?:con|com) (?:(?:un|una|el|la|los|las|o|a|os|as) )?(?:mism[oa]s?|mesm[oa]s?|error(?:es)?|erros?|problemas?|fallos?|falhas?))(?!\w))`
	upsGoOnSrc = `(?:continue|resume|pick(?:ing)? up|carry on|go on|keep going|get back to|go back to|return to|` +
		`contin[úu]a(?:r|mos)?|continuemos|sigue|seguir|seguimos|sigamos|prosigue|retom(?:a|ar|e|emos|amos))(?!\w)` + upsGoesWrongSrc
	upsDaySrc = `(?<!since )(?<!than )(?<!desde )(?<!que )(?<!como )(?<!\w)(?:yesterday|last (?:night|week)|last time(?! (?:the|it|this)\b)|ayer|anteayer|anoche|` +
		`semana pas(?:ada|sada)|ontem)(?!\w)`

	upsSessionSrc = `(?<!\w)(?:(?:last|previous|prior|earlier|yesterday['’]s) session|[úu]ltima (?:sess[ãa]o|sesi[óo]n)|` +
		`(?:sess[ãa]o|sesi[óo]n|conversaci[óo]n) (?:anterior|pasada|passada|previa|de ayer|de ontem))(?!\w)` +
		// a program's session
		`(?!(?:['’]s)?[\s-]+(?:tokens?|cookies?|ids?|keys?|data|stor(?:e|age)|state|time\w*|expir\w*|logs?|files?|rows?|records?|objects?)\b)` +
		`(?![^.!?\n]{0,30}(?<!\w)(?:(?:of|for|from|in|on|when|if|after|before|del?|d[oa]|en|em|cuando|quando|si|se) ` +
		`(?:(?:the|a|an|each|every|el|la|un|una|o|um|uma) )?` +
		`(?:users?|clients?|customers?|visitors?|browser|dashboard|table|db|database|startup|launch|login|logout|reload|` +
		`usuarios?|usu[áa]rios?|clientes?|tabla|tabela|navegador|base de datos|panel|painel)|al (?:hacer|iniciar|cerrar|abrir)|ao (?:fazer|iniciar|abrir))(?!\w))`

	// "We were", "did we": the work the user and the assistant did.
	upsWeSrc = `(?:we (?:were|did|left|stopped|worked|made|started|talked|discussed|decided|agreed|finished|fixed|wrote|built|changed)|did (?:we|you|i)|` +
		`what happened|qu[ée] pas[óo]|qu[ée] qued[óo]|hicimos|dejamos|quedamos|est[áa]bamos|hablamos|trabajamos|empezamos|acordamos|decidimos|` +
		`fizemos|paramos|parei|est[áa]vamos|falamos|combinamos)`
	// The same as a question or a place to go on from, so that a day is enough
	// beside it: not "the deploy we did yesterday fails".
	upsLeftSrc = `(?:(?:we|i) (?:left off|left it|stopped|were (?:doing|working|discussing|building|fixing|talking))|` +
		`did (?:we|i) (?:do|leave|stop|finish|change|work|discuss|talk)|` +
		`(?:qué|^\W*(?:en )?que|d[óo]nde|onde|^\W*o que) (?:nos |lo |la )?` +
		`(?:dejamos|quedamos|est[áa]bamos|[íi]bamos|hicimos|hablamos|trabajamos|fizemos|paramos|parei|est[áa]vamos))`

	upsYesterdayWeSrc = `(?:last time|yesterday) we (?:were|left|stopped|worked|talked|spoke|discussed|started|decided|agreed)`
	upsAyerSrc        = `ayer (?:(?:nos|lo) (?:dejamos|quedamos)|est[áa]bamos|trabajamos|hablamos|empezamos|quedamos)`
	upsOntemSrc       = `ontem a gente (?:estava|trabalhou|parou|come[çc]ou|falou|conversou|discutiu)`
	upsLastTimeSrc    = `d?[ae] [úu]ltima vez(?! que)|d?a [úu]ltima vez que (?:hablamos|trabajamos|estuvimos|(?:lo |nos )?(?:dejamos|quedamos)|falamos|trabalhamos|paramos)`
)

var (
	upsAsksDayRe = pyx.LazyPy(upsLeadSrc+upsGoOnSrc+`[^.!?\n]{0,80}?`+upsDaySrc+
		`|(?<!\w)`+upsLeftSrc+`(?!\w)[^.!?\n]{0,60}?`+upsDaySrc+
		`|`+upsDaySrc+`[^.!?\n]{0,60}?(?<!\w)`+upsLeftSrc+`(?!\w)`+
		`|(?<!\w)(?:`+upsYesterdayWeSrc+`|`+upsAyerSrc+`|`+upsOntemSrc+`|`+upsLastTimeSrc+`)(?!\w)`+
		`|^(?:请|好的?|那|我们|咱们|现在|帮我|麻烦|来|\W)*(?:继续|接着)[^。！？.!?\n]{0,20}?(?:昨天|昨晚|前天|上次|上一次|上周|上个会话)`+
		`|^\W*(?:어제|지난번|지난 세션|昨日|前回)(?!부터|から)[^。！？.!?\n]{0,20}?(?:이어서|계속\s*(?:해|하)|続き|続け)`, pyx.ReI)
	upsAsksSessionRe = pyx.LazyPy(upsLeadSrc+`(?:`+upsGoOnSrc+`|(?:recap|remind|summari[sz]e|recu[ée]rdame|recupera|vuelve a|volvamos a|res[úu]me(?:me)?)(?!\w))`+
		`[^.!?\n]{0,40}?`+upsSessionSrc+
		`|(?<!\w)`+upsWeSrc+`(?!\w)[^.!?\n]{0,60}?`+upsSessionSrc+
		`|`+upsSessionSrc+`[^.!?\n]{0,60}?(?<!\w)`+upsWeSrc+`(?!\w)`, pyx.ReI)
)

// UpsResumeAsk says whether a text asks to go on with earlier work, and
// whether that is the work of another session.
func UpsResumeAsk(text string) (intent, other bool) {
	// Every prompt pays for this process, and most hold none of these words:
	// they skip the compilation of the patterns.
	low := UpsLower(text)
	holds := func(words ...string) bool {
		return slices.ContainsFunc(words, func(w string) bool { return strings.Contains(low, w) })
	}
	if holds("yesterday", "last ", "ayer", "anoche", "semana pas", "ontem", " vez", "昨", "前天", "上次", "上一次", "上周", "上个会话", "어제", "지난", "前回") &&
		pyx.ReSearch(upsAsksDayRe(), text) != nil ||
		holds("session", "sessão", "sessao", "sesión", "sesion", "conversaci") && pyx.ReSearch(upsAsksSessionRe(), text) != nil {
		return true, true
	}
	for _, cue := range []string{"继续", "이어서", "계속", "続ける"} {
		if strings.Contains(text, cue) {
			return true, false
		}
	}
	en, romance, _ := UpsResumeRegexps()
	return pyx.ReSearch(en, text) != nil || pyx.ReSearch(romance, text) != nil, false
}
