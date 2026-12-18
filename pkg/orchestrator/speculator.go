package orchestrator

import (
	"context"
	"strings"
	"sync"
	"time"
	"unicode"
)

type SpeculativeState int

const (
	SpecIdle SpeculativeState = iota
	SpecRunning
	SpecReady
)

// SpeculativeResult is what a completed speculative run produced: the STT
// transcript it ran on, and — when the LLM stage also completed — the
// generated response text. PartialTranscript alone (Response == "") means
// only the STT stage finished before something (a mismatch, an error, or
// SpeculativeLLM being off) stopped it short of generation.
type SpeculativeResult struct {
	PartialTranscript string
	Response          string
	// ToolCalls are the calls the reply made, with Response as the words said before them. Complete returned the
	// words alone until 2026-10-16: a reply that called a tool came back as "" (a miss, the whole request paid
	// again) or as its preamble, which was then spoken as the turn's reply and the call never made.
	ToolCalls []ToolCallEventData
	// Tokens is the run's own sink: on a hit it becomes the turn's (the turn-latency line reported
	// the previous turn's tokens on every hit), and either way the run's cost is logged when it
	// finishes (SpeculativeRun), so speculation's share of the language-model bill is measured.
	Tokens *TokenUsage
	// RunID is the run that produced it (SpeculativeRun.ID).
	RunID int
}

// SpeculativeRun is one finished speculative run, for the cost log: the transcript it guessed on,
// what it cost and how it ended. Outcome is "responded", "tool_calls" (a reply that called tools), "no_response",
// "failed", "cancelled" or "no_transcript". A run is paid for whether or not its reply is used; "Speculative reply used"
// says which were. ID numbers the executor's runs: the seed line, this run's cost line and
// "Speculative reply used" carry the same one, so each paid run ties to whether its reply was used.
type SpeculativeRun struct {
	ID         int
	Source     string // "audio" (Start) or "transcript" (StartFromTranscript)
	Transcript string
	Tokens     *TokenUsage
	Ms         int64
	Outcome    string
}

// SpeculativeExecutor runs STT, and optionally LLM completion, on a guess
// at the user's utterance *before* the real end-of-turn is confirmed —
// specifically, triggered by a short in-utterance pause (~100ms) rather
// than waiting for the VAD hangover (~448ms) that actually gates when
// audio gets cut and a turn is confirmed. The hangover is still the only
// thing that ever commits to anything; this only ever pre-computes a
// candidate answer that gets used IF the eventually-confirmed transcript
// turns out to match what was speculated on — see Await.
type SpeculativeExecutor struct {
	mu         sync.Mutex
	state      SpeculativeState
	interval   time.Duration
	lastSpecAt time.Time
	result     *SpeculativeResult
	cancel     context.CancelFunc
	done       chan struct{} // closed when the current run finishes (any outcome)

	onPartial func(transcript string)
	// onResponse fires the moment a speculative run has a response, BEFORE Await is ever called.
	// It exists so the caller can start rendering audio for a reply the caller has not committed
	// to yet — the whole point being that end-of-turn has not happened, so this work runs inside
	// the VAD hangover instead of after it. Nothing here commits to anything: a run whose
	// transcript turns out not to match is discarded exactly as before.
	onResponse func(response string)

	// onFinish is told about every run as it ends (see SpeculativeRun).
	onFinish func(SpeculativeRun)
	// notes are what follow the caller's words in every request this executor makes (SetReplyNotes, language_note.go).
	notes func() []Message
	// runID numbers runs so a superseded or cancelled run finishing late cannot overwrite the state
	// of the run that replaced it; runTranscript is what the current run is guessing on.
	runID         int
	cur           int // the current run's number; candidates (StartCandidate) have numbers too, and become current by Adopt
	runTranscript string
	// stream is the current run's reply as it streams (spec_stream.go), with the run's token sink; taken is the run whose
	// stream a turn took over (TakeStream), so its end is logged as such.
	stream       *specStream
	streamTokens *TokenUsage
	taken        int
}

// SetReplyNotes gives every request this executor makes the messages notes returns after the caller's words, as the
// turn's own request has them (ConversationSession.ReplyNotes). Set it before the first run.
func (se *SpeculativeExecutor) SetReplyNotes(notes func() []Message) { se.notes = notes }

func NewSpeculativeExecutor(intervalMs int) *SpeculativeExecutor {
	if intervalMs <= 0 {
		intervalMs = 400
	}
	return &SpeculativeExecutor{
		interval: time.Duration(intervalMs) * time.Millisecond,
	}
}

