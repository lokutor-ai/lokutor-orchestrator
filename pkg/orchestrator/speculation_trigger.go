package orchestrator

import (
	"context"
	"math"
	"os"
	"strconv"
	"time"
)

// speculation_trigger.go wires SpeculativeExecutor (speculator.go) into the
// audio hot path: a fast (~100ms) in-utterance pause trigger that starts
// speculative STT+LLM generation well before the real VAD's hangover
// (~448ms, see pkg/vad/silero.go) would ever confirm end-of-turn, plus the
// shortcut in processUtterance that uses the result if the guess turns out
// to have been right. The hangover is still the only thing that commits to
// anything — this only ever gets a head start on work that would have
// happened anyway.

// pauseSpecDelay is how long a chunk-level quiet stretch must last,
// independent of and much shorter than the real VAD's hangover, before
// this stream's own pause tracker treats it as "maybe the user is done" —
// worth a speculative guess even though nothing will actually be
// confirmed or played for a few hundred more ms.
const pauseSpecDelay = 100 * time.Millisecond

// minSpecAudioMs is the least audio worth bothering to speculate on — a
// pause after only a syllable or two isn't worth an LLM call.
const minSpecAudioMs = 300

// quickChunkRMS is a fast, throwaway RMS read on raw int16 PCM, used only
// to guess whether a chunk had real energy — not the real VAD (which
// smooths through brief gaps by design via its hangover). A wrong read
// here only ever costs wasted speculative compute; it never affects what
// gets played, cut, or confirmed.
func quickChunkRMS(chunk []byte) float64 {
	n := len(chunk) / 2
	if n == 0 {
		return 0
	}
	var sumSq float64
	for i := 0; i < n; i++ {
		s := int16(chunk[i*2]) | int16(chunk[i*2+1])<<8
		v := float64(s) / 32768.0
		sumSq += v * v
	}
	return math.Sqrt(sumSq / float64(n))
}

// updatePauseSpeculationTrigger is called on every incoming chunk
// (regardless of what the hangover-smoothed VAD currently reports) to
// track raw energy and fire the fast speculative trigger on a short
// in-utterance pause.
func (ms *ManagedStream) updatePauseSpeculationTrigger(chunk []byte) {
	if ms.speculator == nil || ms.orch == nil || !ms.orch.conf().SpeculativeLLM {
		return
	}
	// Off while the hangover seed is on: see the continuous trigger in managed_stream.go.
	if ms.hangoverSeedActive() || ms.listeningTo() != nil {
		return
	}

	threshold := ms.orch.conf().BargeInVADThreshold
	if threshold <= 0 {
		threshold = 0.01
	}

	if quickChunkRMS(chunk) > threshold {
		ms.lastRawEnergyAt = time.Now()
		ms.specTriggeredForRun = false
		return
	}

	// Quiet chunk. Only a candidate trigger if we're actually mid-utterance.
	if ms.userSpeakingSince.IsZero() || ms.state != StateListening {
		return
	}
	if ms.specTriggeredForRun || ms.lastRawEnergyAt.IsZero() {
		return
	}
	if time.Since(ms.lastRawEnergyAt) < pauseSpecDelay {
		return
	}
	minBytes := minSpecAudioMs * ms.inputSampleRate * 2 / 1000
	if len(ms.speechAudioBuf) < minBytes {
		return
	}
	if !ms.speculator.ShouldSpeculateOnPause(ms.lastSpecAt) {
		return
	}

	ms.specTriggeredForRun = true
	ms.startSpeculation()
}

// startSpeculation launches a speculative STT+LLM run against a snapshot
// of the audio and conversation history accumulated so far. Never mutates
// ms.session — only the real, confirmed path (processUtterance) does that.
func (ms *ManagedStream) startSpeculation() {
	ms.lastSpecAt = time.Now()
	audioCopy := make([]byte, len(ms.speechAudioBuf))
	copy(audioCopy, ms.speechAudioBuf)
	history := ms.session.GetContextCopy()
	tools := ms.session.GetTools()
	ms.speculator.Start(ms.ctx, ms.orch, audioCopy, ms.session.GetCurrentLanguage(), history, tools)
}

