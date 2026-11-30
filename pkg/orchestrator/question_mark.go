package orchestrator

import "strings"

// Restoring question marks the recogniser does not produce.
//
// Parakeet emits punctuation and capitalisation but does not emit '?'. It ends
// questions with a full stop, so "¿me escuchas?" arrives as "Vamos bien, me
// escuchas." and "¿Tienes datos tú mismo de eso?" as "Tienes datos tu mismo de
// eso." The model then reads a statement, answers as though nothing was asked,
// and the caller hears an agent that did not notice it was being questioned.
// Observed on a live Spanish call; the same applies to English.
//
// The fix is lexical rather than prosodic because the prosodic signal is not
// available here: Turno's heads predict turn completion, not interrogativity,
// and a punctuation-restoration model would be another inference pass in the
// hot path for one character of output.
//
// Deliberately conservative. A statement wrongly marked as a question is a
// worse error than a question left unmarked — the model would start answering
// something nobody asked — so this only fires on utterances that OPEN with an
// interrogative, which is where the signal is unambiguous in every language
// handled here. "Dime si puedes" stays a statement; "¿Puedes decirme?" does not.

// interrogativeOpeners are the leading words that make an utterance a question
// almost regardless of what follows. Kept per language rather than merged: "a"
// and "e" style collisions across languages are exactly how a list like this
// starts producing false positives.
var interrogativeOpeners = map[string][]string{
	"en": {
		"what", "why", "when", "where", "who", "whom", "whose", "which", "how",
		"is", "are", "was", "were", "am",
		"do", "does", "did",
		"can", "could", "will", "would", "should", "shall", "may", "might",
		"have", "has", "had",
		"any", "anyone", "anybody",
	},
	// Spanish marks a yes/no question by intonation alone, so a leading word only counts when it
	// cannot open a statement: the accented interrogatives (unaccented "que", "como", "cuando" are
	// relatives and conjunctions: "Que sí", "Como te decía"), and second-person asks. "Es", "está",
	// "hay", "puede" and "tiene" open statements as often as questions ("Es para dos", "Está bien").
	// "Me" and "por" are judged with the next word (spanishPairOpens): "Me escuchas" asks, "Me llamo
	// Manolo" does not — that one was marked a question on a real call (2026-09-23), and "Por favor…"
	// is not a question while "Por qué…" is.
	"es": {
		"qué", "cómo", "cuándo", "dónde", "quién", "quiénes", "cuál", "cuáles",
		"cuánto", "cuánta", "cuántos", "cuántas",
		"puedes", "podrías", "podéis", "tienes", "tenéis", "eres", "estás",
		"sabes", "sabéis", "quieres", "queréis", "necesitas",
	},
	// German, French, Italian and Portuguese: only words that open a question nearly every time they open an
	// utterance, measured on 2026-11-30 on the TTS corpus' conversational lines (vendor_corpus texts_<lang>_passes,
	// questions with their own "?" against statements and exclamations, which the recogniser also ends with a full stop).
	// The lists before kept articles, copulas and conjunctions ("o", "é", "sono", "e", "che", "hai") and marked
	// 68% (pt), 59% (it), 22% (fr) and 6% (de) of the question marks they added on statements: "O meu nome é Ana
	// Silva." reached the model as a question (reported by Sadiq's agents, 2026-11-30). Kept: openers with at least
	// ~90% questions; added: second-person wants and modals that were missing ("quer" 113/113, "vuoi" 70/70,
	// "möchtest" 23/23). French inverted forms ("veux-tu", "est-ce") are judged by their hyphen (frenchInversion).
	"de": {
		"was", "warum", "wann", "wo", "wer", "wen", "wem", "wessen", "welche",
		"welcher", "welches", "wie", "wieso", "weshalb",
		"ist", "sind", "war", "waren", "bin",
		"kann", "kannst", "können", "könnte", "könnten",
		"hast", "hat", "haben", "hatte",
		"darf", "soll", "sollte", "wird", "werden", "würde",
		"gibt",
		"möchtest", "möchten", "willst", "magst",
	},
	"fr": {
		"quoi", "pourquoi", "où", "qui", "quel", "quels", "quelles", "comment", "combien",
	},
	"it": {
		"cosa", "dove", "chi", "quale", "quali", "qual", "come", "quanti", "quante",
		"vuoi", "volete",
	},
	"pt": {
		"qual", "quais", "como", "quem", "onde", "quantos", "quantas", "porquê",
		"quer", "queres", "querem", "será",
	},
}

