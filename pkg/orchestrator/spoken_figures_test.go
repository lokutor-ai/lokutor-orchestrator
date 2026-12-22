package orchestrator

import (
	"strings"
	"testing"
)

// Every "# How you speak" (three generations, each language's own, a region's, no language) gets the exception when
// the session has it, once, in the platform's section and not in the agent's text; without it the prompt is as before.
func TestDictatedFiguresRuleInEverySection(t *testing.T) {
	persona := "Eres la recepcionista.\n" + numbersRule // an agent's own copy of the line stays as written
	for _, lang := range []Language{"", "es", "es-MX", "es-AR", "en", "ca", "gl", "eu", "pt", "fr", "de", "it", "nl"} {
		for _, rules := range []speakingRules{rulesV1, rulesV2, rulesV3} {
			off := composeSystemPromptRules(persona, lang, "mem", "rec", rules)
			on := composeSystemPromptRules(persona, lang, "mem", "rec", rules|rulesFigures)
			if strings.Contains(off, figuresRule) {
				t.Fatalf("%q rules %d: the exception without the switch", lang, rules)
			}
			if strings.Count(on, figuresRule) != 1 {
				t.Fatalf("%q rules %d: the exception is in the prompt %d times, want 1", lang, rules, strings.Count(on, figuresRule))
			}
			if strings.Replace(on, figuresRule, "", 1) != off {
				t.Fatalf("%q rules %d: the switch changed more than the one rule", lang, rules)
			}
			if strings.Index(on, figuresRule) > strings.Index(on, "# Conversation Context") {
				t.Fatalf("%q rules %d: the exception landed in the agent's text", lang, rules)
			}
		}
	}
}

// The switch is the session's from the moment it is made, and every later rendering keeps it.
func TestDictatedFiguresFollowsTheSession(t *testing.T) {
	on := New(nil, nil, nil, Config{Language: "gl", SpeakingRulesV2: true, DictatedFigures: true})
	s := on.NewSessionWithDefaults("u")
	on.SetSystemPrompt(s, "Es Uxía.")
	if !strings.Contains(s.Context[0].Content, figuresRule) {
		t.Fatal("no exception in the session's prompt")
	}
	on.SetLanguage(s, "ca")
	on.SetCallerRecord(s, "Jordi")
	if strings.Count(s.Context[0].Content, figuresRule) != 1 {
		t.Fatal("the exception was lost or doubled when the prompt was rendered again")
	}
	off := New(nil, nil, nil, Config{Language: "gl", SpeakingRulesV2: true})
	s2 := off.NewSessionWithDefaults("u")
	off.SetSystemPrompt(s2, "Es Uxía.")
	if s2.Context[0].Content != composeSystemPromptRules("Es Uxía.", "gl", "", "", rulesV2) {
		t.Fatal("a session without the switch does not get the prompt as before")
	}
}
