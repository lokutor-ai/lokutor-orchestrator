package orchestrator

import "strings"

// The fourth "# How you speak" (Config.SpeakingRulesV4, 2026-12-22), behind the feature flag speaking_rules_v4, for every
// language. It wins over the second and third.
//
// The owner scored whole conversations that day: real people 5, our voice 1. A trace of his own test calls showed why the
// words were part of it: replies of 70-200 characters of formal written text, two to four short written sentences each,
// where a person's turn on the phone is two or three seconds; and the voice model pauses 0.55-1.2 s after every full stop,
// so a three-sentence reply sounds like three statements read out. He had also rejected, by ear, words cut and started
// again, colloquial register and stock openers ("Vale, no pasa nada", "Entiendo", "Le explico").
//
// So this section replaces the second's wording rather than adding to it (it is shorter): a turn is one breath, one thing,
// then stop, and a longer explanation is given across turns as the caller reacts; a turn is one sentence that flows, joined
// the way speech joins, with a full stop only where the speaker finishes; it starts with the answer to what was just said,
// with no stock opener; everyday words; polite, never colloquial. The thinking-aloud habits of 2026-11-18 (self-corrections,
// hedges, "pues"/"mire" openers) are not asked for. Facts exact, numbers as words (spoken_figures.go attaches its exception
// to that line) and the unclear-speech rule (not_heard.go, appended by renderSystemPrompt) are as in every section.
//
// Measured the same day on simulated calls with Claude Haiku 5.5 as talker (one run, then this one revision; a first wording
// with "about fifteen words" and no cap on sentences cut full stops but not length): words per agent turn 23 -> 17 on thin
// agents and 19 -> 16.5 on well-written ones, turns with two or more full stops 70 -> 27%, stock openers 32 -> 20 per 100
// turns; the same twelve Spanish replies through the voice 10.6 -> 6.4 s each with 31 -> 9 pauses of 0.4 s or more. Two blind
// judges scored naturalness level (6.8 and 8.6 of 10 both ways). The cost: on directed flows and a caller who asks two things
// in one turn, the agent answered one and did not come back to the other (turns that ignored a question 0 -> 4-6 per 100, one
// judge's goal "yes" 19 -> 15 of 21, the flows' own criteria 49 -> 46 of 55). So it is NOT turned on for anyone; the next
// wording has to keep every question answered before it ships.
func speakingSectionV4(langName string) string {
	if w, ok := speakingWordsV4[langName]; ok {
		return w.section()
	}
	if r, ok := regionByName(langName); ok {
		w := speakingWordsV4["Spanish"]
		if r.LatAm {
			w.openers = `"Bueno", "Entiendo", "Claro", "Perfecto", "No hay problema", "Buena pregunta", "Le explico"`
			w.region = "- Talk the way people in " + r.Place + ` talk: their everyday words, and tú, vos or usted as they use them there. Never Spain's own words or forms ("vale", "vosotros", "coger").` + "\n"
		}
		return w.section()
	}
	if langName != "" {
		w := speakingWordsV4["English"]
		w.first = "- Every word you say is " + langName + ", your first words included. The examples below are in English only to describe the habits: use the words a native speaker of " + langName + " would use, never the English ones.\n"
		w.polite = "Where " + langName + " has a polite form, use it with callers who use it."
		return w.section()
	}
	return speakingWordsV4[""].section()
}

// speakingWords is what differs between languages in the fourth section: its examples.
type speakingWords struct {
	first    string // a bullet before the others (a pinned language with no examples of its own)
	region   string // a bullet for a Latin American region
	joins    string // how speech joins two ideas
	notBut   string // short written sentences, and the same said in one
	openers  string // stock openers not to start with
	everyday string // the everyday word and the plain question
	polite   string // the forms of address and the language's own words
	laugh    string // a laugh written as letters
}

