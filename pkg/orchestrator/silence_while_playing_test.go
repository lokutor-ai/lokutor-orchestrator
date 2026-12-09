package orchestrator

import (
	"context"
	"testing"
	"time"
)

// A reply is synthesised faster than it plays, so the stream is Idle while the caller still hears it. A sound of
// theirs over it that takes no turn (a "sí?", a cough) reset the silence clock to that instant, and the check-in
// ("are you still there?") was spoken a silence timeout later: over the agent's own sentence, or straight after its
// question. Seen on phone calls of 2026-12-04 with a 4 s timeout: check-ins 16.6 s and 22.6 s into a reply that played
// until 27 s. The check-in waits for the end of what the caller hears, and the silence is measured from there.
func TestSilenceCheckInWaitsForTheReplyToBeHeard(t *testing.T) {
	stt := &MockSTTProvider{transcribeResult: "hello"}
	llm := &countingLLM{result: "still there?"}
	tts := &MockTTSProvider{synthesizeResult: []byte{1, 2, 3}}
	vad := NewRMSVAD(0.1, 100*time.Millisecond)

	cfg := DefaultConfig()
	cfg.SilenceTimeout = 200 * time.Millisecond
	cfg.FirstSpeaker = FirstSpeakerUser
	orch := NewWithVAD(stt, llm, tts, vad, cfg)
	stream := orch.NewManagedStream(context.Background(), NewConversationSession("test"))
	defer stream.Close()

	// The agent's reply was handed to the transport and plays for another 1.5 s; synthesis is over (Idle).
	const playing = 1500 * time.Millisecond
	stream.mu.Lock()
	now := time.Now()
	stream.playout.schedule(stream.payloadGen, 1, "¿Me puede ayudar usted o tengo que hablar con otra persona?", now, playing)
	heardAt := stream.playout.end
	stream.state = StateIdle
	// The caller made a sound over it that took no turn: the clock restarts from now, as updateActivity does.
	stream.lastActivityAt = now
	stream.mu.Unlock()

	for time.Now().Before(heardAt) {
		if got := llm.calls.Load(); got != 0 {
			t.Fatalf("check-in spoken %v before the caller had heard the reply (%d LLM calls)", time.Until(heardAt).Round(time.Millisecond), got)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Heard: the silence starts now, so the check-in comes a timeout later, not at once.
	if got := llm.calls.Load(); got != 0 {
		t.Fatalf("check-in spoken the moment the reply ended, with no silence after it (%d LLM calls)", got)
	}
	deadline := heardAt.Add(cfg.SilenceTimeout + 2*time.Second)
	for time.Now().Before(deadline) && llm.calls.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if got := llm.calls.Load(); got != 1 {
		t.Fatalf("expected one check-in once the reply was heard and the timeout had passed, got %d", got)
	}
}
