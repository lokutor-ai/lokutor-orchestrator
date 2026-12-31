package orchestrator

import (
	"fmt"
	"time"
)

// A caller who asks for a moment ("wait, I'm looking for the number") gets one. The silence check-in used to come after
// Config.SilenceTimeout whatever had just been said: on 2026-12-31 a caller asked an agent set to 8 seconds to wait, was
// told "take your time", and heard "are you still there?" seconds later. The host calls GiveTime when the caller asks (a
// tool the agent's model calls), and until the agent answers the caller again the check-ins are that far apart, and the
// check-in knows what it is interrupting.

// GiveTime makes the silence check-in wait d, counted from now and between check-ins, and reports whether the caller was
// already being waited for. It lasts until the agent answers a later turn of the caller's: neither the words said with it
// nor a check-in of its own ends it, since the caller is still busy.
func (ms *ManagedStream) GiveTime(d time.Duration) (already bool) {
	if ms == nil || d <= 0 {
		return false
	}
	ms.mu.Lock()
	already = ms.givenTime > 0
	ms.givenTime, ms.givenTimeNow = d, true
	ms.updateActivity()
	ms.mu.Unlock()
	ms.logger.Info("The caller asked for time", "wait_ms", d.Milliseconds(), "already", already)
	return already
}

// givingTime reports whether the caller is being waited for.
func (ms *ManagedStream) givingTime() bool {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.givenTime > 0
}

// endGivenTimeOnSpeech ends it once the agent speaks in a turn after the one that asked, unless it is checking in.
func (ms *ManagedStream) endGivenTimeOnSpeech(gen int) {
	ms.mu.Lock()
	ended := ms.givenTime > 0 && !ms.givenTimeNow && gen != ms.checkInGen
	if ended {
		ms.givenTime = 0
	}
	ms.mu.Unlock()
	if ended {
		ms.logger.Info("The time the caller asked for is over: the conversation goes on")
	}
}

// silenceWaitLocked is how long the caller may be silent before a check-in (ms.mu held).
func (ms *ManagedStream) silenceWaitLocked(timeout time.Duration) time.Duration {
	if ms.listening != nil && ms.listening.Silence > 0 {
		timeout = ms.listening.Silence
	}
	return max(timeout, ms.givenTime)
}

// givenTimeCheckInInstruction is the check-in's note while the caller has the time they asked for.
func givenTimeCheckInInstruction(wait time.Duration, asked int) string {
	again := ""
	if asked > 0 {
		again = " You have already checked in since then, so word it differently."
	}
	return fmt.Sprintf("[Note from the system, not words the caller said: the caller asked you for a moment and has been "+
		"silent for %d seconds. They are probably still busy with it. In one short, unhurried sentence, check in as a "+
		"person would who has been waiting on the line, and leave them room to go on. Do not ask your question again, do "+
		"not repeat what you said before, and do not offer to end the call.%s]", int(wait.Round(time.Second)/time.Second), again)
}

// AddSilentTools adds to the tools SetSilentTools named.
func (o *Orchestrator) AddSilentTools(names ...string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.silentTools == nil {
		o.silentTools = map[string]bool{}
	}
	for _, n := range names {
		o.silentTools[n] = true
	}
}