// trySpeculativeResponse checks whether a speculative run already produced
// (or is about to produce) a response matching the just-confirmed
// transcript, and if so, speaks it directly — skipping the LLM call
// ms.runLLMAndTTS would otherwise make. Returns false on any miss
// (mismatch, failure, or timeout waiting for an in-flight run), having
// done nothing observable; the caller's only job on false is to fall
// through to the normal ms.runLLMAndTTS exactly as if this were never
// attempted. Either way, the speculator is left Idle and ready for the
// next utterance.
func (ms *ManagedStream) trySpeculativeResponse(ctx context.Context, transcript string) bool {
	// See ckEnterSpecMs's field comment: this is the one remaining unmeasured stretch in a chain of
	// checkpoints added to chase a 13-17 second ck_pre_llm_ms with everything else reading zero.
	// Ordinary function-call overhead reads near-zero; if this doesn't, the stall is the goroutine
	// not being scheduled, not anything this function's own body is doing.
	ms.mu.Lock()
	if !ms.sttEndTime.IsZero() {
		ms.ckEnterSpecMs = time.Since(ms.sttEndTime).Milliseconds()
	}
	ms.mu.Unlock()

	if ms.speculator == nil || ms.orch == nil || !ms.orch.conf().SpeculativeLLM {
		ms.noteSpecOutcome("off", false)
		return false
	}
	// What the speculator held when the turn was decided, for spec_outcome (speculation_outcome.go).
	specState, _, specRuns := ms.speculator.Peek()
	ms.mu.Lock()
	startedSinceLastTurn := specRuns > ms.specRunsSeen
	ms.mu.Unlock()
	// A knowledge-base agent's guess may answer only from this turn's passage: the one its seed retrieved for these
	// words (seedKnowledgeRequest). Any other guess was asked with an earlier question's passage.
	ms.mu.Lock()
	staleKnowledge := ms.orch.rag != nil && !ms.knowledgeFromSeed
	ms.mu.Unlock()
	if staleKnowledge {
		ms.noteSpecOutcome("stale_knowledge", true)
		if ms.speculator.State() != SpecIdle {
			ms.logger.Info("Speculative reply not used: its knowledge-base passage is not this turn's")
		}
		ms.speculator.Cancel()
		ms.prerender.discard()
		return false
	}

	// A run guessing on these words that streams is taken over now, without waiting for it to finish: the turn reads
	// its stream as its first round (spec_stream.go), speaking what has arrived at once. Until 2026-10-16 the turn
	// waited here for the whole reply (234 ms median) and, past 350 ms, asked again from scratch (19% of turns).
	if round, ok := ms.speculator.TakeStream(transcript); ok {
		ms.noteSpecOutcome("stream", true)
		ms.prerender.discard()
		ms.mu.Lock()
		ms.specStreamRound = round
		ms.specAwaitMs = 0
		ms.mu.Unlock()
		ms.logger.Info("Speculative stream taken over", "transcript_chars", len(transcript))
		return false
	}

	// Bounded wait for an in-flight run. The bound has to be smaller than the
	// thing it is an optimisation of, and at 4 seconds it was ten times larger.
	//
	// Measured on a live turn: e2e 1988ms, of which gate_spec_await_ms was
	// 1437 — the single largest term by far, and none of it work. The
	// speculation had not finished, so the turn sat waiting for a shortcut
	// while the ordinary path would have answered in about 400ms. A good turn
	// on the same pod: 610ms end to end.
	//
	// So the cap is now roughly what the real path costs. Past that point
	// waiting cannot win: even if the speculative answer lands the moment
	// after, we have already spent more than running it ourselves would have.
	// Missing is cheap — the caller falls through to runLLMAndTTS and pays the
	// normal price — so the only expensive outcome is waiting too long for a
	// hit, which is exactly what this prevents.
	awaitCtx, cancel := context.WithTimeout(ctx, speculativeAwaitBudget())
	awaitStart := time.Now()
	response, calls, ok := ms.speculator.AwaitRound(awaitCtx, transcript)
	timedOut := awaitCtx.Err() == context.DeadlineExceeded
	cancel()
	_, guessedOn, _ := ms.speculator.Peek() // before Cancel clears it
	if !ok {
		ms.noteSpecOutcome(specMissOutcome(specState, startedSinceLastTurn, timedOut, guessedOn, transcript), true)
	}
	// On a hit the turn's tokens are the run's: without this the turn-latency line reported the
	// previous turn's sink, since runLLMAndTTS (which installs a fresh one) never runs.
	specTokens := ms.speculator.ResultTokens()
	specRun := ms.speculator.ResultRunID()
	ms.mu.Lock()
	ms.specAwaitMs = time.Since(awaitStart).Milliseconds()
	ms.mu.Unlock()
	// Always clean up: Await leaves the executor in SpecReady/SpecRunning,
	// and ShouldSpeculate/ShouldSpeculateOnPause both require SpecIdle to
	// start a new run — without this, one used-or-missed speculation would
	// permanently block every later attempt for the rest of the call.
	tailStart := time.Now()
	ms.speculator.Cancel()

	if ok {
		// The guess came from a whole, non-streamed reply, which the provider does not cut: only the
		// messages glued after it show there, and they go (ReplyTurn).
		if kept, cut := OneTurn(ctx, response); cut != nil {
			ms.logger.Info("Reply cut: the model went on past its turn", "gen", "speculative",
				"reason", cut.Reason(), "kept", ContentForLog(kept), "dropped", ContentForLog(cut.Dropped()))
			response = kept
		}
	}
	if ok && len(calls) > 0 {
		// A reply that called tools: the turn runs it as its first round (runLLMAndTTS, replayedRound), so the words
		// before the calls are spoken, the tools run now that the turn is confirmed, and the rounds after them are asked
		// as usual. It used to be spoken as the whole reply with the calls dropped (Complete returned the words alone),
		// or, with no words, missed and the same request paid again.
		ms.prerender.discard()
		ms.mu.Lock()
		ms.specToolRound = &specToolRound{transcript: transcript, text: response, calls: calls, tokens: specTokens}
		ms.mu.Unlock()
		ms.noteSpecOutcome("tool_round", true)
		ms.logger.Info("Speculative tool round used", "run", specRun, "calls", len(calls), "transcript_chars", len(transcript))
		return false
	}
	if ok {
		// The guess is spoken as it stands, so it gets the check the streamed path gives each
		// sentence: a tool call written out, or leaked reasoning, becomes a miss and the turn is
		// generated again instead (unspeakableReply).
		if reason := unspeakableReply(response, ms.session.GetTools()); reason != "" {
			ms.logger.Warn("Speculative reply discarded: not speech", "reason", reason, "text", ContentForLog(response))
			ms.noteSpecOutcome("not_speech", true)
			ok = false
		}
	}
	if !ok {
		// Miss. Anything rendered for the guessed reply is wrong for this turn, and a render still
		// in flight would hold a synthesiser slot the confirmed path is about to need — on a node
		// with one stream slot that is the difference between answering and queueing.
		ms.prerender.discard()
		// specAwaitMs proved bounded (~350ms) in production while ckPreLLMMs (sttEnd -> entering
		// runLLMAndTTS, which a miss reaches right after this) still read 11-25 SECONDS on live
		// turns — the same "large span, every named checkpoint at zero" shape a prior 25s Catalan
		// incident left in ckPreLLMMs itself. Cancel() and prerender.discard() were the only
		// unmeasured work between them, so this either names the stall or clears both for good.
		ms.mu.Lock()
		ms.specMissTailMs = time.Since(tailStart).Milliseconds()
		ms.mu.Unlock()
		return false
	}

	rCtx, rCancel := context.WithCancel(ctx)
	if specTokens == nil {
		specTokens = &TokenUsage{}
	}
	ms.mu.Lock()
	if ms.pipelineCancel != nil {
		ms.pipelineCancel()
	}
	ms.pipelineCancel = rCancel
	ms.pipelineCtx = rCtx
	ms.payloadGen++
	gen := ms.payloadGen
	ms.turnTokens = specTokens
	ms.givenTimeNow = false // give_time.go: a caller's turn, as in runLLMAndTTS
	ms.mu.Unlock()
	defer rCancel()
	ms.noteSpecOutcome("used", true)
	ms.logger.Info("Speculative reply used", "run", specRun, "gen", gen, "transcript_chars", len(transcript))

	// BotThinking is emitted from inside speakText (via speakResponse below), not here — see the
	// comment on that emission for why: the client SDK stops currently-playing audio the instant
	// it sees a higher generation number, so telling it before speakText's own "caller started
	// talking again" check has run risks cutting off real audio for a generation that gets
	// discarded moments later.
	ms.llmStartTime = time.Now()
	ms.llmEndTime = time.Now() // already generated ahead of time — no LLM wait on this turn
	// Same per-turn reset as runLLMAndTTS — see the comment there. Without
	// it, this turn's ttfa_ms/tts_first_ms would be measured against
	// whatever sentence last set ttsFirstChunkTime on a PRIOR turn.
	ms.ttsFirstChunkTime = time.Time{}
	// Same pairing as runLLMAndTTS: these are two ends of one measurement.
	ms.ttsStartTime = time.Time{}
	// Same per-turn reset as runLLMAndTTS — see turnAudioBytes's field comment.
	ms.turnAudioBytes = 0

	ms.mu.Lock()
	ms.lastResponseText = response
	ms.spokenTextPrefix = ""
	ms.spokenTextLocked = false
	ms.mu.Unlock()
	ms.session.AddMessage("assistant", response)
	ms.emitBotResponseWithGen(response, gen)

	ms.logger.Info("Speculative LLM response used", "transcript", ContentForLog(transcript))
	ms.speakResponse(rCtx, response, gen)
	ms.withdrawUnheardReply(gen, response)
	return true
}

// speculativeAwaitBudget is how long a confirmed turn will wait for an in-flight speculative run
// before giving up and generating the reply itself.
//
// It is a latency cap, not a correctness knob: waiting longer only ever produces the same answer
// later. The right value is "about what the normal path costs", because beyond that a hit is no
// longer a saving. Production turns land near 400ms end-to-end when speculation hits (hangover
// ~230ms + TTS first chunk ~280ms, with STT and LLM already done), so 350ms leaves room for a run
// that is genuinely about to finish while cutting off one that is not.
//
// Raising this is almost always the wrong instinct. A higher cap does not make hits more likely; it
// makes misses more expensive, and a miss already costs the full normal pipeline on top.
func speculativeAwaitBudget() time.Duration {
	if v := os.Getenv("SPECULATIVE_AWAIT_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return time.Duration(n) * time.Millisecond
		}
	}
	return 350 * time.Millisecond
}
