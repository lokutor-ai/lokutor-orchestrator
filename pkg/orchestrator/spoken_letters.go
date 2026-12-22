package orchestrator

import (
	"fmt"
	"strings"
)

// Letters as their spoken names when the agent spells (Config.SpokenLetters, 2026-12-22). Off by default.
//
// The voice reads text as words. Initials in running speech (DKV, S.L., BBVA) already reach it expanded by the
// synthesis server, and came out right on production voices with or without this rule, so the rule leaves them as
// written. What comes out garbled is an explicit spelling: single letters between commas ("K, o, w, a, l..."). With each
// letter written as its name ("ka, o, uve doble, a, ele...") the same Spanish lines were heard right in 48 of 72 clips
// against 24 of 72 (two voices, transcribed). The one who writes the reply, the language model, writes the names;
// nothing rewrites its text afterwards.
//
// What it costs, measured the same day on the production talker: the model sometimes writes a wrong name (letters all
// right in 54 of 72 spellings against 60 of 72 bare), and a dictated e-mail address reached the tool exact in 14 of 22
// calls against 17 of 22. Not released on those numbers; see the worker's finance/measurements file of that date.
//
// The rule is one more line after the numbers rule of whichever "# How you speak" the call renders. Its examples are in
// the call's language where a table is written here (Spanish, Catalan, Galician, English); any other pinned language
// gets the Spanish examples named as Spanish and is told to use its own letter names. Tool arguments keep the real
// characters. Off: every section byte for byte.
const lettersRuleText = "- When you spell something out for the caller (a name, a code, the part of an e-mail address that" +
	" is not a word), your voice cannot say a bare letter: write the name of each letter as people say it in %[1]s, with a" +
	" comma between them, every letter in its order and none skipped: %[4]s. Initials and acronyms inside a sentence stay" +
	" as they are written (%[3]s, %[5]s). Letter names are only how the letters sound: a caller who says %[6]s gave you the" +
	" letters %[7]s, and in a tool a name, a code or an e-mail address is always its real characters."

// rulesLetters is the bit of a session's speakingRules that adds the letters rule to its section.
const rulesLetters speakingRules = 1 << 6

// letterNames is what the rule shows for a language: where its letters' names are written out, and its examples.
type letterNames struct {
	language string // "Spanish (a, be, ce...)": the language with its alphabet's names
	initials string
	spelled  string
	words    string
	said     string // what a caller says when spelling, and the letters it is
	letters  string
}

var letterNamesBy = map[string]letterNames{
	"Spanish": {
		language: "Spanish (a, be, ce, de, e, efe, ge, hache, i, jota, ka, ele, eme, ene, eñe, o, pe, cu, erre, ese, te, u, uve, uve doble, equis, i griega, zeta)",
		initials: `DKV, S.L.`,
		spelled:  `"cu, u, i, ene, te, o" for Quinto, "uve doble, i griega, ka, siete" for WYK7`,
		words:    "IVA", said: `"te ge ka"`, letters: "tgk",
	},
	"Catalan": {
		language: "Catalan (a, be, ce, de, e, efa, ge, hac, i, jota, ca, ela, ema, ena, o, pe, cu, erra, essa, te, u, ve baixa, ve doble, ics, i grega, zeta)",
		initials: `DKV, S.L.`,
		spelled:  `"cu, u, i, ena, te, o" for Quinto, "ve doble, i grega, ca, set" for WYK7`,
		words:    "IVA", said: `"te ge ca"`, letters: "tgk",
	},
	"Galician": {
		language: "Galician (a, be, ce, de, e, efe, gue, hache, i, iota, ka, ele, eme, ene, eñe, o, pe, cu, erre, ese, te, u, uve, uve dobre, xe, i grego, zeta)",
		initials: `DKV, S.L.`,
		spelled:  `"cu, u, i, ene, te, o" for Quinto, "uve dobre, i grego, ka, sete" for WYK7`,
		words:    "IVE", said: `"te gue ka"`, letters: "tgk",
	},
	"English": {
		language: "English (ay, bee, see, dee, ee, eff, gee, aitch, eye, jay, kay, el, em, en, oh, pee, cue, ar, ess, tee, you, vee, double you, ex, why, zee)",
		initials: `DKV, LLC`,
		spelled:  `"cue, you, eye, en, tee, oh" for Quinto, "double you, why, kay, seven" for WYK7`,
		words:    "NASA", said: `"tee gee kay"`, letters: "tgk",
	},
}

// lettersRule is the rule with the letter names and examples of the call's language (langName as languageCodeToName
// gives it; "" for a call with no language pinned).
func lettersRule(langName string) string {
	if _, ok := regionByName(langName); ok { // a region of Spanish (language_regions.go)
		langName = "Spanish"
	}
	n, ok := letterNamesBy[langName]
	if !ok {
		n = letterNamesBy["Spanish"]
		if langName == "" {
			n.language = "the language you are speaking (in Spanish: a, be, ce, de, e, efe, ge, hache, i, jota, ka, ele, eme, ene, eñe, o, pe, cu, erre, ese, te, u, uve, uve doble, equis, i griega, zeta)"
			n.spelled = "in Spanish " + n.spelled
		} else { // a pinned language with no table here: the Spanish examples named as Spanish
			n.language = langName
			n.spelled = "as a Spanish speaker writes " + n.spelled + ", with the names the letters have in " + langName
			n.said = "the names of t, g and k"
		}
	}
	return fmt.Sprintf(lettersRuleText, n.language, "", n.initials, n.spelled, n.words, n.said, n.letters)
}

// withSpokenLetters is a rendered system prompt with the letters rule after its section's numbers rule (the section
// comes before the agent's own text, so the first such line is the platform's). It runs before withDictatedFigures,
// which then attaches its exception to the numbers rule itself.
func withSpokenLetters(prompt, langName string) string {
	return strings.Replace(prompt, numbersRule, numbersRule+"\n"+lettersRule(langName), 1)
}
