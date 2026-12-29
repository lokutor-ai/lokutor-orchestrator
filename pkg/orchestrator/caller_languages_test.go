package orchestrator

import (
	"strings"
	"testing"
)

// The languages a session may speak replace the open language block, whatever order they and the prompt are set in, and
// under every speaking section; a pinned language and a list of one leave the prompt as it was.
func TestCallerLanguagesInThePrompt(t *testing.T) {
	langs := []Language{"es-ES", LanguageCa, LanguageEn}
	for _, v2 := range []bool{false, true} {
		conf := DefaultConfig()
		conf.SpeakingRulesV2 = v2
		o := New(nil, nil, nil, conf)
		system := func(s *ConversationSession) string { return s.GetContextCopy()[0].Content }

		before, after, open := o.NewSessionWithDefaults("a"), o.NewSessionWithDefaults("b"), o.NewSessionWithDefaults("c")
		for _, s := range []*ConversationSession{before, after, open} {
			o.SetLanguage(s, "")
		}
		o.SetCallerLanguages(before, langs, nil)
		o.SetSystemPrompt(before, "persona")
		o.SetSystemPrompt(after, "persona")
		o.SetCallerLanguages(after, langs, nil)
		o.SetSystemPrompt(open, "persona")

		got := system(before)
		if got != system(after) {
			t.Fatal("the prompt depends on whether the languages or the instructions were set first")
		}
		if !strings.Contains(got, "Catalan and English, and in no other language") || strings.Contains(got, "do not switch again") {
			t.Fatalf("prompt without the languages, or with the open block still in it:\n%s", got)
		}
		if n := strings.Count(got, "# Language\n"); n != 1 {
			t.Fatalf("%d language sections, want 1", n)
		}
		if !strings.Contains(system(open), autoLanguageSection) {
			t.Fatal("a session with no list lost the open block")
		}
		o.SetCallerLanguages(after, langs[:1], nil)
		if system(after) != system(open) {
			t.Fatal("a list of one language must leave the open choice")
		}
		o.SetLanguage(before, LanguageEs)
		if strings.Contains(system(before), "in no other language. Your first words") {
			t.Fatal("a pinned language must win over the list")
		}
		o.SetLanguage(before, "")
		o.SetCallerRecord(before, "Ana, cliente")
		if s := system(before); !strings.Contains(s, "in no other language") || !strings.Contains(s, "Ana, cliente") {
			t.Fatal("the caller's record dropped the languages, or was dropped")
		}
	}
}

// Each reply is asked for in the language the caller was last heard in, whatever the pinned-language switch says.
func TestCallerLanguageNote(t *testing.T) {
	o := New(nil, nil, nil, DefaultConfig())
	s := o.NewSessionWithDefaults("a")
	o.SetLanguage(s, "")
	heard := Language("es-ES")
	o.SetCallerLanguages(s, []Language{"es-ES", LanguageCa, LanguageEn}, func() Language { return heard })
	note := func() string {
		n := s.ReplyNotes()
		if len(n) != 1 {
			t.Fatalf("%d notes, want 1", len(n))
		}
		return n[0].Content
	}
	own := languageCodeToName("es-ES")
	if got := note(); !strings.HasPrefix(got, "(Reply wholly in "+own+", or in Catalan or English if") {
		t.Errorf("note: %s", got)
	}
	heard = LanguageCa
	if got := note(); !strings.HasPrefix(got, "(Reply wholly in Catalan, or in "+own+" or English if") {
		t.Errorf("after the caller changed: %s", got)
	}
	o.SetCallerLanguages(s, []Language{LanguageEs, LanguageCa}, nil)
	if got := note(); !strings.Contains(got, "whichever of Spanish or Catalan the caller is speaking") {
		t.Errorf("nobody listening: %s", got)
	}
	o.SetCallerLanguages(s, nil, nil)
	if len(s.ReplyNotes()) != 0 {
		t.Error("a note without a list")
	}
}