// State reports the executor's current state. Exists so callers and tests can
// assert that a refused start left the executor free rather than claimed —
// a start that claims the executor and then bails would block the next
// legitimate speculation for the rest of the call.
func (se *SpeculativeExecutor) State() SpeculativeState {
	se.mu.Lock()
	defer se.mu.Unlock()
	return se.state
}

func (se *SpeculativeExecutor) SetOnPartial(cb func(transcript string)) {
	se.mu.Lock()
	defer se.mu.Unlock()
	se.onPartial = cb
}

// SetOnResponse registers a callback fired as soon as a speculative run produces a response.
// Called on the speculation goroutine, so it must not block for long and must not touch anything
// the confirmed path owns.
func (se *SpeculativeExecutor) SetOnResponse(cb func(response string)) {
	se.mu.Lock()
	defer se.mu.Unlock()
	se.onResponse = cb
}

// SetOnFinish registers a callback told about every run as it ends, for cost logging. Called on the
// speculation goroutine.
func (se *SpeculativeExecutor) SetOnFinish(cb func(SpeculativeRun)) {
	se.mu.Lock()
	defer se.mu.Unlock()
	se.onFinish = cb
}

// RunID is the number of the latest run started (0 before any), for the line that logs a seed.
func (se *SpeculativeExecutor) RunID() int {
	se.mu.Lock()
	defer se.mu.Unlock()
	return se.runID
}

// ResultRunID is the run that produced the current result, if any; read it before Cancel.
func (se *SpeculativeExecutor) ResultRunID() int {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.result == nil {
		return 0
	}
	return se.result.RunID
}

// ResultTokens is the token sink of the current result, if any; read it before Cancel.
func (se *SpeculativeExecutor) ResultTokens() *TokenUsage {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.result == nil {
		return nil
	}
	return se.result.Tokens
}

// ShouldSpeculate is the original continuous-speech trigger: re-speculate
// periodically once an utterance has run long enough that a fresher
// transcript is worth the redundant STT/LLM cost. Kept as-is for that use;
// ShouldSpeculateOnPause below is the new, much earlier trigger.
func (se *SpeculativeExecutor) ShouldSpeculate(speechDuration time.Duration, lastSpecAt time.Time) bool {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.state != SpecIdle {
		return false
	}
	// Only speculate after 1.5s of speech — short utterances run the full pipeline
	if speechDuration < 1500*time.Millisecond {
		return false
	}
	if !lastSpecAt.IsZero() && time.Since(lastSpecAt) < se.interval {
		return false
	}
	return true
}

// ShouldSpeculateOnPause is the fast trigger: fire on a short in-utterance
// pause with no minimum speech duration (a one-word "yes" deserves an
// early guess just as much as a long sentence does) and no state
// requirement beyond "not already running" — callers pair this with their
// own short (~100ms) quiet-detection, independent of and much faster than
// the real VAD's hangover.
func (se *SpeculativeExecutor) ShouldSpeculateOnPause(lastSpecAt time.Time) bool {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.state != SpecIdle {
		return false
	}
	if !lastSpecAt.IsZero() && time.Since(lastSpecAt) < se.interval {
		return false
	}
	return true
}

