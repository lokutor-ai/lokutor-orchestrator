package orchestrator

// A silence stretch is the time since the caller's last words in which the agent checks in on them
// (monitorInactivity): at most Config.SilenceCheckIns times, then the host is told (Config.OnSilence).
//
// The stretch used to end at every start of sound the VAD reported, whatever the sound turned out to
// be. A cough, a door or the line's own noise after "are you still there?" began a new stretch: the
// count went back to zero, so the agent asked again, as many times as the line made a sound, and an
// agent set to hang up after two unanswered check-ins never did. Now the start of a sound only
// suspends the stretch: when the recogniser makes nothing of it (noise, an empty transcript, a
// recogniser filler) or the words are the agent's own coming back, the stretch goes on where it was.
// Words kept from the caller, and a caller's turn, end it as before.
//
// A call that is closing (Closing, Farewell) has no stretches at all: on 2026-12-03 and 2026-12-21 an
// agent whose owner set a 4-second check-in and a 4-second wait for the other person's goodbye said
// goodbye and then asked whether they were still there, into the line it was about to close.

// silenceStretch is the check-in state of a stretch (the three fields of ManagedStream it copies).
type silenceStretch struct {
	nudgeSent bool
	checkIns  int
	ended     bool
}

// silenceStretchPausedLocked is the start of a sound (ms.mu held): the stretch is set aside until the
// sound is known to be the caller or not. A second sound before the first is settled keeps the first
// copy, which is the stretch itself.
func (ms *ManagedStream) silenceStretchPausedLocked() {
	if ms.silenceBefore == nil && (ms.silenceNudgeSent || ms.silenceCheckIns > 0 || ms.silenceEnded) {
		ms.silenceBefore = &silenceStretch{ms.silenceNudgeSent, ms.silenceCheckIns, ms.silenceEnded}
	}
	ms.silenceNudgeSent = false
	ms.silenceCheckIns, ms.silenceEnded = 0, false
}

// silenceStretchGoesOn puts the stretch back: the sound was not the caller speaking.
func (ms *ManagedStream) silenceStretchGoesOn() {
	ms.mu.Lock()
	ms.silenceStretchGoesOnLocked()
	ms.mu.Unlock()
}

func (ms *ManagedStream) silenceStretchGoesOnLocked() {
	b := ms.silenceBefore
	if b == nil {
		return
	}
	ms.silenceBefore = nil
	// A check-in made since the sound began counts on top of the ones before it.
	ms.silenceCheckIns += b.checkIns
	ms.silenceNudgeSent = ms.silenceNudgeSent || b.nudgeSent
	ms.silenceEnded = ms.silenceEnded || b.ended
}

// Closing tells the stream that the host is ending the call: the agent's goodbye is being said, or has
// been, and the line stays open only for the other person's. From here the agent no longer checks in
// on a silent caller and the host is not told of the silence (Config.OnSilence). It still answers
// whoever speaks. Farewell sets it itself; a host that ends the call on a tool of its own calls this
// when the tool is called.
func (ms *ManagedStream) Closing() {
	if ms == nil {
		return
	}
	ms.mu.Lock()
	was := ms.callClosing
	ms.callClosing = true
	ms.mu.Unlock()
	if !was {
		ms.logger.Info("Call closing: no more silence check-ins")
	}
}

// Reopened takes Closing back: after the goodbye the other person said something that was not one, the agent answered
// and did not end the call again, so the call goes on (the host's decision; it has dropped its own hang-up). The agent
// checks in on a silent caller again and the host hears of silence as before.
func (ms *ManagedStream) Reopened() {
	if ms == nil {
		return
	}
	ms.mu.Lock()
	was := ms.callClosing
	ms.callClosing = false
	ms.mu.Unlock()
	if was {
		ms.logger.Info("Call no longer closing: silence check-ins again")
	}
}

func (ms *ManagedStream) closing() bool {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.callClosing
}
