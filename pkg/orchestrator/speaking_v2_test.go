package orchestrator

import (
	"strings"
	"testing"
)

// With the switch off, every rendering is the one composeSystemPrompt always made.
func TestSpeakingRulesV2OffIsUnchanged(t *testing.T) {
	for _, lang := range []Language{"es", "es-AR", "ca", "en", "fr", "", "auto"} {
		if composeSystemPromptRules("persona", lang, "mem", "rec", rulesV1) != composeSystemPrompt("persona", lang, "mem", "rec") {
			t.Fatalf("%q: off is not the old prompt", lang)
		}
	}
}

func TestSpeakingRulesV2Sections(t *testing.T) {
	cases := []struct {
		lang Language
		want string
	}{
		{"es", "Ask only when you need an answer to go on"},
		{"ca", `"M'ho diu?"`},
		{"en", `"Does that work?"`},
		{"es-AR", "Talk the way people in Argentina talk"},
		{"fr", "Every word you say is French"},
		{"", `"I don't know"`},
	}
	for _, c := range cases {
		p := composeSystemPromptRules("persona", c.lang, "", "", rulesV2)
		if !strings.Contains(p, c.want) {
			t.Errorf("%q: v2 prompt lacks %q", c.lang, c.want)
		}
		if strings.Contains(p, "%!") || strings.Contains(p, "%[1]s") {
			t.Errorf("%q: unformatted verb in the prompt", c.lang)
		}
		if strings.Count(p, "# How you speak") != 1 {
			t.Errorf("%q: %d speaking sections", c.lang, strings.Count(p, "# How you speak"))
		}
		if p == composeSystemPrompt("persona", c.lang, "", "") {
			t.Errorf("%q: v2 renders the old prompt", c.lang)
		}
	}
	// The tag question is gone from the habits; Spain's words stay out of Latin American calls.
	if strings.Contains(speakingSectionV2("Spanish"), `tag a question on`) {
		t.Error("v2 still asks for tag questions")
	}
	if strings.Contains(speakingLatAmV2("Mexico"), `React first ("vale"`) {
		t.Error("Latin American v2 reacts with Spain's vale")
	}
}

// The session keeps the switch through every re-rendering: the prompt, a language change and a caller record.
func TestSpeakingRulesV2FollowsTheSession(t *testing.T) {
	o := New(nil, nil, nil, Config{Language: "es", SpeakingRulesV2: true})
	s := o.NewSessionWithDefaults("u")
	o.SetSystemPrompt(s, "Eres la recepcionista.")
	if !strings.Contains(s.Context[0].Content, "Ask only when you need an answer to go on") {
		t.Fatal("SetSystemPrompt did not render v2")
	}
	o.SetLanguage(s, "en")
	if !strings.Contains(s.Context[0].Content, `"Does that work?"`) {
		t.Fatal("SetLanguage dropped v2")
	}
	o.SetCallerRecord(s, "Cliente desde 2020.")
	if !strings.Contains(s.Context[0].Content, `"Does that work?"`) {
		t.Fatal("SetCallerRecord dropped v2")
	}
	off := New(nil, nil, nil, Config{Language: "es"})
	s2 := off.NewSessionWithDefaults("u")
	off.SetSystemPrompt(s2, "Eres la recepcionista.")
	if s2.Context[0].Content != composeSystemPrompt("Eres la recepcionista.", "es", "", "") {
		t.Fatal("a session without the switch does not get the old prompt")
	}
}

func TestSpeakingRulesV3SpanishOnly(t *testing.T) {
	es := composeSystemPromptRules("persona", "es", "", "", rulesV3)
	if !strings.Contains(es, "Speak in runs") {
		t.Fatal("Spanish call on v3 lacks the third section")
	}
	en := composeSystemPromptRules("persona", "en", "", "", rulesV3)
	if en != composeSystemPromptRules("persona", "en", "", "", rulesV2) {
		t.Fatal("English call on v3 must render the second section")
	}
	if speakingRulesFor(true, true, false) != rulesV3 || speakingRulesFor(true, false, false) != rulesV2 || speakingRulesFor(false, false, false) != rulesV1 || speakingRulesFor(true, true, true) != rulesV4 {
		t.Fatal("speakingRulesFor")
	}
}
