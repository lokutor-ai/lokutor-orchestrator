package orchestrator

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// linesLLM answers each request with the next of its lines and keeps what it was asked.
type linesLLM struct {
	mu    sync.Mutex
	lines []string
	asked [][]Message
}

func (l *linesLLM) Name() string { return "linesLLM" }
func (l *linesLLM) Complete(ctx context.Context, messages []Message, tools []Tool) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, append([]Message(nil), messages...))
	if n := len(l.asked); n <= len(l.lines) {
		return l.lines[n-1], nil
	}
	return "", nil
}
func (l *linesLLM) notes() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, m := range l.asked {
		out = append(out, m[len(m)-1].Content)
	}
	return out
}

// unheard runs one utterance of real speech the recogniser returns nothing for: 2.2 s over a reply already stopped.
func unheard(stream *ManagedStream, seq int) {
	stream.mu.Lock()
	stream.pendingBargeIn = true
	stream.pendingBargeGen = stream.payloadGen
	stream.onset = heardSnapshot{gen: stream.payloadGen, at: time.Now().Add(-2 * time.Second), stopped: true}
	stream.state = StateListening
	stream.utteranceSeq = seq
	stream.inflightUtterances = 1
	stream.mu.Unlock()
	const dur = 2160 * time.Millisecond
	stream.processUtterance(make([]byte, int(dur.Milliseconds())*32), dur, seq)
}

// When the caller speaks and no words arrive, the model writes the line that asks them again. It is told what
// happened, each time what it has already said at such moments in this call, and the third time in a row to stop
// asking for a repeat. The platform used to say one fixed sentence per language, the same every time.
func TestNotHeardIsAskedInTheModelsOwnWords(t *testing.T) {
	log := &recordingLogger{}
	llm := &linesLLM{lines: []string{"What day suits you?", "Which day was it, sorry?", "Is Tuesday fine, yes or no?", "Tuesday it is.", "And the time?"}}
	tts := &saidTTS{audioMs: 100}
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 0
	orch := NewWithAllLayers(nsSTT{}, llm, tts, nil, cfg, log)
	session := NewConversationSession("unheard")
	session.CurrentLanguage = "es"
	stream := orch.NewManagedStream(context.Background(), session)
	defer stream.Close()
	stream.SetTransportPlaysThroughBargeIn(true)
	go func() {
		for range stream.Events() {
		}
	}()

	for seq := 1; seq <= 3; seq++ {
		unheard(stream, seq)
	}
	if said, want := strings.Join(tts.said(), " | "), "What day suits you? | Which day was it, sorry? | Is Tuesday fine, yes or no?"; said != want {
		t.Fatalf("said %q, want the model's own three lines %q\n%s", said, want, log.dump())
	}
	if fixed := notHeardPrompt("es"); strings.Contains(strings.Join(tts.said(), " "), fixed) {
		t.Fatalf("the fixed line %q was said", fixed)
	}
	notes := llm.notes()
	if len(notes) != 3 {
		t.Fatalf("the model was asked %d times, want 3", len(notes))
	}
	for i, n := range notes {
		if !strings.HasPrefix(n, "[Note from the system") || !strings.Contains(n, "about 2 seconds") {
			t.Errorf("request %d did not carry the note of what happened: %q", i+1, n)
		}
	}
	if strings.Contains(notes[0], "before in this call") {
		t.Errorf("the first note speaks of earlier times: %q", notes[0])
	}
	if !strings.Contains(notes[1], "once before") || !strings.Contains(notes[1], `"What day suits you?"`) || strings.Contains(notes[1], "change tactic") {
		t.Errorf("the second note must quote the first line and not yet change tactic: %q", notes[1])
	}
	if !strings.Contains(notes[2], "twice before") || !strings.Contains(notes[2], "the last two in a row") ||
		!strings.Contains(notes[2], `"Which day was it, sorry?"`) || !strings.Contains(notes[2], "change tactic") {
		t.Errorf("the third note in a row must quote both lines and ask for another tactic: %q", notes[2])
	}
	for _, m := range stream.session.GetContextCopy() {
		if strings.Contains(m.Content, notHeardTrigger) || strings.Contains(m.Content, "[Note from the system") {
			t.Errorf("the note reached the conversation's history: %+v", m)
		}
	}

	// A turn of theirs that is understood ends the run: the next time is not "in a row", but the call's earlier
	// lines are still shown.
	stream.session.AddMessage("user", "Tuesday.")
	stream.runLLMAndTTS(context.Background(), "Tuesday.")
	unheard(stream, 5)
	notes = llm.notes()
	last := notes[len(notes)-1]
	if strings.Contains(last, "in a row") || strings.Contains(last, "change tactic") || !strings.Contains(last, "3 times before") {
		t.Errorf("after an understood turn the note must count the call's 3 earlier times and none in a row: %q", last)
	}
	if log.count("INFO Caller not heard: the agent asks in its own words") != 4 {
		t.Errorf("each time must be logged:\n%s", log.dump())
	}
}