// Start begins speculative STT, and — if llm is non-nil — speculative LLM
// completion once STT produces a non-trivial transcript. contextSnapshot is
// a point-in-time copy of the real conversation history (session.GetContextCopy())
// with the speculative transcript appended as a synthetic trailing user
// turn; it is NEVER written back to the live session — only the real,
// confirmed path (processUtterance) ever mutates session state. That's
// what makes a wrong guess safe: at worst it's wasted compute, since
// nothing it produces is visible or committed unless Await later confirms
// the guess was right.
func (se *SpeculativeExecutor) Start(ctx context.Context, orch *Orchestrator, audio []byte, lang Language, historySnapshot []Message, tools []Tool) {
	se.mu.Lock()
	if se.state != SpecIdle {
		se.mu.Unlock()
		return
	}
	se.state = SpecRunning
	se.result = nil
	se.runID++
	id := se.runID
	se.cur = id
	se.runTranscript = ""
	tokens := &TokenUsage{}
	sCtx, sCancel := context.WithTimeout(ctx, 8*time.Second)
	sCtx = WithTokenUsage(WithTokenCategory(sCtx, TokensSpeculative), tokens)
	se.cancel = sCancel
	done := make(chan struct{})
	se.done = done
	onPartial := se.onPartial
	onResponse := se.onResponse
	onFinish := se.onFinish
	se.mu.Unlock()
	started := time.Now()

	finish := func(result *SpeculativeResult, transcript, outcome string) {
		if sCtx.Err() == context.Canceled {
			outcome = "cancelled"
		}
		if result != nil {
			result.Tokens = tokens
			result.RunID = id
		}
		se.mu.Lock()
		if se.state == SpecRunning && se.cur == id {
			se.result = result
			if result != nil {
				se.state = SpecReady
			} else {
				se.state = SpecIdle
			}
			se.cancel = nil
		}
		se.mu.Unlock()
		close(done)
		if onFinish != nil {
			onFinish(SpeculativeRun{ID: id, Source: "audio", Transcript: transcript, Tokens: tokens, Ms: time.Since(started).Milliseconds(), Outcome: outcome})
		}
	}

	go func() {
		defer sCancel()
		defer func() {
			if r := recover(); r != nil {
				finish(nil, "", "failed")
			}
		}()

		sttResult, err := orch.TranscribeRaw(sCtx, audio, lang)
		if err != nil || sCtx.Err() != nil {
			finish(nil, "", "no_transcript")
			return
		}

		partial := strings.TrimSpace(sttResult.Text)
		if partial == "" || len(partial) < 2 {
			finish(nil, partial, "no_transcript")
			return
		}

		if onPartial != nil {
			onPartial(partial)
		}

		if orch.GetLLMProvider() == nil {
			// STT-only speculation (SpeculativeLLM disabled) — still useful
			// to callers that only want the early partial transcript.
			finish(&SpeculativeResult{PartialTranscript: partial}, partial, "no_response")
			return
		}

		messages := append(append([]Message{}, historySnapshot...), Message{Role: "user", Content: partial})
		if se.notes != nil {
			messages = append(messages, se.notes()...)
		}
		capCtx, capture := WithToolCallCapture(sCtx)
		response, err := orch.GetLLMProvider().Complete(capCtx, messages, tools)
		calls := capture.Calls()
		if err != nil || sCtx.Err() != nil || (strings.TrimSpace(response) == "" && len(calls) == 0) {
			// STT succeeded but generation didn't — still record the
			// transcript so Await's caller at least knows speculation ran,
			// even though there's no response to use.
			outcome := "no_response"
			if err != nil {
				outcome = "failed"
			}
			finish(&SpeculativeResult{PartialTranscript: partial}, partial, outcome)
			return
		}

		if len(calls) > 0 {
			finish(&SpeculativeResult{PartialTranscript: partial, Response: response, ToolCalls: calls}, partial, "tool_calls")
			return
		}
		if onResponse != nil {
			onResponse(response)
		}
		finish(&SpeculativeResult{PartialTranscript: partial, Response: response}, partial, "responded")
	}()
}

// StartFromTranscript speculates on a transcript that has already been
// produced, skipping this executor's own STT pass.
//
// Speculative STT already transcribes the utterance during the VAD hangover —
// that is what took stt_ms to zero on most turns. Having the speculator then
// run TranscribeRaw over the same audio is a second Parakeet call for a
// transcript we are holding, and it starts the LLM later than it needs to.
// Feeding the finished transcript straight in means the LLM begins while the
// hangover is still counting down, so on a turn the caller has genuinely
// finished the response is often already generated when end-of-turn fires.
// That is what takes llm_ms toward zero, and it is the only way a cascaded
// pipeline gets near a native speech-to-speech model's time to first audio.
//
// Being wrong stays cheap: Await only returns a response whose transcript
// matches the confirmed one, so a guess made on a half-finished sentence is
// discarded exactly as before.
func (se *SpeculativeExecutor) StartFromTranscript(
	ctx context.Context,
	orch *Orchestrator,
	transcript string,
	historySnapshot []Message,
	tools []Tool,
) {
	se.StartFromTranscriptWithTail(ctx, orch, transcript, historySnapshot, nil, tools)
}

// StartFromTranscriptWithTail is StartFromTranscript with messages that follow the caller's words, as the turn's own
// request has them: a knowledge-base passage is added after the user message (injectRagContext).
func (se *SpeculativeExecutor) StartFromTranscriptWithTail(
	ctx context.Context,
	orch *Orchestrator,
	transcript string,
	historySnapshot []Message,
	tail []Message,
	tools []Tool,
) {
	se.startFromTranscript(ctx, orch, transcript, historySnapshot, tail, tools, false)
}

