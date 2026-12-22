package orchestrator

import (
	"fmt"
	"strings"
)

// Short asides (2026-12-02, Config.KeepShortBargeIns).
//
// A caller's "sí", "vale" or "ajá" over the agent is not an interruption: below MinWordsToInterrupt the agent carries
// on (the barge-in gate). Until now those words were then dropped: the next reply did not know the caller had said
// yes while it was asking. With the switch on they are kept and put before the caller's next turn, in brackets, as
// what they also said while the agent spoke. The words are the recogniser's; nothing here judges what they mean. At
// most maxShortAsides are kept (the latest); they are cleared once used. Words that are the agent's own reply coming
// back (isLikelyEcho against what it is saying) are never kept.

const maxShortAsides = 3

// keepShortAside keeps words that were said over the agent and did not interrupt it.
func (ms *ManagedStream) keepShortAside(words string) {
	words = strings.TrimSpace(words)
	if words == "" || ms.orch == nil || !ms.orch.conf().KeepShortBargeIns {
		return
	}
	ms.mu.Lock()
	if isLikelyEcho(words, ms.lastResponseText) { // the agent's own words coming back, not the caller's
		ms.silenceStretchGoesOnLocked()
		ms.mu.Unlock()
		return
	}
	ms.silenceBefore = nil // the caller spoke: a silence after this is a new one
	ms.shortAsides = append(ms.shortAsides, words)
	if n := len(ms.shortAsides); n > maxShortAsides {
		ms.shortAsides = ms.shortAsides[n-maxShortAsides:]
	}
	n := len(ms.shortAsides)
	ms.mu.Unlock()
	ms.logger.Info("Short words over the agent kept for the next turn", "words", ContentForLog(words), "waiting", n)
}

// withShortAsides is the caller's turn as it enters the conversation: with the words kept since the last one, if any,
// before it.
func (ms *ManagedStream) withShortAsides(transcript string) string {
	ms.mu.Lock()
	asides := ms.shortAsides
	ms.shortAsides = nil
	ms.mu.Unlock()
	if len(asides) == 0 {
		return transcript
	}
	quoted := make([]string, len(asides))
	for i, a := range asides {
		quoted[i] = "«" + a + "»"
	}
	return fmt.Sprintf("[While you were speaking they also said %s.] %s", strings.Join(quoted, ", "), transcript)
}
