package orchestrator

import "strings"

// Why a turn did or did not use a speculative reply (2026-12-02).
//
// The reply guessed during the caller's pause was the turn's on 21% of real turns (84 of 406, web and phone,
// 2026-11-19..26), and on the other 79% the turn waited ~420 ms (median) for the language model from scratch. Nothing
// said why it missed, so that wait could not be attributed: no guess started, the guess was cancelled, the caller went
// on after the guessed words, the recogniser read the words differently, or the guess was not ready in time. Every
// turn now names it on its turn latency line (spec_outcome):
//
//	used, stream, tool_round   the guess was the turn's reply (whole, streamed, or a tool round)
//	not_started                no guess was started since the previous turn (no pause long enough, or the trigger did
//	                           not fire)
//	cancelled                  a guess was started since the previous turn but was cancelled before the turn ended
//	                           (the caller kept talking, a barge-in, a new utterance)
//	caller_went_on             the guess was on the first words and the caller said more after them
//	words_differ               the confirmed transcript has other words than the guessed one
//	too_late                   the guess was on these words but not ready within SPECULATIVE_AWAIT_MS (350)
//	failed                     the guess ended without a transcript or a reply
//	empty_reply                the guess was on these words but its reply was empty
//	not_speech                 the guess was discarded as not speech (a written tool call, leaked reasoning)
//	director_changed           the flow director moved the call, so the guess answered from the wrong step
//	stale_knowledge            the guess used an earlier question's knowledge-base passage
//	off                        speculation is off for this call

// noteSpecOutcome records this turn's outcome; decided marks the speculator's runs so far as seen, so the next turn's
// "cancelled" counts only runs started after this decision.
func (ms *ManagedStream) noteSpecOutcome(outcome string, decided bool) {
	runs := -1
	if decided && ms.speculator != nil {
		_, _, runs = ms.speculator.Peek() // the executor's lock is never taken under ms.mu here
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.specOutcome == "" || outcome == "not_speech" || outcome == "used" {
		ms.specOutcome = outcome
	}
	if runs >= 0 {
		ms.specRunsSeen = runs
	}
}

// specMissOutcome names a miss from what the speculator held when the turn was decided (state, and whether any run
// started since the previous turn), whether the bounded wait ran out, the transcript the guess was on, and the turn's
// confirmed transcript.
func specMissOutcome(state SpeculativeState, startedSinceLastTurn, timedOut bool, guessedOn, final string) string {
	switch {
	case state == SpecIdle && startedSinceLastTurn:
		return "cancelled"
	case state == SpecIdle:
		return "not_started"
	}
	if guessedOn != "" && !sameUtterance(guessedOn, final) {
		g, f := normalizeUtterance(guessedOn), normalizeUtterance(final)
		if g != "" && strings.HasPrefix(f, g+" ") {
			return "caller_went_on"
		}
		return "words_differ"
	}
	switch {
	case timedOut:
		return "too_late"
	case guessedOn == "":
		return "failed"
	default:
		return "empty_reply"
	}
}
