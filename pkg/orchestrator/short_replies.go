package orchestrator

import (
	"context"
	"strings"
	"time"
)

// Short replies (2026-12-21, Config.AnswerShortReplies).
//
// A word or two over the agent does not interrupt it (the barge-in gate) and waits for the caller's next turn
// (short_asides.go). When the caller had in fact answered, there is no next turn: they wait for the agent, the agent
// waits for them, and the silence clock runs. Phone calls of 2026-12-21: one word over "are you still there?" was set
// aside, the agent asked again and hung up on a caller who had replied; one word over the greeting left the line silent
// until the caller hung up.
//
// With the switch on:
//   - over a silence check-in, one word is enough to take the floor: the check-in asked for exactly that;
//   - over the call's opening, or in the last shortReplyTail of any reply, the words are answered as the caller's turn
//     once the agent has been heard to the end and nobody has spoken for shortReplyQuiet.
//
//   - over a reply that a sound stopped and that turned out to be nothing (a browser discards its queue after 400 ms of
//     speech), the rest of the reply is said, once: 57 replies in the 14 days to 2026-12-21 ended there, and the line
//     stayed silent until the check-in.
//
// Words said earlier in a longer reply stay what they were, a listener's "sí", and wait for the next turn.

const (
	shortReplyTail  = time.Second
	shortReplyQuiet = 700 * time.Millisecond
)

func (ms *ManagedStream) answersShortReplies() bool {
	return ms.orch != nil && ms.orch.conf().AnswerShortReplies
}

// overCheckIn reports whether the reply being spoken over is a silence check-in.
func (ms *ManagedStream) overCheckIn() bool {
	if !ms.answersShortReplies() {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.checkInGen > 0 && ms.checkInGen == ms.payloadGen
}

// answerShortReplyLater answers the words just kept (keepShortAside) if they came where a reply comes.
func (ms *ManagedStream) answerShortReplyLater() {
	if !ms.answersShortReplies() {
		return
	}
	opening := true
	for _, m := range ms.session.GetContextCopy() {
		if m.Role == "user" {
			opening = false
			break
		}
	}
	ms.mu.Lock()
	gen := ms.payloadGen
	left := time.Duration(0)
	if ms.playout.gen == gen {
		left = time.Until(ms.playout.end)
	}
	// Still being synthesised: there is more to come than the timeline shows.
	tail := left < shortReplyTail && ms.ttsCancel == nil
	kept := len(ms.shortAsides) > 0
	ms.mu.Unlock()
	if kept && (opening || tail) {
		go ms.answerShortReply(gen, opening)
	}
}

// answerShortReply waits until reply gen has been heard and the line is quiet, then answers the kept words. It gives up
// when anything else took the turn: a new reply (gen), or a caller's turn that carried the words with it.
func (ms *ManagedStream) answerShortReply(gen int, opening bool) {
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	quietSince := time.Now()
	for {
		select {
		case <-ms.ctx.Done():
			return
		case <-tick.C:
		}
		now := time.Now()
		ms.mu.Lock()
		if ms.payloadGen != gen || len(ms.shortAsides) == 0 {
			ms.mu.Unlock()
			return
		}
		busy := ms.callerSpeakingLocked() || ms.inflightUtterances > 0 || ms.pendingBargeIn || ms.held.Load() ||
			ms.state == StateSpeaking || ms.state == StateProcessing || (ms.playout.gen == gen && ms.playout.end.After(now))
		if busy {
			quietSince = now
		}
		if now.Sub(quietSince) < shortReplyQuiet {
			ms.mu.Unlock()
			continue
		}
		words := strings.Join(ms.shortAsides, " ")
		ms.shortAsides = nil
		ms.utteranceSeq++
		seq := ms.utteranceSeq
		ms.state = StateProcessing
		ms.sttEndTime = now
		ms.mu.Unlock()

		ms.logger.Info("Short reply over the agent answered: nothing else was said after it",
			"words", ContentForLog(words), "opening", opening, "seq", seq)
		ms.emit(TranscriptFinal, words)
		ms.session.AddMessage("user", words)
		ms.beginAnswer(ms.ctx, seq, words)
		ms.directed(ms.ctx, words)
		ms.runLLMAndTTS(ms.ctx, words)
		return
	}
}

// resumeOrSayTheRest settles a tentative barge-in that was noise: the reply goes on, or, when the transport was already
// told to stop and nothing is left to resume, the part the caller did not hear is said again (resayLostReply). Once: a
// room that cuts that too is not talked over a third time.
func (ms *ManagedStream) resumeOrSayTheRest(ctx context.Context) {
	now := time.Now()
	ms.mu.Lock()
	gen, lost := ms.payloadGen, ""
	if ms.answersShortReplies() && ms.pendingBargeIn && ms.pendingBargeGen == gen && !ms.callerSpeakingLocked() &&
		(gen == 0 || ms.echoLoop.resayGen != gen) && !ms.replyWillResumeLocked(now) {
		lost = ms.lostReplyLocked(gen, now)
	}
	ms.mu.Unlock()
	ms.resolvePendingBargeInFor(true)
	if lost != "" {
		ms.logger.Info("Noise stopped the reply: saying the rest", "gen", gen, "lost_len", len(lost))
		ms.resayLostReply(ctx, gen, lost)
	}
}
