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

// A browser stopped the reply for a sound that was nothing: the part not heard is said, once.
func TestNoiseThatStoppedTheReply(t *testing.T) {
	for _, c := range []struct {
		name    string
		on      bool
		trigger string
		want    bool
	}{
		{"says the rest", true, "", true},
		{"off", false, "", false},
		{"only once", true, "resay", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream := playThroughStream(t)
			cfg := *stream.orch.conf()
			cfg.AnswerShortReplies = c.on
			stream.orch.UpdateConfig(cfg)
			stream.onVADStart(StateIdle)
			now := time.Now()
			stream.mu.Lock()
			stream.lastUtt = &committedUtterance{}
			stream.responseTrigger = c.trigger
			stream.onset.at = now.Add(-500 * time.Millisecond)
			gen := stream.payloadGen
			stream.mu.Unlock()
			stream.stopPlayThroughIfDue(now)
			stream.mu.Lock()
			stopped := stream.onset.stopped
			stream.vadSpeaking = false
			stream.mu.Unlock()
			if !stopped {
				t.Fatal("the sound did not stop the reply")
			}
			stream.resumeOrSayTheRest(context.Background())
			stream.mu.Lock()
			got := stream.payloadGen > gen
			stream.mu.Unlock()
			if got != c.want {
				t.Fatalf("said the rest = %v, want %v", got, c.want)
			}
		})
	}
}

// The first second of the opening keeps its guard; a check-in before the caller's first turn has none.
func TestCheckInIsNotTheOpening(t *testing.T) {
	stream := playThroughStream(t)
	cfg := *stream.orch.conf()
	cfg.AnswerShortReplies = true
	stream.orch.UpdateConfig(cfg)
	stream.onVADStart(StateIdle)
	stream.mu.Lock()
	defer stream.mu.Unlock()
	stream.lastUtt, stream.carry = nil, nil
	stream.onset.heardAtStart = 300 * time.Millisecond
	stream.responseTrigger = "opening"
	if !stream.overOpeningStartLocked() {
		t.Fatal("the opening lost its guard")
	}
	stream.responseTrigger = "silence_timeout"
	if stream.overOpeningStartLocked() {
		t.Fatal("a check-in is guarded as the opening")
	}
}
