package orchestrator

import (
	"context"
	"testing"
	"time"
)

func deadAirStream(t *testing.T, ms int) *ManagedStream {
	t.Helper()
	s, _ := bcStream(t, &bcPickLLM{})
	cfg := s.orch.GetConfig()
	cfg.DeadAirGuardMs = ms
	s.orch.UpdateConfig(cfg)
	s.mu.Lock()
	s.state = StateProcessing
	s.utteranceSeq = 4
	s.mu.Unlock()
	return s
}

func TestDeadAirGuardSoundsWhenTheReplyIsLate(t *testing.T) {
	ms := deadAirStream(t, 40)
	before := len(ms.session.GetContextCopy())
	ms.armDeadAirGuard(4)
	a := bcAudio(ms, 150*time.Millisecond)
	if len(a) == 0 {
		t.Fatal("no sound with the reply 40 ms late")
	}
	// No pick: "ah" (ack); the test bank has none, so its neutral clip (300 ms).
	if len(a) != 2*16*300 {
		t.Fatalf("%d bytes, want one 300 ms clip", len(a))
	}
	if got := len(ms.session.GetContextCopy()); got != before {
		t.Fatal("the conversation changed")
	}
	ms.mu.Lock()
	end := ms.backchannelEnd
	ms.mu.Unlock()
	if !end.After(time.Now()) {
		t.Fatal("the reply is not scheduled after the sound")
	}
}

func TestDeadAirGuardQuietWhenTheReplyIsOut(t *testing.T) {
	ms := deadAirStream(t, 40)
	ms.armDeadAirGuard(4)
	ms.mu.Lock()
	ms.ttsFirstChunkTime = time.Now() // the reply's first audio went out after the commit
	ms.mu.Unlock()
	if len(bcAudio(ms, 120*time.Millisecond)) != 0 {
		t.Fatal("a sound after the reply had started")
	}
	// A newer utterance, or the caller talking: nothing.
	ms2 := deadAirStream(t, 30)
	ms2.armDeadAirGuard(3)
	if len(bcAudio(ms2, 100*time.Millisecond)) != 0 {
		t.Fatal("a sound for an utterance that is not the newest")
	}
	ms3 := deadAirStream(t, 30)
	ms3.mu.Lock()
	ms3.vadSpeaking = true
	ms3.mu.Unlock()
	ms3.armDeadAirGuard(4)
	if len(bcAudio(ms3, 100*time.Millisecond)) != 0 {
		t.Fatal("a sound over the caller")
	}
	// Off.
	ms4 := deadAirStream(t, 0)
	ms4.armDeadAirGuard(4)
	if len(bcAudio(ms4, 80*time.Millisecond)) != 0 {
		t.Fatal("a sound with the guard off")
	}
}

func TestDeadAirGuardUsesAnAnsweringPick(t *testing.T) {
	ms := deadAirStream(t, 30)
	ms.bc.mu.Lock()
	ms.bc.pick = BackchannelSympathy
	ms.bc.mu.Unlock()
	ms.armDeadAirGuard(4)
	if a := bcAudio(ms, 150*time.Millisecond); len(a) != 2*16*400 {
		t.Fatalf("%d bytes, want the 400 ms sympathy clip", len(a))
	}
	// A listener sound just played: not another one.
	ms2 := deadAirStream(t, 30)
	ms2.bc.mu.Lock()
	ms2.bc.lastAt = time.Now()
	ms2.bc.mu.Unlock()
	ms2.armDeadAirGuard(4)
	if len(bcAudio(ms2, 100*time.Millisecond)) != 0 {
		t.Fatal("two sounds back to back")
	}
}

type slowRAG struct{ d time.Duration }

func (r slowRAG) Retrieve(ctx context.Context, q string) (string, error) {
	select {
	case <-time.After(r.d):
	case <-ctx.Done():
	}
	return "", nil
}

// The guard's clock starts at the commit, not after an inline knowledge lookup: with a 300 ms lookup and a 40 ms guard
// the sound is out well before the lookup returns (it used to come 340 ms after the commit, logged as 40).
func TestDeadAirGuardTimesFromTheCommitNotAfterTheLookup(t *testing.T) {
	ms := deadAirStream(t, 40)
	ms.orch.SetRAGProvider(slowRAG{300 * time.Millisecond})
	done := make(chan struct{})
	go func() { ms.beginAnswer(context.Background(), 4, "cuánto cuesta el envío"); close(done) }()
	if a := bcAudio(ms, 200*time.Millisecond); len(a) == 0 {
		t.Fatal("no sound 200 ms after the commit while the lookup was still running")
	}
	<-done
}

// Listener sounds are marked as such, so a host that holds the agent's audio while the caller speaks (the phone pacer)
// can tell them from a reply (2026-12-02).
func TestListenerSoundsAreMarked(t *testing.T) {
	ms := deadAirStream(t, 40)
	ms.armDeadAirGuard(4)
	deadline := time.After(150 * time.Millisecond)
	n := 0
	for {
		select {
		case e := <-ms.Events():
			if e.Type == AudioChunk {
				n++
				if !e.Listener {
					t.Fatal("a listener sound's chunk is not marked Listener")
				}
			}
		case <-deadline:
			if n == 0 {
				t.Fatal("no sound")
			}
			return
		}
	}
}
