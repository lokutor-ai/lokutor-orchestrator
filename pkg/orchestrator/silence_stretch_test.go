package orchestrator

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// notesLLM answers every request with the same words and keeps the last message of each.
type notesLLM struct {
	mu    sync.Mutex
	lasts []string
}

func (n *notesLLM) Complete(ctx context.Context, messages []Message, tools []Tool) (string, error) {
	n.mu.Lock()
	n.lasts = append(n.lasts, messages[len(messages)-1].Content)
	n.mu.Unlock()
	return "¿Sigue ahí?", nil
}
func (n *notesLLM) Name() string { return "NotesLLM" }
func (n *notesLLM) notes() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.lasts...)
}

func silentStream(t *testing.T, cfg Config, stt STTProvider, llm LLMProvider) *ManagedStream {
	t.Helper()
	cfg.FirstSpeaker = FirstSpeakerUser
	orch := NewWithVAD(stt, llm, fixedAudioTTS{}, NewRMSVAD(0.1, 100*time.Millisecond), cfg)
	ms := orch.NewManagedStream(context.Background(), NewConversationSession("s"))
	t.Cleanup(ms.Close)
	go func() {
		for range ms.Events() {
		}
	}()
	return ms
}

// A sound the recogniser makes nothing of, after a check-in, is not the caller: the agent set to ask twice asks twice
// and the host is told, whatever the line does. The count used to start again at every start of sound.
func TestNoiseDoesNotStartTheCheckInsAgain(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 150 * time.Millisecond
	cfg.SilenceCheckIns = 2
	var told atomic.Int32
	cfg.OnSilence = func() { told.Add(1) }
	llm := &countingLLM{result: "¿Sigue ahí?"}
	ms := silentStream(t, cfg, &MockSTTProvider{transcribeResult: ""}, llm)

	noise := func() {
		ms.onVADStart(StateIdle)
		ms.mu.Lock()
		ms.utteranceSeq++
		seq := ms.utteranceSeq
		ms.inflightUtterances++
		ms.mu.Unlock()
		ms.processUtterance(make([]byte, 3200), 300*time.Millisecond, seq)
	}
	waitFor(t, "the first check-in", func() bool { return llm.calls.Load() == 1 })
	noise()
	waitFor(t, "the second check-in", func() bool { return llm.calls.Load() == 2 })
	noise()
	time.Sleep(1200 * time.Millisecond)
	if n, h := llm.calls.Load(), told.Load(); n != 2 || h != 1 {
		t.Fatalf("%d check-ins (want 2), host told %d times (want 1)", n, h)
	}
}

// Words kept from the caller do end the stretch: somebody is there, and a silence after them is a new one.
func TestCallersWordsStartANewSilence(t *testing.T) {
	ms := newTruthStream(t)
	c := *ms.orch.conf()
	c.KeepShortBargeIns = true
	ms.orch.UpdateConfig(c)
	ms.mu.Lock()
	ms.silenceNudgeSent, ms.silenceCheckIns = true, 2
	ms.mu.Unlock()
	ms.onVADStart(StateIdle)
	ms.keepShortAside("sí")
	ms.silenceStretchGoesOn() // nothing to put back
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.silenceNudgeSent || ms.silenceCheckIns != 0 {
		t.Fatalf("the stretch went on after the caller spoke: sent %v, %d check-ins", ms.silenceNudgeSent, ms.silenceCheckIns)
	}
}

