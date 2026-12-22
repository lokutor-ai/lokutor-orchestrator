package orchestrator

import (
	"strings"
	"testing"
)

// A call's speaking rules carry examples in its own language when the platform has them: a Catalan call that read Spanish
// examples said "uf, vaya" and "a ver" to Catalan callers (2026-11-26).
func TestSpeakingRulesAreInTheCallsLanguage(t *testing.T) {
	spanishOnly := []string{"uf, vaya", "a ver", "¿no?", "es que hoy no abrimos", "¿Hay algo más"}
	englishOnly := []string{"I guess", "Great question!", "oh, nice"}
	catalan := buildSystemPrompt("persona", "Catalan")
	for _, w := range append(spanishOnly, englishOnly...) {
		if strings.Contains(catalan, w) {
			t.Errorf("Catalan call: %q from another language's examples", w)
		}
	}
	for _, w := range []string{"a veure", "d'acord", "Hi ha res més en què el pugui ajudar?"} {
		if !strings.Contains(catalan, w) {
			t.Errorf("Catalan call: missing %q", w)
		}
	}
	// "em" is a Catalan word ("em dius el teu nom?"), not a hesitation sound there.
	if strings.Contains(catalan, `"em",`) {
		t.Error(`Catalan call: "em" listed as a sound`)
	}
	english := buildSystemPrompt("persona", "English")
	for _, w := range spanishOnly {
		if strings.Contains(english, w) {
			t.Errorf("English call: %q", w)
		}
	}
	spanish := buildSystemPrompt("persona", "Spanish")
	for _, w := range englishOnly {
		if strings.Contains(spanish, w) {
			t.Errorf("Spanish call: %q", w)
		}
	}
	// A call with no language pinned keeps the Spanish and English examples. Every other pinned language gets English
	// illustrations only, with its own name (2026-11-30: French, German, Portuguese... calls copied the Spanish ones).
	auto := buildSystemPromptAutoLanguage("persona")
	if !strings.Contains(auto, "el jueves lo tengo fatal") || !strings.Contains(auto, "I could ask, though?") {
		t.Errorf("no examples:\n%s", auto)
	}
	french := buildSystemPrompt("persona", "French")
	if strings.Contains(french, "el jueves lo tengo fatal") || !strings.Contains(french, "I could ask, though?") ||
		!strings.Contains(french, "Every word you say is French") {
		t.Errorf("French call:\n%s", french)
	}
}

// The rules every language shares (2026-11-26): what is written is spoken, and a self-correction is never of a fact.
func TestSpeakingRulesEveryLanguageShares(t *testing.T) {
	for _, lang := range []string{"Spanish", "Catalan", "English", "French", ""} {
		s := speakingSection(lang)
		for _, want := range []string{
			"every word you write is said to the caller as it stands",
			"One question at most",
			"never a fact",
			"Don't read back what they said; confirm only what matters.",
			"Numbers, dates and times as words, never digits.",
		} {
			if !strings.Contains(s, want) {
				t.Errorf("%q: missing %q", lang, want)
			}
		}
		if strings.Contains(s, "el martes, bueno, no, el miércoles") {
			t.Errorf("%q: the self-correction example corrects a fact", lang)
		}
		if !strings.HasPrefix(s, "# How you speak\n") || strings.Contains(s, "%") {
			t.Errorf("%q: section header or a format verb:\n%s", lang, s)
		}
	}
}

// No version of the speaking rules asks the agent to repeat a word or to cut one and start it again, and the third no
// longer closes runs with "vamos" or "¿sabe?" (the owner, 2026-12-22, after a real call: "Y- y como solo…", and a register
// too informal). Nothing forbids phrases either: the rules just stop asking, and keep the one rule they had against a
// word said twice running.
func TestSpeakingRulesDoNotAskForRestarts(t *testing.T) {
	for _, lang := range []Language{LanguageEn, "es", "es-MX", "ca", "fr", "de", ""} {
		for _, rules := range []speakingRules{rulesV1, rulesV2, rulesV3} {
			prompt := composeSystemPromptRules("persona", lang, "", "", rules)
			i := strings.Index(prompt, "# How you speak")
			if i < 0 {
				t.Fatalf("lang %q rules %d: no speaking section", lang, rules)
			}
			section := prompt[i:]
			if j := strings.Index(section[1:], "\n# "); j >= 0 {
				section = section[:j+1]
			}
			for _, asked := range []string{"repeat a word", "start a word again", "cut yourself off", "- y ", "y, y ", "I, I mean", "and, and then", "i, i després", "que- ", "el- el", "vamos", "The dash is how"} {
				if strings.Contains(section, asked) {
					t.Errorf("lang %q rules %d: the speaking rules still hold %q", lang, rules, asked)
				}
			}
			if !strings.Contains(section, "twice in a row") {
				t.Errorf("lang %q rules %d: the rule against a word said twice running is gone", lang, rules)
			}
			if strings.Contains(section, "twice in a row except") {
				t.Errorf("lang %q rules %d: the rule against a word said twice running still makes an exception", lang, rules)
			}
		}
	}
	if v3 := speakingSectionV3("Spanish"); !strings.Contains(v3, "polite and professional") || strings.Contains(v3, "uf, vaya") {
		t.Errorf("the third rules' register: %q", v3)
	}
}
