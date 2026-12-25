package orchestrator

import (
	"testing"
	"time"
)

// A tentative barge-in that turns out to be nothing resumes the reply under a held background voice.
func TestRejectedBargeInResumesUnderAHeldVoice(t *testing.T) {
	ms := &ManagedStream{pendingBargeIn: true, vadSpeaking: true, speechHeld: true, ttsCancel: func() {}}
	ms.resolvePendingBargeIn()
	if ms.state != StateSpeaking || ms.pendingBargeIn {
		t.Fatalf("state %v pending %v, want the reply resumed", ms.state, ms.pendingBargeIn)
	}
}

// The dead-air sound covers a late reply also while a background voice is held.
func TestDeadAirGuardSoundsUnderAHeldVoice(t *testing.T) {
	ms := deadAirStream(t, 30)
	ms.mu.Lock()
	ms.vadSpeaking, ms.speechHeld = true, true
	ms.mu.Unlock()
	ms.armDeadAirGuard(4)
	if len(bcAudio(ms, 150*time.Millisecond)) == 0 {
		t.Fatal("no sound: the held voice was taken for the caller talking")
	}
}