// RestartFromTranscriptWithTail is StartFromTranscriptWithTail that replaces a run guessing on the same words: the
// guess is to be asked again with another conversation or other tools (a workflow's step changing under it,
// turn_director.go). The run it replaces ends "cancelled", as any superseded run.
func (se *SpeculativeExecutor) RestartFromTranscriptWithTail(
	ctx context.Context,
	orch *Orchestrator,
	transcript string,
	historySnapshot []Message,
	tail []Message,
	tools []Tool,
) {
	se.startFromTranscript(ctx, orch, transcript, historySnapshot, tail, tools, true)
}

func (se *SpeculativeExecutor) startFromTranscript(
	ctx context.Context,
	orch *Orchestrator,
	transcript string,
	historySnapshot []Message,
	tail []Message,
	tools []Tool,
	restart bool,
) {
	se.launch(ctx, orch, transcript, historySnapshot, tail, tools, restart, nil)
}

// SpecCandidate is a guess asked beside the current run, as the call would be after a move it may make (a workflow's next
// step, turn_director.go): its request runs, its result is kept, and nothing uses it unless Adopt makes it the current
// run. One not adopted is cancelled (CancelCandidate) and logged as any cancelled run, with Source "candidate". Its tool
// calls, as any guess's, are only made if a turn adopts and takes it.
type SpecCandidate struct {
	id         int
	transcript string
	tokens     *TokenUsage
	tee        *specStream
	cancel     context.CancelFunc
	done       chan struct{}
	started    time.Time
	result     *SpeculativeResult // se.mu
	finished   bool               // se.mu
	adopted    bool               // se.mu
}

// Started is when a candidate's request was sent.
func (c *SpecCandidate) Started() time.Time { return c.started }

// CancelCandidate stops a candidate's request, unless it was adopted.
func (se *SpeculativeExecutor) CancelCandidate(c *SpecCandidate) {
	if c == nil {
		return
	}
	se.mu.Lock()
	adopted := c.adopted
	se.mu.Unlock()
	if !adopted && c.cancel != nil {
		c.cancel()
	}
}

// StartCandidate asks a guess on transcript with historySnapshot and tools beside the current run, without touching it.
// nil when nothing can be asked.
func (se *SpeculativeExecutor) StartCandidate(ctx context.Context, orch *Orchestrator, transcript string, historySnapshot, tail []Message, tools []Tool) *SpecCandidate {
	c := &SpecCandidate{}
	if !se.launch(ctx, orch, transcript, historySnapshot, tail, tools, false, c) {
		return nil
	}
	return c
}

// Adopt makes a candidate the current run, as if it had been started in its place: the run it replaces is cancelled, and
// the turn takes or awaits the candidate as it would any run (TakeStream, AwaitRound). False when it was already adopted.
func (se *SpeculativeExecutor) Adopt(c *SpecCandidate) bool {
	if c == nil {
		return false
	}
	se.mu.Lock()
	defer se.mu.Unlock()
	if c.adopted {
		return false
	}
	if se.cancel != nil && se.cur != c.id {
		se.cancel()
	}
	c.adopted = true
	se.cur = c.id
	se.runTranscript = c.transcript
	se.done = c.done
	se.stream, se.streamTokens = c.tee, c.tokens
	if c.finished {
		se.result, se.cancel = c.result, nil
		se.state = SpecIdle
		if c.result != nil {
			se.state = SpecReady
		}
	} else {
		se.result, se.cancel = nil, c.cancel
		se.state = SpecRunning
	}
	return true
}

