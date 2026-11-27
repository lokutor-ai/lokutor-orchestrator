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