// The second check-in in a row is asked for with what happened: the first went unanswered, the question was the
// agent's own, and it is to be worded differently. After a turn of the caller's the next check-in is a first one again.
func TestSecondCheckInIsToldTheFirstWentUnanswered(t *testing.T) {
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 150 * time.Millisecond
	cfg.SilenceCheckIns = 2
	llm := &notesLLM{}
	ms := silentStream(t, cfg, &MockSTTProvider{transcribeResult: "sí, aquí estoy"}, llm)
	ms.session.AddMessage("user", "Hola.")
	ms.session.AddMessage("assistant", "Hola, ¿en qué le ayudo?")

	waitFor(t, "two check-ins", func() bool { return len(llm.notes()) == 2 })
	notes := llm.notes()
	if !strings.Contains(notes[0], "check whether they are still there") || strings.Contains(notes[0], "already asked") {
		t.Fatalf("first note: %q", notes[0])
	}
	if !strings.Contains(notes[1], "already asked once") || !strings.Contains(notes[1], "do not answer it") ||
		!strings.Contains(notes[1], "worded differently") {
		t.Fatalf("second note: %q", notes[1])
	}
	if notes[0] == notes[1] {
		t.Fatal("the second check-in was asked for with the first one's note")
	}

	// The caller takes a turn; the silence after it is checked on as a first time.
	ms.session.AddMessage("user", "Sí, aquí estoy.")
	ms.runLLMAndTTS(ms.ctx, "Sí, aquí estoy.")
	ms.mu.Lock()
	unanswered := ms.checkInsUnanswered
	ms.mu.Unlock()
	if unanswered != 0 {
		t.Fatalf("%d check-ins still counted as unanswered after the caller's turn", unanswered)
	}
}

// A call that is closing is not asked whether it is still there, and its host is not told of the silence.
func TestNoCheckInOnceTheCallIsClosing(t *testing.T) {
	for _, how := range []string{"closing", "farewell"} {
		cfg := DefaultConfig()
		cfg.SilenceTimeout = 120 * time.Millisecond
		cfg.SilenceCheckIns = 2
		var told atomic.Int32
		cfg.OnSilence = func() { told.Add(1) }
		llm := &countingLLM{result: "Hasta luego."}
		ms := silentStream(t, cfg, &MockSTTProvider{}, llm)
		want := int32(0)
		if how == "closing" {
			ms.Closing()
		} else {
			<-ms.Farewell("say goodbye", 100*time.Millisecond)
			want = 1 // the goodbye itself
		}
		time.Sleep(900 * time.Millisecond)
		if n, h := llm.calls.Load(), told.Load(); n != want || h != 0 {
			t.Fatalf("%s: %d requests to the model (want %d), host told of silence %d times", how, n, want, h)
		}
	}
}

// A reply the caller heard to the end and answered is in context before their answer. When they speak again before the
// answer to that has begun, the interruption is settled against the reply they heard: it is not added a second time.
func TestSpokenTruthDoesNotRecordAReplyTwice(t *testing.T) {
	const reply = "Hola, buenas noches. Le llamo por unos tickets. ¿Tiene un momento?"
	ms := newTruthStream(t)
	ms.session.AddMessage("user", "Sí, soy yo.")
	ms.session.AddMessage("assistant", reply)
	ms.session.AddMessage("user", "Sí, sí.")
	before := len(ms.session.GetContextCopy())

	ms.applySpokenTruthToContext(1, TruncatedResponse{Full: reply, Spoken: reply, Emitted: true, HeardMs: 4000})

	ctx := ms.session.GetContextCopy()
	if len(ctx) != before {
		t.Fatalf("the reply was added again: %d messages, want %d; last = %+v", len(ctx), before, ctx[len(ctx)-1])
	}
	if last := ctx[len(ctx)-1]; last.Role != "user" {
		t.Fatalf("the conversation no longer ends on the caller's turn: %+v", last)
	}

	// Cut short, it is corrected where it stands.
	ms.applySpokenTruthToContext(1, TruncatedResponse{Full: reply, Spoken: "Hola, buenas noches…", Emitted: true})
	ctx = ms.session.GetContextCopy()
	if len(ctx) != before || ctx[len(ctx)-2].Content != "Hola, buenas noches…" {
		t.Fatalf("not corrected in place: %+v", ctx)
	}

	// A reply that never reached context (cut before it committed itself) is still added.
	ms.applySpokenTruthToContext(2, TruncatedResponse{Spoken: "Pues mire…"})
	ctx = ms.session.GetContextCopy()
	if last := ctx[len(ctx)-1]; len(ctx) != before+1 || last.Role != "assistant" || last.Content != "Pues mire…" {
		t.Fatalf("the heard part of an unrecorded reply was not added: %+v", ctx)
	}
}