// launch starts a run: the current one (cand nil), replacing a stale run or, with restart, one on the same words; or a
// candidate beside it, filled into cand. It reports whether a request was started.
func (se *SpeculativeExecutor) launch(
	ctx context.Context,
	orch *Orchestrator,
	transcript string,
	historySnapshot []Message,
	tail []Message,
	tools []Tool,
	restart bool,
	cand *SpecCandidate,
) bool {
	transcript = strings.TrimSpace(transcript)
	notes := se.notes
	if orch == nil || orch.GetLLMProvider() == nil || len(transcript) < 2 {
		return false
	}

	se.mu.Lock()
	if cand == nil && se.state != SpecIdle {
		// Already guessing on these words: nothing new to ask.
		if !restart && sameUtterance(se.runTranscript, transcript) {
			se.mu.Unlock()
			return false
		}
		// A guess on other words is stale: the caller has said more since, or it was left over from
		// an earlier utterance. It used to keep the executor, refusing this seed (the transcript the
		// turn will actually use) on 87% of turns while its own guess almost never matched.
		if se.cancel != nil {
			se.cancel()
			se.cancel = nil
		}
		se.state = SpecIdle
		se.result = nil
		se.stream = nil
	}
	se.runID++
	id := se.runID
	tokens := &TokenUsage{}
	sCtx, sCancel := context.WithTimeout(ctx, 8*time.Second)
	category := TokensSpeculative
	if cand != nil {
		category = TokensCandidate
	}
	sCtx = WithTokenUsage(WithTokenCategory(sCtx, category), tokens)
	streamer, streams := orch.GetLLMProvider().(StreamingLLMProvider)
	streams = streams && speculativeStreamEnabled()
	var tee *specStream
	if streams {
		tee = newSpecStream()
	}
	done := make(chan struct{})
	source := "transcript"
	if cand == nil {
		se.state = SpecRunning
		se.result = nil
		se.cur = id
		se.runTranscript = transcript
		se.cancel = sCancel
		se.stream, se.streamTokens = nil, nil
		if streams {
			se.stream, se.streamTokens = tee, tokens
		}
		se.done = done
	} else {
		source = "candidate"
		*cand = SpecCandidate{id: id, transcript: transcript, tokens: tokens, tee: tee, cancel: sCancel, done: done, started: time.Now()}
	}
	onPartial := se.onPartial
	onResponse := se.onResponse
	onFinish := se.onFinish
	se.mu.Unlock()
	started := time.Now()

	finish := func(result *SpeculativeResult, transcript, outcome string) {
		if result != nil {
			result.Tokens = tokens
			result.RunID = id
		}
		se.mu.Lock()
		taken := se.taken == id
		if cand != nil {
			cand.result, cand.finished = result, true
		}
		if se.cur == id && se.state == SpecRunning {
			se.result = result
			if result != nil {
				se.state = SpecReady
			} else {
				se.state = SpecIdle
			}
			se.cancel = nil
		}
		se.mu.Unlock()
		if taken {
			outcome = "taken_over"
		} else if sCtx.Err() == context.Canceled {
			outcome = "cancelled"
		}
		close(done)
		if onFinish != nil {
			onFinish(SpeculativeRun{ID: id, Source: source, Transcript: transcript, Tokens: tokens, Ms: time.Since(started).Milliseconds(), Outcome: outcome})
		}
	}

	go func() {
		defer sCancel()
		defer func() {
			if r := recover(); r != nil {
				finish(nil, transcript, "failed")
			}
		}()

		if onPartial != nil && cand == nil {
			onPartial(transcript)
		}

		messages := append(append([]Message{}, historySnapshot...), Message{Role: "user", Content: transcript})
		messages = append(messages, tail...)
		if notes != nil {
			messages = append(messages, notes()...)
		}
		var response string
		var err error
		var calls []ToolCallEventData
		if streams {
			// Streamed, into tee, for a turn to take over (spec_stream.go). The run still finishes as a Complete run
			// did, so Await and the cost log see the same outcomes when no turn takes it.
			response, err = streamer.StreamComplete(sCtx, messages, tools,
				func(c string) error { tee.push(specItem{chunk: c}); return nil },
				func(tc ToolCallEventData) error {
					tc2 := tc
					calls = append(calls, tc2)
					tee.push(specItem{call: &tc2})
					return nil
				})
			tee.end(err)
		} else {
			capCtx, capture := WithToolCallCapture(sCtx)
			response, err = orch.GetLLMProvider().Complete(capCtx, messages, tools)
			calls = capture.Calls()
		}
		if err != nil || sCtx.Err() != nil || (strings.TrimSpace(response) == "" && len(calls) == 0) {
			// Record the transcript even without a response, so Await's caller
			// can tell speculation ran rather than never having been attempted.
			outcome := "no_response"
			if err != nil {
				outcome = "failed"
			}
			finish(&SpeculativeResult{PartialTranscript: transcript}, transcript, outcome)
			return
		}
		if len(calls) > 0 {
			// Not rendered ahead (onResponse): the words are the preamble of a tool round, which the turn replays
			// through its own pipeline.
			finish(&SpeculativeResult{PartialTranscript: transcript, Response: response, ToolCalls: calls}, transcript, "tool_calls")
			return
		}
		if onResponse != nil && cand == nil {
			onResponse(response)
		}
		finish(&SpeculativeResult{PartialTranscript: transcript, Response: response}, transcript, "responded")
	}()
	return true
}