// restoreQuestionMark returns the transcript with a '?' where the recogniser
// should have put one. Unchanged when the transcript already carries terminal
// punctuation other than a full stop, or when it does not open with an
// interrogative.
func restoreQuestionMark(transcript string, lang Language) string {
	t := strings.TrimSpace(transcript)
	if t == "" {
		return transcript
	}

	// Already marked, or ends in punctuation that asserts something else.
	switch t[len(t)-1] {
	case '?', '!':
		return transcript
	}

	fields := strings.Fields(t)
	if len(fields) < 2 {
		// A single word is as likely to be an answer ("Sí") as a question.
		return transcript
	}

	openers, ok := interrogativeOpeners[normalizeLangKey(lang)]
	if !ok {
		return transcript
	}

	first := strings.ToLower(strings.Trim(fields[0], ".,;:¿¡\"'()"))
	found := false
	for _, w := range openers {
		if first == w {
			found = true
			break
		}
	}
	if !found && normalizeLangKey(lang) == "es" {
		found = spanishPairOpens(first, strings.ToLower(strings.Trim(fields[1], ".,;:¿¡\"'()")))
	}
	if !found && normalizeLangKey(lang) == "fr" {
		found = frenchInversion(first)
	}
	if !found {
		return transcript
	}

	// Replace a trailing full stop rather than appending after it; leave any
	// other ending alone and just add the mark.
	if t[len(t)-1] == '.' {
		t = strings.TrimRight(t[:len(t)-1], " ")
	}
	return t + "?"
}

// spanishPairOpens reports whether a Spanish utterance opening with first, second is a question:
// "por qué", or "me" before a second-person verb ("me escuchas", "me oyes", "me dices", "me podéis")
// rather than a first- or third-person one ("me llamo", "me gustaría", "me interesa").
func spanishPairOpens(first, second string) bool {
	switch first {
	case "por":
		return second == "qué"
	case "me":
		return strings.HasSuffix(second, "s")
	}
	return false
}

// normalizeLangKey maps a Language to the two-letter key used above. Anything
// unrecognised returns "", which disables restoration rather than guessing with
// another language's word list.
func normalizeLangKey(lang Language) string {
	s := strings.ToLower(strings.TrimSpace(string(lang)))
	if s == "" {
		return "en"
	}
	if i := strings.IndexAny(s, "-_"); i > 0 {
		s = s[:i]
	}
	switch s {
	case "en", "es", "de", "fr", "it", "pt":
		return s
	case "english":
		return "en"
	case "spanish", "castellano":
		return "es"
	case "german", "deutsch":
		return "de"
	case "french", "francais":
		return "fr"
	case "italian", "italiano":
		return "it"
	case "portuguese", "portugues":
		return "pt"
	}
	return ""
}

// frenchInversion reports whether a French utterance opens with an inverted verb and subject ("veux-tu", "pouvez-vous",
// "a-t-il") or with "est-ce" / "qu'est-ce": the hyphen makes it a question, where the verb alone ("est", "a") opens
// statements as often. 30/30 "veux-tu", 23/23 "qu'est-ce", 18/18 "est-ce", 13/13 "voulez-vous" on the corpus above.
func frenchInversion(first string) bool {
	if first == "est-ce" || first == "qu'est-ce" || first == "qu’est-ce" {
		return true
	}
	for _, p := range []string{"-tu", "-vous", "-il", "-elle", "-ils", "-elles", "-on", "-je", "-nous"} {
		if strings.HasSuffix(first, p) && len(first) > len(p)+1 {
			return true
		}
	}
	return false
}
