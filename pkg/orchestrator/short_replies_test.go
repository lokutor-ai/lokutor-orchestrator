package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"
)

// shortReplyCall: the agent's reply is being heard, trigger says what started it, and the caller says words over it.
func shortReplyCall(t *testing.T, on bool, trigger string, earlierTurn bool, words string, left time.Duration) *ManagedStream {
	t.Helper()
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 0
	cfg.SpeculativeLLM = false
	cfg.FirstSpeaker = FirstSpeakerUser
	cfg.SampleRate = 16000
	cfg.MinWordsToInterrupt = 2
	cfg.KeepShortBargeIns, cfg.AnswerShortReplies = true, on
	orch := NewWithAllLayers(&MockSTTProvider{transcribeResult: words}, &sequencedLLM{responses: []string{"Perfecto, le cuento."}},
		&recordingTTS{}, nil, cfg, &NoOpLogger{})
	ms := orch.NewManagedStream(context.Background(), NewConversationSession("short"))
	t.Cleanup(ms.Close)
	go func() {
		for range ms.Events() {
		}
	}()
	if earlierTurn {
		ms.session.AddMessage("user", "Sí, dígame.")
	}
	ms.session.AddMessage("assistant", "¿Hablo con el restaurante?")
	now := time.Now()
	ms.mu.Lock()
	ms.payloadGen++
	ms.responseTrigger = trigger
	ms.lastResponseText = "¿Hablo con el restaurante?"
	ms.playout.schedule(ms.payloadGen, 1, "¿Hablo con el restaurante?", now, left)
	ms.pendingBargeIn, ms.pendingBargeGen = true, ms.payloadGen
	ms.utteranceSeq++
	seq := ms.utteranceSeq
	ms.state = StateProcessing
	ms.inflightUtterances++
	ms.mu.Unlock()
	go ms.processUtterance(make([]byte, 9600), 300*time.Millisecond, seq)
	return ms
}

func answered(ms *ManagedStream) (user string, replied bool) {
	for _, m := range ms.session.GetContextCopy() {
		if m.Role == "user" {
			user = m.Content
		}
		replied = replied || strings.Contains(m.Content, "le cuento")
	}
	return
}

func TestShortReplies(t *testing.T) {
	const long = 4 * time.Second
	for _, c := range []struct {
		name    string
		on      bool
		trigger string
		earlier bool
		left    time.Duration
		want    bool
	}{
		{"over a check-in", true, "silence_timeout", true, long, true},
		{"over a check-in, off", false, "silence_timeout", true, long, false},
		{"over the opening", true, "opening", false, 1200 * time.Millisecond, true},
		{"over the opening, off", false, "opening", false, 1200 * time.Millisecond, false},
		{"at the end of a reply", true, "", true, 600 * time.Millisecond, true},
		{"early in a long reply: a listener's yes", true, "", true, long, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ms := shortReplyCall(t, c.on, c.trigger, c.earlier, "Dime", c.left)
			time.Sleep(3 * time.Second)
			user, replied := answered(ms)
			if replied != c.want || (user == "Dime") != c.want {
				t.Fatalf("answered = %v (last caller turn %q), want %v", replied, user, c.want)
			}
		})
	}
}

// Speech after the short word takes the turn, once, with the word in front of it.
func TestShortReplyGivesWayToTheNextTurn(t *testing.T) {
	ms := shortReplyCall(t, true, "opening", false, "Dime", 300*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	ms.mu.Lock()
	ms.vadSpeaking = true
	ms.mu.Unlock()
	time.Sleep(1500 * time.Millisecond)
	if _, replied := answered(ms); replied {
		t.Fatal("answered over a caller who was talking")
	}
	if got := ms.withShortAsides("quién llama"); !strings.Contains(got, "«Dime»") {
		t.Fatalf("the word was lost: %q", got)
	}
	ms.mu.Lock()
	ms.vadSpeaking = false
	ms.mu.Unlock()
	time.Sleep(1200 * time.Millisecond)
	if _, replied := answered(ms); replied {
		t.Fatal("answered words another turn had taken")
	}
}