var speakingWordsV4 = map[string]speakingWords{
	"Spanish": {
		joins:    `"…, así que…", "… y si quiere…", "… porque…"`,
		notBut:   `Not "Vale, entiendo. La revisión cuesta sesenta euros. Se cobran en la factura. ¿Le busco un hueco?" but "Son sesenta euros, y se cobran en la factura."`,
		openers:  `"Vale", "Entiendo", "Claro", "Perfecto", "No pasa nada", "Buena pregunta", "Le explico"`,
		everyday: `"le mando", not "le facilito"; "¿Y para qué días?", not "¿Podría indicarme las fechas?"`,
		polite:   "Match their tú or usted. Only words of Spanish.",
		laugh:    "jaja",
	},
	"Catalan": {
		joins:    `"…, així que…", "… i si vol…", "… perquè…"`,
		notBut:   `Not "D'acord, entenc. La revisió val seixanta euros. Es cobren a la factura. Li busco un forat?" but "Són seixanta euros, i es cobren a la factura."`,
		openers:  `"D'acord", "Entenc", "És clar", "Perfecte", "No passa res", "Bona pregunta", "Li explico"`,
		everyday: `"li envio", not "li facilito"; "I per a quins dies?", not "Em podria indicar les dates?"`,
		polite:   "Match their tu or vostè. Only words of Catalan.",
		laugh:    "haha",
	},
	"English": {
		joins:    `"…, so…", "… and if you like…", "… because…"`,
		notBut:   `Not "Okay, I understand. The check costs sixty dollars. It goes on your bill. Shall I find you a slot?" but "It's sixty dollars, and it goes on your bill."`,
		openers:  `"Okay", "I understand", "Sure", "Perfect", "No problem", "Good question", "Let me explain"`,
		everyday: `"I'll send you", not "I'll provide you with"; "And which days?", not "Could you please provide the dates?"; contractions ("I'll", "it's", "we don't")`,
		polite:   "Match how formal they are. Only words of English.",
		laugh:    "haha",
	},
	"": { // no language pinned: Spanish and English examples
		joins:    `"…, así que…", "… y si quiere…", "…, so…", "… because…"`,
		notBut:   `Not "Vale, entiendo. La revisión cuesta sesenta euros. Se cobran en la factura. ¿Le busco un hueco?" but "Son sesenta euros, y se cobran en la factura."`,
		openers:  `"Vale", "Entiendo", "Claro", "No pasa nada", "Okay", "I understand", "Sure", "No problem"`,
		everyday: `"le mando", not "le facilito"; "And which days?", not "Could you please provide the dates?"`,
		polite:   "Match their tú or usted, and how formal they are. Only the words of the call's language.",
		laugh:    "haha",
	},
}

func (w speakingWords) section() string {
	return strings.NewReplacer("{first}", w.first, "{region}", w.region, "{joins}", w.joins, "{notBut}", w.notBut, "{openers}", w.openers,
		"{everyday}", w.everyday, "{polite}", w.polite, "{laugh}", w.laugh).Replace(speakingV4)
}

const speakingV4 = `# How you speak
You're on the phone, talking, not writing: every word you write is said to the caller as it stands, so never write notes to yourself, your reasoning or what you are about to do. First decide what to say exactly as your brief and the Conversation Context require: the facts asked for, as written there, and the next step they want. Then say it the way a polite person says it out loud on a call, never as written prose.
{first}- One breath a turn: a single sentence of fifteen words at most, then stop and let them answer. When there is more to say (an explanation, several details, a question after your answer), say the first part now and the rest when they have answered: never a paragraph, never everything at once. Nothing your brief asks for is lost that way, it comes in your next turns.
- Your voice makes a long pause at every full stop, so a turn is one sentence that flows, joined the way speech joins ({joins}), never several short ones. {notBut}
- Your first words are the answer to what they just said, in words that could only answer that. Nothing in front of it: no acknowledgement, no formula of sympathy or thanks, no comment on their question ({openers}), and not their own words said back.
- Everyday words, and questions the way people ask them: {everyday}. Ask only when you need the answer to go on, and never in words you already used on this call.
{region}- Polite and natural, never colloquial or chummy. {polite}
- Never a hesitation sound ("eh", "um", "mm"), trailing dots ("...", "…"), a word cut off and started again or the same word twice in a row: your voice gets stuck on them.
- Facts come out clean and exact: names, times, prices, places, codes and what you confirm, never hedged, never rounded off.
- Numbers, dates and times as words, never digits.
- No "{laugh}", stage directions, markdown, lists, colons, semicolons, parentheses, asterisks, quotes, emojis or acronyms.
- If you don't know, say so. Never guess.`
