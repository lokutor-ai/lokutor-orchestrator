package orchestrator

import (
	"strings"
	"testing"
)

// The fourth section renders for every language with its own examples, once, with no placeholder left, the numbers rule
// the figures exception attaches to and the unclear-speech rule; none of what the owner rejected is asked for.
func TestSpeakingRulesV4Sections(t *testing.T) {
	cases := []struct {
		lang Language
		want string
	}{
		{"es", `"…, así que…"`},
		{"es-ES", `"No pasa nada"`},
		{"ca", `"… i si vol…"`},
		{"en", `"…, so…"`},
		{"es-AR", "Talk the way people in Argentina talk"},
		{"fr", "Every word you say is French"},
		{"", "Only the words of the call's language"},
	}
	for _, c := range cases {
		p := composeSystemPromptRules("persona", c.lang, "", "", rulesV4|rulesFigures)
		for _, want := range []string{c.want, "One breath a turn", numbersRule + figuresRule, unclearSpeechRule} {
			if !strings.Contains(p, want) {
				t.Errorf("%q: v4 prompt lacks %q", c.lang, want)
			}
		}
		if strings.Contains(p, "{") || strings.Contains(p, "%!") || strings.Count(p, "# How you speak") != 1 {
			t.Errorf("%q: placeholder left or section repeated", c.lang)
		}
		for _, gone := range []string{"correct a word", `"vamos"`, "genial", "thinking as they talk", "y- y"} {
			if strings.Contains(p, gone) {
				t.Errorf("%q: v4 asks for %q", c.lang, gone)
			}
		}
		if len(speakingSectionV4(languageCodeToName(c.lang))) >= len(speakingSectionV2(languageCodeToName(c.lang))) {
			t.Errorf("%q: v4 is not shorter than v2", c.lang)
		}
	}
	if strings.Contains(speakingSectionV4("Mexican Spanish"), `"Vale"`) && strings.Contains(speakingSectionV4("Mexican Spanish"), "Mexico") {
		t.Error("a Latin American call lists Spain's vale as its opener")
	}
}

// The switch follows the session through every re-rendering and wins over the second and third; off, nothing changes.
func TestSpeakingRulesV4FollowsTheSession(t *testing.T) {
	o := New(nil, nil, nil, Config{Language: "es", SpeakingRulesV2: true, SpeakingRulesV3: true, SpeakingRulesV4: true})
	s := o.NewSessionWithDefaults("u")
	o.SetSystemPrompt(s, "Eres la recepcionista.")
	if !strings.Contains(s.Context[0].Content, "One breath a turn") || strings.Contains(s.Context[0].Content, "Speak in runs") {
		t.Fatal("SetSystemPrompt did not render v4")
	}
	o.SetLanguage(s, "en")
	if !strings.Contains(s.Context[0].Content, `"…, so…"`) {
		t.Fatal("a language change lost v4")
	}
	off := New(nil, nil, nil, Config{Language: "es", SpeakingRulesV2: true})
	so := off.NewSessionWithDefaults("u")
	off.SetSystemPrompt(so, "Eres la recepcionista.")
	if so.Context[0].Content != composeSystemPromptRules("Eres la recepcionista.", "es", "", "", rulesV2) {
		t.Fatal("off is not the second section byte for byte")
	}
}
