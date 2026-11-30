package orchestrator

import (
	"strings"
	"testing"
)

func TestRegionalSpanishKeepsItsLanguageEverywhere(t *testing.T) {
	if Language("es-AR").Base() != LanguageEs || Language("pt_BR").Base() != LanguagePt || Language("").Base() != "" {
		t.Fatal("Base")
	}
	if n := languageCodeToName("es-AR"); n != "Argentine Spanish" {
		t.Errorf("name %q", n)
	}
	if n := languageCodeToName("pt-BR"); n != "Portuguese" { // a region the platform does not name: its base language
		t.Errorf("name %q", n)
	}
	// Spain: Spain's text; Latin America: its own, naming the place, with none of Spain's words in its examples.
	if speakingSection(languageCodeToName("es-ES")) != speakingByLanguage["Spanish"] {
		t.Error("es-ES speaking rules")
	}
	ar := speakingSection(languageCodeToName("es-AR"))
	if !strings.Contains(ar, "people in Argentina talk") || strings.Contains(ar, "lo tengo fatal") ||
		!strings.Contains(ar, `React first ("bueno"`) || strings.Contains(ar, "no te he oído") {
		t.Errorf("es-AR speaking rules: %s", ar)
	}
	// The fixed lines: never English for a region, never "vale" or "he oído" outside Spain.
	for _, l := range []Language{"es-MX", "es-AR", "es-419"} {
		for _, s := range append(toolFillerPool(l), thinkingFillerForLang(l), gotItForLang(l), notHeardPrompt(l)) {
			if strings.Contains(strings.ToLower(s), "vale") || strings.Contains(s, "he oído") || strings.Contains(s, "let me") {
				t.Errorf("%s: %q", l, s)
			}
		}
	}
	if notHeardPrompt("es-ES") != notHeardPrompt("es") || gotItForLang("ca-ES") != gotItForLang("ca") {
		t.Error("a region falls back to its base language's lines")
	}
	p := composeSystemPrompt("Eres la recepcionista.", "es-AR", "", "")
	if !strings.Contains(p, "Speak only Argentine Spanish") {
		t.Errorf("prompt: %s", p)
	}
}

// A pinned language without a section of its own is named in its speaking rules, and those rules carry no Spanish
// example for the model to copy (2026-11-30: French, German, Portuguese, Dutch, Polish and Russian calls opened in Spanish).
func TestSpeakingRulesNameTheCallsLanguage(t *testing.T) {
	for _, name := range []string{"French", "German", "Italian", "Portuguese", "Galician", "Basque", "Dutch", "Polish", "Romanian", "Russian"} {
		s := speakingSection(name)
		if !strings.Contains(s, "Every word you say is "+name) {
			t.Fatalf("%s: the speaking rules do not name the language", name)
		}
		for _, es := range []string{"jueves", "a ver", "¿no?", "pues", "vale"} {
			if strings.Contains(s, es) {
				t.Fatalf("%s: a Spanish example %q is left in the speaking rules", name, es)
			}
		}
	}
	if speakingSection("Spanish") == speakingSection("French") || speakingSection("") != speakingAnyLanguage {
		t.Fatal("Spanish keeps its own section and a call with no language the shared one")
	}
}

// The default opening names a pinned language; an agent's own opening instruction, and a call with none pinned, are as written.
func TestOpeningInstructionNamesTheLanguage(t *testing.T) {
	if got := openingInstructionFor(OpeningTrigger, "fr"); !strings.Contains(got, "in French") || strings.Contains(got, "configured language") {
		t.Fatalf("fr: %q", got)
	}
	if got := openingInstructionFor(OpeningTrigger, ""); got != OpeningTrigger {
		t.Fatalf("no language: %q", got)
	}
	if !IsOpeningTrigger(openingInstructionFor(OpeningTrigger, "es-MX")) || !IsOpeningTrigger(OpeningTrigger) || IsOpeningTrigger("hola") {
		t.Fatal("IsOpeningTrigger")
	}
	if got := openingInstructionFor("Greet them as Pepe.", "fr"); got != "Greet them as Pepe." {
		t.Fatalf("own instruction: %q", got)
	}
}
