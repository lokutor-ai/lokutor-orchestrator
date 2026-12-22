package orchestrator

import (
	"strings"
	"testing"
)

// Every "# How you speak" (three generations, each language's own, a region's, no language) gets the letters rule when
// the session has it: once, as its own line after the numbers rule, in the platform's section and not in the agent's
// text, with the tool-argument clause; without it the prompt is as before. With the figures' exception too, each is
// there once and the exception still hangs on the numbers rule.
func TestSpokenLettersRuleInEverySection(t *testing.T) {
	persona := "Eres la recepcionista.\n" + numbersRule // an agent's own copy of the line stays as written
	for _, lang := range []Language{"", "es", "es-MX", "es-AR", "en", "ca", "gl", "eu", "pt", "fr", "de", "it", "nl", "pl", "ro", "ru"} {
		name := ""
		if languageIsPinned(lang) {
			name = languageCodeToName(lang)
		}
		rule := lettersRule(name)
		if strings.Contains(rule, "%") || !strings.Contains(rule, "in a tool a name, a code or an e-mail address is always its real characters") {
			t.Fatalf("%q: the rule is not whole: %s", lang, rule)
		}
		for _, rules := range []speakingRules{rulesV1, rulesV2, rulesV3} {
			off := composeSystemPromptRules(persona, lang, "mem", "rec", rules)
			on := composeSystemPromptRules(persona, lang, "mem", "rec", rules|rulesLetters)
			if strings.Contains(off, "your voice cannot say a bare letter") {
				t.Fatalf("%q rules %d: the rule without the switch", lang, rules)
			}
			if strings.Count(on, rule) != 1 {
				t.Fatalf("%q rules %d: the rule is in the prompt %d times, want 1", lang, rules, strings.Count(on, rule))
			}
			if strings.Replace(on, "\n"+rule, "", 1) != off {
				t.Fatalf("%q rules %d: the switch changed more than the one line", lang, rules)
			}
			if !strings.Contains(on, numbersRule+"\n"+rule+"\n- No ") {
				t.Fatalf("%q rules %d: the rule is not its own line after the numbers rule", lang, rules)
			}
			if strings.Index(on, rule) > strings.Index(on, "# Conversation Context") {
				t.Fatalf("%q rules %d: the rule landed in the agent's text", lang, rules)
			}
			both := composeSystemPromptRules(persona, lang, "mem", "rec", rules|rulesLetters|rulesFigures)
			if !strings.Contains(both, numbersRule+figuresRule+"\n"+rule+"\n") || strings.Count(both, figuresRule) != 1 || strings.Count(both, rule) != 1 {
				t.Fatalf("%q rules %d: with the figures' exception, each must be there once, the exception on the numbers rule", lang, rules)
			}
			if strings.Replace(both, "\n"+rule, "", 1) != composeSystemPromptRules(persona, lang, "mem", "rec", rules|rulesFigures) {
				t.Fatalf("%q rules %d: the letters rule changed the figures' prompt beyond its own line", lang, rules)
			}
		}
	}
}

// The examples are in the call's language where the platform writes in it, and a language without a section of its own
// is named and never given another language's letter names as its own.
func TestSpokenLettersExamplesFollowTheLanguage(t *testing.T) {
	for lang, want := range map[string]string{
		"Spanish": `"uve doble, i griega, ka, siete" for WYK7`, languageCodeToName("es-MX"): `"uve doble, i griega, ka, siete" for WYK7`,
		"Catalan": `"ve doble, i grega, ca, set" for WYK7`, "Galician": `"uve dobre, i grego, ka, sete" for WYK7`, "English": `"double you, why, kay, seven" for WYK7`,
		"German": "with the names the letters have in German", "": "the language you are speaking (in Spanish: a, be, ce",
	} {
		if got := lettersRule(lang); !strings.Contains(got, want) {
			t.Fatalf("%q: want %q in %s", lang, want, got)
		}
	}
	if strings.Contains(lettersRule("English"), "uve doble") || strings.Contains(lettersRule("Catalan"), "uve doble") {
		t.Fatal("a language with its own examples got Spanish ones")
	}
}

// The switch is the session's from the moment it is made, and every later rendering keeps it.
func TestSpokenLettersFollowsTheSession(t *testing.T) {
	on := New(nil, nil, nil, Config{Language: "es", SpeakingRulesV2: true, SpokenLetters: true, DictatedFigures: true})
	s := on.NewSessionWithDefaults("u")
	on.SetSystemPrompt(s, "Eres Marta.")
	if !strings.Contains(s.Context[0].Content, lettersRule("Spanish")) {
		t.Fatal("no letters rule in the session's prompt")
	}
	on.SetLanguage(s, "ca")
	on.SetCallerRecord(s, "Jordi")
	if strings.Count(s.Context[0].Content, lettersRule("Catalan")) != 1 || strings.Contains(s.Context[0].Content, "uve doble") ||
		strings.Count(s.Context[0].Content, figuresRule) != 1 {
		t.Fatal("the rule was lost, doubled or left in the old language when the prompt was rendered again")
	}
	off := New(nil, nil, nil, Config{Language: "es", SpeakingRulesV2: true})
	s2 := off.NewSessionWithDefaults("u")
	off.SetSystemPrompt(s2, "Eres Marta.")
	if s2.Context[0].Content != composeSystemPromptRules("Eres Marta.", "es", "", "", rulesV2) {
		t.Fatal("a session without the switch does not get the prompt as before")
	}
}