// A model that gives nothing does not leave the caller in silence: the fixed line of the call's language is said, and
// logged as the fallback it is.
func TestNotHeardFallsBackToTheFixedLine(t *testing.T) {
	log := &recordingLogger{}
	tts := &saidTTS{audioMs: 100}
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 0
	orch := NewWithAllLayers(nsSTT{}, &linesLLM{}, tts, nil, cfg, log)
	session := NewConversationSession("unheard-fallback")
	session.CurrentLanguage = "es"
	stream := orch.NewManagedStream(context.Background(), session)
	defer stream.Close()
	stream.SetTransportPlaysThroughBargeIn(true)
	go func() {
		for range stream.Events() {
		}
	}()
	unheard(stream, 1)
	if said := strings.Join(strings.Fields(strings.Join(tts.said(), " ")), " "); said != notHeardPrompt("es") {
		t.Fatalf("said %q, want the fixed line\n%s", said, log.dump())
	}
	if log.count("WARN Caller not heard: the model gave no line, saying the fixed one") != 1 {
		t.Fatalf("the fallback left no evidence:\n%s", log.dump())
	}
}

// Every prompt, whatever its language or speaking rules, ends "How you speak" with the rule for words that arrive
// broken, and none shows a sentence for asking again: the one the first rules showed was the one every agent said.
func TestEveryPromptCarriesTheUnclearSpeechRule(t *testing.T) {
	for _, lang := range []Language{LanguageEn, "es", "es-MX", "ca", "gl", "eu", "pt", "fr", "it", "de", "nl", "pl", "ro", "ru", ""} {
		for _, rules := range []struct{ v2, v3, v4 bool }{{false, false, false}, {true, false, false}, {false, true, false}, {true, false, true}} {
			prompt := composeSystemPromptRules("You are Ana.", lang, "", "", speakingRulesFor(rules.v2, rules.v3, rules.v4))
			if strings.Count(prompt, unclearSpeechRule) != 1 {
				t.Errorf("lang %q rules %+v: the prompt carries the rule %d times", lang, rules, strings.Count(prompt, unclearSpeechRule))
			}
			if i, j := strings.Index(prompt, "# How you speak"), strings.Index(prompt, unclearSpeechRule); i < 0 || j < i {
				t.Errorf("lang %q rules %+v: the rule is not in How you speak", lang, rules)
			}
			lower := strings.ToLower(prompt)
			for _, example := range []string{"no te he oído", "no t'he sentit", "i didn't catch that", "no te escuché"} {
				if strings.Contains(lower, example) {
					t.Errorf("lang %q rules %+v: the prompt still shows %q as a way to ask again", lang, rules, example)
				}
			}
		}
	}
	for _, r := range unclearSpeechRule {
		if r > 127 {
			t.Fatalf("the rule holds %q: it must not carry words of any one language", r)
		}
	}
}
