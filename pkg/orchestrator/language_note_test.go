package orchestrator

import (
	"context"
	"sync"
	"testing"
)

// msgsLLM keeps the messages of every request.
type msgsLLM struct {
	mu   sync.Mutex
	seen [][]Message
}

func (m *msgsLLM) Name() string { return "msgsLLM" }

func (m *msgsLLM) Complete(ctx context.Context, messages []Message, tools []Tool) (string, error) {
	m.mu.Lock()
	m.seen = append(m.seen, append([]Message(nil), messages...))
	m.mu.Unlock()
	return "Claro.", nil
}

func noteSession(on bool, lang Language) *ConversationSession {
	cfg := DefaultConfig()
	cfg.PinnedLanguageNote = on
	o := NewWithAllLayers(&MockSTTProvider{}, &msgsLLM{}, &countingTTS{}, nil, cfg, &NoOpLogger{})
	s := o.NewSessionWithDefaults("u")
	o.SetSystemPrompt(s, "Eres la recepcionista.")
	o.SetLanguage(s, lang) // "" too: a session starts in Config.Language
	return s
}

// The note is there only with the switch on and a pinned language, in that language, and never in the history.
func TestReplyNotesOnlyForPinnedLanguageWithTheSwitch(t *testing.T) {
	if n := noteSession(false, LanguageEs).ReplyNotes(); n != nil {
		t.Fatalf("switch off: %+v", n)
	}
	for _, lang := range []Language{"", "auto"} {
		if n := noteSession(true, lang).ReplyNotes(); n != nil {
			t.Fatalf("language %q is not pinned: %+v", lang, n)
		}
	}
	s := noteSession(true, LanguageEs)
	n := s.ReplyNotes()
	if len(n) != 1 || n[0].Role != "user" || n[0].Content != "(Reply in Spanish, with only the words the caller hears.)" {
		t.Fatalf("pinned es: %+v", n)
	}
	s.AddMessage("user", "Hola, bon dia.")
	msgs := withReplyNotes(s.GetContextCopy(), s)
	if last := msgs[len(msgs)-1]; last.Content != n[0].Content {
		t.Fatalf("the note is not last: %+v", last)
	}
	for _, m := range s.GetContextCopy() {
		if m.Content == n[0].Content {
			t.Fatal("the note was kept in the history")
		}
	}
	// SetLanguage mid-call: the note follows the language.
	(&Orchestrator{}).SetLanguage(s, LanguageEn)
	if n := s.ReplyNotes(); len(n) != 1 || n[0].Content != "(Reply in English, with only the words the caller hears.)" {
		t.Fatalf("after SetLanguage en: %+v", n)
	}
}

// A speculative reply is asked with the same note after the caller's words as the turn's request, so one taken over
// was asked as the turn would have been.
func TestSpeculativeRequestCarriesTheReplyNotes(t *testing.T) {
	t.Setenv("SPECULATIVE_STREAM", "0")
	llm := &msgsLLM{}
	orch := NewWithAllLayers(&MockSTTProvider{transcribeResult: "x"}, llm, &countingTTS{}, nil, DefaultConfig(), &NoOpLogger{})
	s := noteSession(true, LanguageEn)
	se := NewSpeculativeExecutor(0)
	se.SetReplyNotes(s.ReplyNotes)
	se.StartFromTranscript(context.Background(), orch, "hola, quería una cita", s.GetContextCopy(), nil)
	if _, ok := se.Await(context.Background(), "Hola, quería una cita."); !ok {
		t.Fatal("no speculative reply")
	}
	llm.mu.Lock()
	defer llm.mu.Unlock()
	if len(llm.seen) != 1 {
		t.Fatalf("requests: %d", len(llm.seen))
	}
	msgs := llm.seen[0]
	if len(msgs) < 2 || msgs[len(msgs)-2].Content != "hola, quería una cita" || msgs[len(msgs)-1].Content != pinnedLanguageNote("English") {
		t.Fatalf("request tail: %+v", msgs[len(msgs)-2:])
	}
}