// Await waits (bounded by ctx) for the current or most recent speculative
// run to finish, then returns its response IF the run's own transcript
// matches finalTranscript (case/whitespace-insensitive) AND it actually
// got as far as generating a response. Returns ("", false) on any
// mismatch, failure, or timeout — the caller's only correct reaction to
// that is to run the normal, real pipeline exactly as if speculation had
// never been attempted; Await never blocks a caller with no speculation
// in flight (state==SpecIdle returns immediately).
func (se *SpeculativeExecutor) Await(ctx context.Context, finalTranscript string) (string, bool) {
	text, calls, ok := se.AwaitRound(ctx, finalTranscript)
	if !ok || len(calls) > 0 {
		return "", false
	}
	return text, true
}

// AwaitRound is Await for a reply that may have called tools: ok with the words and the calls when the run's
// transcript matches finalTranscript. A round with calls is not a finished reply: the turn replays it (replayedRound)
// so the tools run, and the rounds after them are asked as usual.
func (se *SpeculativeExecutor) AwaitRound(ctx context.Context, finalTranscript string) (string, []ToolCallEventData, bool) {
	se.mu.Lock()
	state := se.state
	done := se.done
	se.mu.Unlock()

	if state == SpecIdle {
		return "", nil, false
	}
	if state == SpecRunning {
		select {
		case <-done:
		case <-ctx.Done():
			return "", nil, false
		}
	}

	se.mu.Lock()
	result := se.result
	se.mu.Unlock()

	if result == nil || (result.Response == "" && len(result.ToolCalls) == 0) {
		return "", nil, false
	}
	if !sameUtterance(result.PartialTranscript, finalTranscript) {
		return "", nil, false
	}
	return result.Response, result.ToolCalls, true
}

// sameUtterance reports whether two transcripts are the same thing said, for the purpose of
// deciding whether an answer generated for one is still the right answer for the other.
//
// This used to be strings.EqualFold on the trimmed strings, and that exactness was quietly
// expensive. The speculative transcript is produced from the hangover window and the final one from
// the completed utterance, and the recogniser routinely renders the same words with different
// punctuation or capitalisation — "abre la oficina mañana" against "Abre la oficina mañana." — so a
// finished, correct answer was thrown away and the whole LLM call paid again. Measured in
// production: speculation was SEEDED on 16 turns and USED on 1. That is the difference between the
// VAD hangover being free and it being 239 ms of dead time on the critical path, because hiding the
// LLM under the hangover is the entire point of speculating.
//
// What it deliberately does NOT do is match loosely. Case, punctuation and spacing carry nothing the
// reply depends on; WORDS do. If the caller said something different, the speculative answer answers
// the wrong question, and a wrong answer delivered fast is worse than a right one delivered late.
// Accents are preserved for the same reason — in Spanish they distinguish real words.
func sameUtterance(a, b string) bool {
	na, nb := normalizeUtterance(a), normalizeUtterance(b)
	return na != "" && na == nb
}

func normalizeUtterance(s string) string {
	var out []rune
	prevSpace := true // leading space is dropped
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch {
		case unicode.IsSpace(r):
			if !prevSpace {
				out = append(out, ' ')
				prevSpace = true
			}
		case unicode.IsPunct(r) || unicode.IsSymbol(r):
			// dropped entirely, not replaced by a space: "¿sí?" and "si" must agree
		default:
			out = append(out, r)
			prevSpace = false
		}
	}
	return strings.TrimSpace(string(out))
}

// Peek reports, without changing anything, the executor's state, the transcript its current run is guessing on (""
// while a run started from audio is still transcribing) and how many runs it has started, so a turn can log why it
// did or did not use a guess (specOutcome).
func (se *SpeculativeExecutor) Peek() (state SpeculativeState, transcript string, runs int) {
	se.mu.Lock()
	defer se.mu.Unlock()
	transcript = se.runTranscript
	if transcript == "" && se.result != nil {
		transcript = se.result.PartialTranscript
	}
	return se.state, transcript, se.runID
}

// Cancel aborts any in-flight speculative run and clears its result — used
// when new audio arrives that invalidates whatever guess was in progress
// (the user kept talking past the pause that triggered it).
func (se *SpeculativeExecutor) Cancel() {
	se.mu.Lock()
	defer se.mu.Unlock()
	if se.cancel != nil {
		se.cancel()
		se.cancel = nil
	}
	se.state = SpecIdle
	se.result = nil
	se.runTranscript = ""
	se.stream = nil
	se.streamTokens = nil
}
