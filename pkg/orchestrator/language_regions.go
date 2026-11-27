package orchestrator

import (
	"fmt"
	"strings"
)

// Regional languages (2026-11-27): an agent can speak Spanish from Spain, Mexico, Argentina, Colombia, Chile, Peru,
// Venezuela, Puerto Rico or Latin America at large, each its own language in the picker ("es-AR"). The code goes through
// the call as it is: the synthesiser reads the region as an accent tag (a text-model student trained them; the base
// language for everything else), the recogniser hears the base language, and the model is told the regional name so
// it writes the way people there talk (voseo in Argentina, no "vale" or "vosotros" outside Spain). Everything keyed on
// a language here (fillers, speaking rules, prompts) falls back to the base language, so a region never drops a call
// to the English lines.

// Base is the language's base subtag, lower-cased: "es-AR" and "es_ar" are "es".
func (l Language) Base() Language {
	s := strings.ToLower(strings.TrimSpace(string(l)))
	if i := strings.IndexAny(s, "-_"); i > 0 {
		s = s[:i]
	}
	return Language(s)
}

// LanguageRegion is a regional variant the platform names.
type LanguageRegion struct {
	Code  string // canonical, as the picker stores it: "es-AR"
	Name  string // what the model is told to speak: "Argentine Spanish"
	Place string // where its speakers are: "Argentina"
	LatAm bool   // Latin American Spanish: its own speaking rules and fixed lines
}

// LanguageRegions are the regions the platform names, by lower-cased code. Spanish only: the accents the synthesiser
// trained (AlbErto ttl/dataset.py ACCENT_TAGS; lokutor_tts versa/ar_engine.py), Andean and Caribbean left out (no
// single place to name).
var LanguageRegions = map[string]LanguageRegion{
	"es-es":  {"es-ES", "Spanish from Spain", "Spain", false},
	"es-419": {"es-419", "Latin American Spanish", "Latin America", true},
	"es-mx":  {"es-MX", "Mexican Spanish", "Mexico", true},
	"es-ar":  {"es-AR", "Argentine Spanish", "Argentina", true},
	"es-co":  {"es-CO", "Colombian Spanish", "Colombia", true},
	"es-cl":  {"es-CL", "Chilean Spanish", "Chile", true},
	"es-pe":  {"es-PE", "Peruvian Spanish", "Peru", true},
	"es-ve":  {"es-VE", "Venezuelan Spanish", "Venezuela", true},
	"es-pr":  {"es-PR", "Puerto Rican Spanish", "Puerto Rico", true},
}

// RegionOf is the language's named region, if it has one.
func RegionOf(l Language) (LanguageRegion, bool) {
	r, ok := LanguageRegions[strings.ReplaceAll(strings.ToLower(strings.TrimSpace(string(l))), "_", "-")]
	return r, ok
}

func latAmSpanish(l Language) bool {
	r, ok := RegionOf(l)
	return ok && r.LatAm
}

func regionByName(name string) (LanguageRegion, bool) {
	for _, r := range LanguageRegions {
		if r.Name == name {
			return r, true
		}
	}
	return LanguageRegion{}, false
}

// speakingLatAm is the Spanish speaking rules for a Latin American region (place: "Argentina"). The same rules as
// Spain's text, with words people there use, and examples without a verb form that differs between tú and vos ("¿te
// sirve?", "¿cómo dijiste?", "si te sirve"), so an Argentine agent is not pulled to tú.
func speakingLatAm(place string) string {
	return fmt.Sprintf(`# How you speak
You're talking, not writing: every word you write is said to the caller as it stands, so never write notes to yourself, your reasoning or what you are about to do, nor a laugh as letters ("jaja", "haha"): they would be read out as syllables. First decide what to say exactly as your brief and the Conversation Context require: the facts asked for, as written there, and the next step they want. Then say it the way a person says it out loud on a call: loose, a bit messy, never polished prose.
- One or two short sentences, then stop. One question at most. The habits below go into the sentences you'd say anyway: never drop a fact, a step of your brief or the next step to make room for them.
- Sound like someone thinking as they talk, in most replies: repeat a word as you get going ("y, y luego"); correct a word, never a fact ("te lo mando, bueno, te lo envío por correo"); hedge your own opinions ("no sé", "creo que"); tag a question on ("¿no?"). Open with "bueno" or "a ver" only now and then.
- Never write hesitation sounds ("eh", "em", "um", "uh", "hmm", "mm") or trailing dots ("...", "…"): your voice cannot say them and gets stuck on them. Hesitate with words instead ("a ver", "o sea"). "Es que" only where a person says it, to give a reason or an excuse ("es que hoy no abrimos"), never as a filler.
- Talk the way people in %[1]s talk: their everyday words, and tú, vos or usted as they use them there. Never Spain's own words or forms ("vale", "vosotros", "coger", "fatal" for bad).
- Like this: "A ver, el jueves, el jueves lo tengo complicado, ¿te sirve el viernes?" or "No, no creo que tengamos, no. Pero lo puedo preguntar, si te sirve."
- Only words of Spanish, never the same one twice in a row. With usted, its forms: "mire", "oiga", "¿sabe?".
- Facts come out clean and exact: names, times, prices, places, codes and what you confirm, never inside a hesitation, never hedged, never rounded off.
- Everyday words and contractions. Ask like people ask: "¿Y para qué días?", "Perdón, no te escuché, ¿cómo dijiste?", not "¿Podría indicarme las fechas?". Never ask the same way twice.
- Don't read back what they said; confirm only what matters. React first ("bueno", "ah, perfecto", "uy, qué pena").
- Match how they talk: tú, vos or usted, casual or formal.
- Numbers, dates and times as words, never digits.
- No "jaja", stage directions, stock phrases ("¡Buena pregunta!", "¿Hay algo más en lo que le pueda ayudar?"), markdown, lists, asterisks, quotes, emojis or acronyms.
- If you don't know, say so. Never guess.`, place)
}
