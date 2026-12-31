package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
)

// toolHandlerResult carries the result of a server-side tool handler invocation,
// including the error if the handler failed.
type toolHandlerResult struct {
	res string
	err error
}

func (ms *ManagedStream) WriteControl(data []byte) error {
	select {
	case ms.controlChan <- data:
		return nil
	default:
		ms.logger.Warn("WriteControl dropped", "len", len(data))
		return nil
	}
}

func (ms *ManagedStream) handleControl(data []byte) {
	var msg struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		ms.logger.Warn("invalid control message", "err", err)
		return
	}

	ms.mu.Lock()
	state := ms.state
	ms.mu.Unlock()

	switch msg.Type {
	case "vad_speech_start":
		ms.mu.Lock()
		ms.clientVAD = true
		ms.mu.Unlock()
		ms.onVADStart(state)

	case "vad_speech_end":
		ms.mu.Lock()
		ms.clientVAD = true
		ms.mu.Unlock()
		ms.onVADEnd(state)

	case "vad_speech_start_server":
		ms.mu.Lock()
		ms.clientVAD = false
		ms.mu.Unlock()
		ms.onVADStart(state)

	default:
		ms.logger.Debug("unknown control message type", "type", msg.Type)
	}
}

// parseToolCallMarker detects the "[TOOL_CALLS] <json>" / "[TOOL_CALL] <json>"
// marker that non-streaming LLM providers (Anthropic, OpenAI) return when
// they want to call a tool but have no StreamComplete/onToolCall callback to
// invoke directly, and parses it back into ToolCallEventData. The marker's
// JSON is an array of {id, type:"function", function:{name, arguments}}
// objects; arguments may be a raw JSON value (Anthropic) or a JSON-encoded
// string (OpenAI) — both are normalized to a plain argument string here.
func parseToolCallMarker(response string) ([]ToolCallEventData, bool) {
	if !strings.HasPrefix(response, "[TOOL_CALL") {
		return nil, false
	}
	tagEnd := strings.Index(response, "] ")
	if tagEnd < 0 {
		return nil, false
	}
	raw := strings.TrimSpace(response[tagEnd+2:])

	var parsed []struct {
		ID       string `json:"id"`
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, false
	}

	calls := make([]ToolCallEventData, 0, len(parsed))
	for i, p := range parsed {
		if p.Function.Name == "" {
			continue
		}
		argsStr := string(p.Function.Arguments)
		var unquoted string
		if json.Unmarshal(p.Function.Arguments, &unquoted) == nil {
			argsStr = unquoted // was a JSON-encoded string (OpenAI shape)
		}
		callID := p.ID
		if callID == "" {
			callID = fmt.Sprintf("%s_%d", p.Function.Name, i)
		}
		calls = append(calls, ToolCallEventData{
			Name:      p.Function.Name,
			Arguments: argsStr,
			CallID:    callID,
		})
	}
	if len(calls) == 0 {
		return nil, false
	}
	return calls, true
}

// dispatchToolCall runs one tool call — a registered server-side handler
// (15s timeout) or, if none is registered, waits for a client to submit a
// result via SubmitToolResult (10s timeout) — and returns the result string.
// Shared by the streaming tool-call path (invoked per-call as they arrive)
// and the non-streaming path (invoked for a batch parsed from a
// [TOOL_CALLS] marker), so both dispatch and time out identically.
//
// Every call's outcome is logged ("Tool call", or "Tool call failed" with the error). A failed tool
// used to reach the model and nothing else: handlers report failure as an {"error": ...} result, so a
// calendar that could not be reached on every booking left no trace until a caller noticed nothing
// had been booked (2026-09-30).
func (ms *ManagedStream) dispatchToolCall(ctx context.Context, tcData ToolCallEventData) string {
	start := time.Now()
	if msg := checkToolArguments(ms.session.GetTools(), tcData.Name, tcData.Arguments); msg != "" {
		// Refused before it runs, as the tool's result: the model reads it this turn and calls again or
		// asks the caller. Logged, so a model that keeps sending blank arguments shows up (rule 6).
		ms.logger.Warn("Tool call refused: arguments cannot be right", "tool", tcData.Name, "reason", clipForLog(msg))
		return fmt.Sprintf(`{"error": %s}`, jsonQuote(msg))
	}
	res := ms.runToolCall(ctx, tcData)
	ms.mu.Lock()
	gen := ms.payloadGen
	ms.mu.Unlock()
	switch msg := toolResultError(res); {
	case msg == "":
		ms.logger.Info("Tool call", "tool", tcData.Name, "ms", time.Since(start).Milliseconds(), "gen", gen)
	case msg == "cancelled" && ms.ctx.Err() != nil:
		ms.logger.Info("Tool call cancelled: the call ended", "tool", tcData.Name, "ms", time.Since(start).Milliseconds())
	case msg == "cancelled":
		ms.logger.Info("Tool call cancelled: the turn was superseded", "tool", tcData.Name, "ms", time.Since(start).Milliseconds(), "gen", gen)
	default:
		ms.logger.Warn("Tool call failed", "tool", tcData.Name, "ms", time.Since(start).Milliseconds(), "gen", gen,
			"error", clipForLog(msg))
	}
	return res
}

// toolResultError is the error a tool result reports: its top-level "error" field, if it is a JSON
// object with a non-empty one.
func toolResultError(res string) string {
	s := strings.TrimSpace(res)
	if !strings.HasPrefix(s, "{") {
		return ""
	}
	var v struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal([]byte(s), &v) != nil {
		return ""
	}
	switch raw := strings.TrimSpace(string(v.Error)); raw {
	case "", "null", `""`, "false":
		return ""
	default:
		var msg string
		if json.Unmarshal(v.Error, &msg) == nil {
			return msg
		}
		return raw
	}
}

func (ms *ManagedStream) runToolCall(ctx context.Context, tcData ToolCallEventData) string {
	if handler, ok := ms.orch.toolHandlers[tcData.Name]; ok {
		hrCh := make(chan toolHandlerResult, 1)
		go func() {
			r, err := handler(tcData.Arguments)
			hrCh <- toolHandlerResult{res: r, err: err}
		}()
		select {
		case hr := <-hrCh:
			if hr.err == nil {
				return hr.res
			}
			return fmt.Sprintf(`{"error": %s}`, jsonQuote(hr.err.Error()))
		case <-time.After(15 * time.Second):
			return `{"error": "tool handler timed out after 15 seconds"}`
		case <-ms.ctx.Done():
			return `{"error": "cancelled"}`
		}
	}

	// Client-side tool: create a channel and wait for the client to respond.
	ch := make(chan string, 1)
	ms.clientToolResultsMu.Lock()
	if early, ok := ms.earlyToolResults[tcData.CallID]; ok {
		delete(ms.earlyToolResults, tcData.CallID)
		ms.clientToolResultsMu.Unlock()
		return early
	}
	ms.clientToolResults[tcData.CallID] = ch
	ms.clientToolResultsMu.Unlock()
	defer func() {
		ms.clientToolResultsMu.Lock()
		delete(ms.clientToolResults, tcData.CallID)
		ms.clientToolResultsMu.Unlock()
	}()

	resultCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	select {
	case res := <-ch:
		return res
	case <-resultCtx.Done():
		if ctx.Err() != nil {
			// resultCtx is a child of the turn's context: it also ends when the caller speaks over
			// the agent and the turn is superseded, after a few hundred milliseconds. That is a
			// cancellation, not a client that never answered; it was reported as a 10-second
			// timeout and counted by the tool-calls-failing alarm (five barge-ins in an hour).
			return `{"error": "cancelled"}`
		}
		return `{"error": "client tool request timed out after 10 seconds"}`
	case <-ms.ctx.Done():
		return `{"error": "cancelled"}`
	}
}

// handleNonStreamingToolCalls executes a batch of tool calls parsed from a
// [TOOL_CALLS] marker (the non-streaming Anthropic/OpenAI path) and speaks
// the model's follow-up answer. Mirrors runStreamingLLM's tool-dispatch
// pattern — parallel goroutines via dispatchToolCall, a filler phrase while
// tools run, per-call loop guard — so behavior is consistent regardless of
// which LLM provider is configured. Loops (bounded by maxNonStreamingToolRounds)
// when the follow-up answer is itself another marker, so multi-step tool
// chains (e.g. look up availability, then book it) work the same way on
// Anthropic/OpenAI as they already do on the streaming providers — a single
// round used to be a hard ceiling here: the second round's marker was
// silently discarded and the caller got no response at all for that turn.
// maxNonStreamingToolRounds bounds how many back-to-back [TOOL_CALLS] rounds
// handleNonStreamingToolCalls will chain before giving up. The per-tool-name
// cap in ConversationSession.RecordToolCall (3 calls/tool/session) already
// blocks the common infinite-loop case; this is a coarser backstop against a
// pathological chain across many distinct tool names.
const maxNonStreamingToolRounds = 8

// errUnspeakableReply stops a reply stream at a sentence that must not be spoken (unspeakableReply).
var errUnspeakableReply = errors.New("reply is not speech")

// maxChainedToolRounds is how many rounds of tool calls the model may make after the first one's
// results, on the streaming path, before it has to answer with what it has.
const maxChainedToolRounds = 4

func (ms *ManagedStream) handleNonStreamingToolCalls(ctx context.Context, gen int, userTranscript string, calls []ToolCallEventData) {
	allQuiet := len(calls) > 0
	for _, c := range calls {
		allQuiet = allQuiet && ms.orch.isQuietTool(c.Name)
	}
	if fillerPhrase := ms.toolFiller(); fillerPhrase != "" && !allQuiet {
		go func(t string) {
			sCtx, sCancel := context.WithCancel(ctx)
			defer sCancel()
			ms.speakText(sCtx, t, gen)
		}(fillerPhrase)
	}

	setIdle := func() {
		ms.mu.Lock()
		if ms.state != StateInterrupted {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
	}

	for round := 0; round < maxNonStreamingToolRounds; round++ {
		var results []toolExchange
		var resMu sync.Mutex
		var wg sync.WaitGroup

		for _, tc := range calls {
			ms.emit(ToolCall, tc)
			if !ms.session.RecordToolCall(tc.Name) {
				ms.emit(ErrorEvent, fmt.Sprintf("Tool loop detected: %s called too many times. Aborting to prevent infinite retry.", tc.Name))
				setIdle()
				return
			}
			wg.Add(1)
			go func(tcData ToolCallEventData) {
				defer wg.Done()
				result := ms.dispatchToolCall(ctx, tcData)
				resMu.Lock()
				results = append(results, toolExchange{TC: tcData, Result: result})
				resMu.Unlock()
			}(tc)
		}
		wg.Wait()

		for _, r := range results {
			ms.emit(ToolResult, map[string]interface{}{"tool_call": r.TC, "result": r.Result})
		}
		ms.recordToolExchange("", results)
		if ms.orch.endsSilently(results) {
			ms.logger.Info("Turn ends with nothing said: the agent keeps listening", "gen", gen)
			setIdle()
			return
		}

		final, err := ms.orch.GetLLMProvider().Complete(ctx, ms.session.GetContextCopy(), ms.session.GetTools())
		if err != nil {
			setIdle()
			if ctx.Err() == nil {
				ms.emit(ErrorEvent, fmt.Sprintf("LLM error after tool calls: %v", err))
			}
			return
		}
		if nextCalls, isMarker := parseToolCallMarker(final); isMarker {
			calls = nextCalls
			continue
		}

		setIdle()
		text := strings.TrimSpace(final)
		if text == "" {
			text = "Got it."
		}
		ms.session.AddMessage("assistant", text)
		ms.emitBotResponse(text)
		ms.speakResponse(ctx, text, gen)
		return
	}

	ms.emit(ErrorEvent, "Tool call chain exceeded max rounds without a final answer")
	setIdle()
}

func (ms *ManagedStream) runStreamingLLM(ctx context.Context, provider StreamingLLMProvider, gen int, userTranscript string) {
	// Per-turn reset, mirroring runLLMAndTTS's non-streaming path: these three
	// fields drive truncateSpokenContext's "was anything actually spoken"
	// decision on interrupt and must not carry a stale value across turns
	// (see the reset in runLLMAndTTS for the bug this previously caused —
	// this path never reset them at all, so spokenTextLocked in particular
	// latched true on turn one's first audio chunk and then stayed true for
	// the rest of the session, freezing spokenTextPrefix to that first turn's
	// text).
	// A fresh token sink per turn, installed on the context the provider will use. Tool chains
	// make several provider calls inside one turn and TokenUsage accumulates across them, so what
	// the turn-latency line reports is the whole turn's cost rather than the last call's.
	turnTokens := &TokenUsage{}
	ctx = WithTokenUsage(ctx, turnTokens)

	ms.mu.Lock()
	ms.spokenTextPrefix = ""
	ms.spokenTextLocked = false
	ms.responseChunksSent = 0
	ms.turnTokens = turnTokens
	ms.mu.Unlock()

	var fullText strings.Builder
	var hasToolCalls bool
	// Plus the check-in note when this is the silence nudge — see llmMessages.
	messages := ms.llmMessages(userTranscript)

	var toolResults []toolExchange
	var toolMu sync.Mutex
	// What the agent says before its tool calls is NOT recorded with them. Recording it as the content of the
	// assistant message that carries the calls (lokutor-orchestrator 5b351fb, 2026-10-15) brought back gpt-oss's
	// garbled replies after a tool: scripted clinic calls on Cerebras through this code, 5 of 23 replies after a tool
	// garbled (runs of ellipses, "Oops", its own reasoning) against 2 of 22 without it
	// (lokutor_tts pkg/api/gptoss_history_live_test.go, LIVE_SAID=on/off). Reverted the same night.

	ttsQueue := make(chan string, 16)
	ttsWg := sync.WaitGroup{}
	ttsWg.Add(1)
	// One reply id for the turn's sentences (WithReply): a provider that keeps a reply in one stream appends each to the
	// last, and is told when the turn has no more (ReplyEnder) so it frees what it held.
	replyID := newReplyID()
	go func() {
		defer ttsWg.Done()
		rctx := WithReply(ctx, replyID)
		if wholeReply {
			// The reply's sentences as one synthesis (whole_reply.go).
			ms.speakWholeReply(ctx, rctx, ttsQueue, gen)
		} else if arr, ok := ms.orch.tts.(SentenceArriver); ok && arr.ArrivalsEnabled() {
			// Mid-sentence arrivals (arrivals.go): later sentences join the stream that is speaking the reply.
			ms.speakReplyWithArrivals(ctx, rctx, arr, ttsQueue, gen)
		} else {
			first := true
			for text := range ttsQueue {
				if first {
					// A lone "Vale." opening the reply is spoken with the sentence after it (short_opener.go).
					first = false
					if joined, merged := joinShortOpener(ctx, text, ttsQueue, shortOpenerWait); merged {
						ms.logger.Info("Short opener spoken with the next sentence", "gen", gen, "opener_len", len(text), "text_len", len(joined))
						text = joined
					}
				}
				ms.speakText(rctx, text, gen)
			}
		}
		if e, ok := ms.orch.tts.(ReplyEnder); ok {
			e.EndReply(replyID)
		}
	}()

	var pendingSentence strings.Builder
	// The FIRST chunk of a response is flushed to TTS eagerly (see the flush
	// loop below) so the bot starts talking sooner: TTS time-to-first-audio
	// scales with chunk length, so a long opening sentence otherwise makes the
	// caller wait for the whole thing to synthesize before hearing anything.
	// Once the first chunk is out, later chunks flush on sentence boundaries
	// for natural prosody. Safe because the first chunk's playback time covers
	// the next chunk's synthesis, so audio stays gapless.
	// Splitting the opening chunk is OFF by default.
	//
	// It used to cut the first chunk at a clause boundary, or failing that at
	// whatever word fell before 32 characters. That buys a faster first byte
	// and pays for it with the thing people actually notice: the agent said
	// about five words, stopped dead, and resumed. Prosody is generated per
	// synthesis call, so a sentence cut in half is spoken as two sentences —
	// wrong intonation on both halves and a seam in the middle. A slightly
	// later start that sounds like a person beats an immediate start that
	// sounds broken.
	//
	// Set TTS_FIRST_CHUNK_MAX_CHARS to a positive value to bring the old
	// behaviour back; the value is the hard cap on the opening chunk.
	firstChunkDone := false
	const firstChunkClauseMin = 12 // don't flush a clause shorter than this
	firstChunkMaxChars := 0        // 0 = never split the first chunk early
	if v := os.Getenv("TTS_FIRST_CHUNK_MAX_CHARS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= firstChunkClauseMin {
			firstChunkMaxChars = n
		}
	}
	splitFirstChunk := firstChunkMaxChars > 0

	flushSentence := func() {
		s := strings.TrimSpace(pendingSentence.String())
		if s == "" {
			return
		}
		ttsQueue <- s
		pendingSentence.Reset()
	}

	var toolWg sync.WaitGroup
	// fillerWg is the platform's filler said while a tool runs ("Let me check that."), spoken on its own goroutine.
	var fillerWg sync.WaitGroup

	// Soft-timeout filler: if the LLM hasn't produced a first token within ~3s,
	// speak a short filler to avoid dead air (ElevenLabs pattern). Fires once.
	firstToken := make(chan struct{})
	var fillerSpoken atomic.Bool
	go func() {
		select {
		case <-firstToken:
			return
		case <-time.After(3 * time.Second):
			if ms.listeningTo() == nil && fillerSpoken.CompareAndSwap(false, true) {
				// In the call's language: this was English on every call, so a Spanish caller
				// waiting on a slow model heard "Hmm, let me think about that for a second."
				ms.speakText(ctx, thinkingFillerForLang(ms.session.GetCurrentLanguage()), gen)
			}
		case <-ctx.Done():
			return
		}
	}()

	// unspeakable is set when the reply turns out to be a tool call written out, or the model's
	// reasoning, instead of speech (unspeakableReply). The stream is stopped at that sentence, before
	// it is spoken, and the model asked once more: the call it meant to make was never made, and a
	// second try usually makes it. On 2026-09-29 ten of a hundred benchmark calls hit this, mostly
	// "add it to my cart", and until the speech guard callers heard "product id prod quantity one".
	tools := ms.session.GetTools()
	unspeakable := ""
	var err error
	// alreadySaid is what a stopped try had spoken before the sentence that stopped it. The caller has heard it, so
	// the next try is told (as the agent's words, at the end of its request) and continues from it instead of starting
	// the reply again: on 2026-10-15 a goodbye written with a tool call after it was spoken, stopped, and asked again
	// from scratch, so the caller heard the goodbye twice, and on another turn a goodbye and then a new appointment
	// offer. It is also part of what the reply records (below), since it was said.
	alreadySaid := ""
	var spokenThisTry []string
	// saidBeforeCalls is the model's own words before its tool calls (not the platform's filler). They are
	// spoken, so they are recorded with the calls: a model that says its goodbye, or "le reservo el viernes",
	// before calling the tool, and then sees a history without those words, said them again after the
	// result. Claude Haiku 5.5 did it in most simulated calls that ended with end_call or booked
	// (2026-11-11, lokutor_tts finance/measurements/talker_2026-11-11/). A gpt-oss provider strips them again
	// (providers/llm gptOssCallsWithoutWords): gpt-oss garbles the reply after a tool call when the
	// message carrying the calls has words (2026-10-15).
	var saidBeforeCalls strings.Builder
	// heldSentence is a finished sentence not handed to the voice yet, in a conversation with steps (SetMoveTools).
	// waiting: the caller has asked for time (GiveTime), so a silent tool's call says the agent stays quiet, and what the
	// model writes with it is a note about that ("[El cliente sigue buscando]", Claude Haiku 5.5, 3 of 160), not words.
	waiting := ms.givingTime()
	holds, heldSentence := waiting || ms.orch.hasMoveTools(), ""
	speakHeld := func() {
		if heldSentence != "" {
			ttsQueue <- heldSentence
			heldSentence = ""
		}
	}
	tryCtx := ctx
	for attempt := 1; ; attempt++ {
		unspeakable = ""
		spokenThisTry = nil
		saidBeforeCalls.Reset()
		_, err = provider.StreamComplete(tryCtx, messages, ms.toolsOffered(userTranscript),
			func(chunk string) error {
				if strings.TrimSpace(chunk) != "" {
					speakHeld()
				}
				fullText.WriteString(chunk)
				pendingSentence.WriteString(chunk)

				// Signal first token arrival (stops the filler timer)
				select {
				case firstToken <- struct{}{}:
				default:
				}

				if ms.llmEndTime.IsZero() {
					ms.llmEndTime = time.Now()
				}

				buf := pendingSentence.String()

				// Decide where to flush. Sentence-ending punctuation always flushes
				// (natural prosody). For the FIRST chunk only, also flush at a clause
				// boundary (comma/semicolon/colon) past a small minimum, and if no
				// punctuation has appeared by firstChunkMaxChars, cut at the last
				// word boundary — so the opening chunk stays short and the bot
				// starts speaking quickly instead of waiting for a whole long
				// sentence to synthesize.
				// Sentence-ending punctuation is the only boundary the synthesiser can be handed
				// without changing how the line is spoken — but only when it really ends a sentence.
				// Cutting at every '.' turned "a las 4 p.m." into three synthesis calls and "3.14"
				// into two, each paying the engine's start-up cost again (an audible gap) and each
				// too short for the language token to condition anything (an English-sounding
				// fragment mid-sentence). See sentence_boundary.go.
				flushEnd := nextFlushPoint(
					buf, false,
					splitFirstChunk && !firstChunkDone, firstChunkClauseMin,
					minSpokenSegment,
				)
				if splitFirstChunk && flushEnd < 0 && !firstChunkDone && len(buf) >= firstChunkMaxChars {
					if sp := strings.LastIndexByte(strings.TrimRight(buf[:firstChunkMaxChars], " "), ' '); sp > firstChunkClauseMin {
						flushEnd = sp + 1
					}
				}
				if flushEnd > 0 {
					seg := strings.TrimSpace(buf[:flushEnd])
					if reason := unspeakableReply(seg, tools); reason != "" && !hasToolCalls {
						unspeakable = reason
						return errUnspeakableReply
					}
					if seg != "" {
						if holds {
							heldSentence = seg
						} else {
							ttsQueue <- seg
						}
						spokenThisTry = append(spokenThisTry, seg)
						firstChunkDone = true
					}
					// Only the space before the next sentence goes. A space at the END of what is left belongs between
					// two words of that sentence, the second of which is in the next piece of the stream: trimmed, the
					// voice was handed them as one word ("¿Me " + "oye bien?" spoken as "¿Meoye bien?"). In production
					// 2 of 217 replies reached the voice one character shorter than the reply recorded (2026-12-21..23).
					rest := strings.TrimLeftFunc(buf[flushEnd:], unicode.IsSpace)
					pendingSentence.Reset()
					pendingSentence.WriteString(rest)
				}

				return nil
			},
			func(tc ToolCallEventData) error {
				// Check for infinite tool loop
				if !ms.session.RecordToolCall(tc.Name) {
					ms.emit(ErrorEvent, fmt.Sprintf("Tool loop detected: %s called too many times. Aborting to prevent infinite retry.", tc.Name))
					return fmt.Errorf("tool loop detected: %s", tc.Name)
				}

				firstCall := !hasToolCalls
				hasToolCalls = true
				ms.emit(ToolCall, tc)

				if holds && (ms.orch.isMoveTool(tc.Name) || waiting && ms.orch.isSilentTool(tc.Name)) {
					// The next step speaks: what is not being said yet is left unsaid, and out of the conversation.
					tail := strings.TrimSpace(pendingSentence.String())
					pendingSentence.Reset()
					unsaid := strings.TrimSpace(heldSentence + " " + tail)
					if unsaid != "" {
						ms.logger.Info("Words written with a move to another step left unsaid", "gen", gen, "text", ContentForLog(unsaid))
						kept := strings.TrimSpace(fullText.String())
						kept = strings.TrimSpace(strings.TrimSuffix(kept, tail))
						kept = strings.TrimSpace(strings.TrimSuffix(kept, heldSentence))
						fullText.Reset()
						fullText.WriteString(kept)
						heldSentence = ""
					}
				}
				speakHeld()

				if strings.TrimSpace(fullText.String()) != "" {
					// What the model said before the call is the acknowledgment. Its finished sentences are in the
					// TTS queue already; only the unfinished tail is left to say, through the same queue so it
					// keeps its place. This used to speak the whole of fullText again from its own goroutine, and
					// the tail a third way at the end of the turn: "Un momento, lo miro." was heard twice, a
					// goodbye before end_call twice (2026-10-16, TestPreToolWordsSpokenOnce).
					flushSentence()
					if wholeReply {
						ttsQueue <- replyFlushMark // the words before a tool call are spoken while it runs
					}
					saidBeforeCalls.WriteString(" " + strings.TrimSpace(fullText.String()))
					fullText.Reset()
				} else if firstCall && !ms.orch.isQuietTool(tc.Name) {
					// No pending text — speak a filler so there's no dead air while the tool
					// executes (Vapi/Pipecat pattern: platform speaks the acknowledgment, not
					// the LLM). Once per round: parallel calls in one round used to each speak
					// one, back to back.
					fillerPhrase := ms.toolFiller()
					if fillerPhrase != "" {
						fillerWg.Add(1)
						go func(t string) {
							defer fillerWg.Done()
							sCtx, sCancel := context.WithCancel(ctx)
							defer sCancel()
							ms.speakText(sCtx, t, gen)
						}(fillerPhrase)
					}
				}

				toolWg.Add(1)
				go func(tcData ToolCallEventData) {
					defer toolWg.Done()
					result := ms.dispatchToolCall(ctx, tcData)
					toolMu.Lock()
					toolResults = append(toolResults, toolExchange{TC: tcData, Result: result})
					toolMu.Unlock()
				}(tc)

				return nil
			},
		)
		if err == nil && unspeakable == "" && !hasToolCalls {
			// The last sentence is only whole once the stream has ended.
			unspeakable = unspeakableReply(strings.TrimSpace(pendingSentence.String()), tools)
		}
		if unspeakable == "" || ctx.Err() != nil {
			break
		}
		ms.logger.Warn("Not speaking: the model wrote its tool call or its reasoning as the reply",
			"reason", unspeakable, "attempt", attempt, "gen", gen, "text", ContentForLog(fullText.String()))
		fullText.Reset()
		pendingSentence.Reset()
		if wholeReply && len(spokenThisTry) > 0 {
			ttsQueue <- replyFlushMark // what this try had queued is spoken; the next try continues from it
		}
		if said := strings.TrimSpace(strings.Join(spokenThisTry, " ")); said != "" {
			alreadySaid = strings.TrimSpace(alreadySaid + " " + said)
			messages = append(append([]Message(nil), messages...), Message{Role: "assistant", Content: said})
		}
		if attempt == 2 {
			break
		}
		// The second try reasons at "medium", as the retry after tool calls does: asked again as it was, the model
		// writes the call out again 7 times in 9, at medium 1 in 9 (2026-10-05, tool_call_written_out_2026-10-05.json).
		tryCtx = WithReasoningEffort(ctx, "medium")
	}
	if errors.Is(err, errUnspeakableReply) {
		err = nil
	}

	toolWg.Wait()

	speakHeld()
	flushSentence()
	close(ttsQueue)
	ttsWg.Wait()
	ms.logRunOns(gen, turnTokens)

	if unspeakable != "" && !hasToolCalls && err == nil {
		// Both tries came back unspeakable: the caller hears nothing for this turn, and says so here.
		ms.logger.Warn("Turn abandoned: the model's reply was not speech twice in a row", "reason", unspeakable, "gen", gen)
		ms.mu.Lock()
		if ms.state != StateInterrupted {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
		return
	}

	if err != nil {
		ms.mu.Lock()
		if ms.state != StateInterrupted {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
		if ctx.Err() == nil {
			ms.emit(ErrorEvent, fmt.Sprintf("LLM error: %v", err))
		}
		return
	}

	response := strings.TrimSpace(fullText.String())
	if alreadySaid != "" && !hasToolCalls {
		response = strings.TrimSpace(alreadySaid + " " + response)
	}

	if !hasToolCalls {
		// If the turn was interrupted before StreamComplete unblocked (e.g. in the gap between two
		// sentences of a multi-sentence reply), fullText can still hold text streamed in after the
		// interrupt, since the provider callback isn't itself ctx-aware — so the full response must
		// not be recorded as delivered. handleInterrupt records what the caller actually heard
		// (spoken_truth.go) and can race ahead of this point; commitStreamedReply is ordered against
		// it so exactly one of them writes the reply.
		ms.commitStreamedReply(ctx, gen, response, userTranscript)
	}

	if hasToolCalls {
		for _, tr := range toolResults {
			ms.emit(ToolResult, tr)
		}
		said := strings.TrimSpace(alreadySaid + " " + saidBeforeCalls.String() + " " + response)
		ms.recordToolExchange(said, toolResults)
		// A silent tool may ask for a few words ("continue"): said with the call already, they are not asked for again.
		silent := ms.orch.endsSilently(toolResults) || said != "" && ms.orch.onlySilentTools(toolResults)
		if silent && said == "" {
			ms.logger.Info("Turn ends with nothing said: the agent keeps listening", "gen", gen, "tools", len(toolResults))
			ms.mu.Lock()
			if ms.state != StateInterrupted {
				ms.state = StateIdle
			}
			ms.updateActivity()
			ms.mu.Unlock()
			return
		}
		if said != "" && (silent || ms.orch.allFinalTools(toolResults)) {
			// The model said its words with a call that ends the turn (a goodbye with end_call): they were
			// spoken and are recorded with the call, so the turn is over (Orchestrator.SetFinalTools).
			ms.emitBotResponseWithGen(said, gen)
			ms.logger.Info("Turn ends with its final tool call: no reply asked after it", "gen", gen,
				"tools", len(toolResults))
			ms.mu.Lock()
			if ms.state != StateInterrupted {
				ms.state = StateIdle
			}
			ms.mu.Unlock()
			return
		}

		// The filler is synthesised under this turn's context, which ends when this function returns (the reply
		// after the tools runs on its own below). A tool that answers in milliseconds, as a client tool does, let it
		// return while "Let me check that" was 35 ms into synthesis: the caller heard 255 ms of it (2026-11-16).
		waitGroupFor(&fillerWg, 3*time.Second)
		toolTurnGen := gen
		go func() {
			freshCtx, c := context.WithCancel(ms.ctx)
			defer c()

			rCtx, rCancel := context.WithCancel(freshCtx)
			defer rCancel()
			// The turn's sink, so these rounds' tokens count toward the turn and a cut reply is noted.
			rCtx = WithTokenUsage(rCtx, turnTokens)
			// The turn-latency line is written at the turn's first audio, which in a tool turn is the
			// filler, before these rounds run: their tokens were in no log line (2026-10-01 audit). This
			// line carries the whole turn's total once they are done.
			defer whenTokensSettled(turnTokens, func() {
				p, c, t, ok := turnTokens.Snapshot()
				if !ok {
					p, c, t = -1, -1, -1
				}
				cache := turnTokens.Cache()
				ms.logger.Info("Turn tokens after tools", "gen", gen, "prompt_tokens", p, "completion_tokens", c,
					"total_tokens", t, "cached_tokens", cache.CachedTokens, "cache_write_tokens", cache.CacheWriteTokens,
					"cost_usd", cache.CostUSD, "answered_by", turnTokens.AnsweredBy())
			})

			ms.mu.Lock()
			// A newer turn has the floor: the caller spoke again while the tools ran. The exchange is
			// in the context already (recordToolExchange above), so the newer turn's reply can say
			// what was done; this one must not be spoken too, nor cancel the newer turn's pipeline as
			// it takes the floor. On 2026-10-01 a booking made for "la parejo" finished after the
			// caller's "sí, venga" had started its own turn, and both turns' replies were spoken
			// ("Genial, te dejo la demo…", then "Listo, te confirmo la cita…").
			if ms.payloadGen != gen {
				current := ms.payloadGen
				ms.mu.Unlock()
				ms.logger.Info("Reply after tool calls not spoken: a newer turn has the floor",
					"gen", gen, "current_gen", current)
				return
			}
			if ms.pipelineCancel != nil {
				ms.pipelineCancel()
			}
			ms.pipelineCancel = rCancel
			ms.pipelineCtx = rCtx
			ms.payloadGen++
			gen := ms.payloadGen
			ms.mu.Unlock()

			// BotThinking is emitted from inside speakText (via speakResponse at the end of this
			// goroutine), not here — see the comment on that emission for why.

			// Pass tools so the model can chain further calls. Each round's calls are recorded with
			// their results (recordToolExchange) and the model is asked again, until it answers in
			// words or maxChainedToolRounds runs out. Round two used to record only the results — a
			// tool message answering no call, which Cerebras rejects with a 400, so every later turn
			// of the call failed too and the caller heard nothing for the rest of it — and never asked
			// again, so a chained call was answered "Got it." (Full-Duplex-Bench v3, 2026-09-29).
			tools := ms.session.GetTools()
			// chain asks the model, makes the calls it asks for and asks again, until it answers in
			// words or maxChainedToolRounds runs out. It is run a second time when the first reply
			// is a tool call written out as text (below), so the second try can make the call too:
			// it used to be Complete, which reads the reply's text and drops any tool call, so a
			// retry that did what was asked came back empty and the turn was abandoned, 4 times in 5
			// on 2026-10-05.
			endedSilently := false
			chain := func(ctx context.Context) (responseText string, made int, err error) {
				for round := 1; ; round++ {
					// Read again each round: a tool of the round before may have moved the conversation to
					// a step with its own model, tools and prompt (lokutor_tts pkg/api/agent_flow.go).
					tools = ms.session.GetTools()
					sProv, streaming := ms.orch.GetLLMProvider().(StreamingLLMProvider)
					if !streaming || len(tools) == 0 {
						responseText, err = ms.orch.GetLLMProvider().Complete(ctx, withReplyNotes(ms.session.GetContextCopy(), ms.session), tools)
						return responseText, made, err
					}
					var calls []toolExchange
					responseText, err = sProv.StreamComplete(ctx, withReplyNotes(ms.session.GetContextCopy(), ms.session), tools,
						func(chunk string) error { return nil }, // text handled below
						func(tc ToolCallEventData) error {
							// The same dispatchToolCall as round one: a server handler (15 s timeout) or
							// the client's answer (10 s). Past the per-tool cap the model is told so,
							// rather than the turn failing: an error here would leave the caller silent.
							ms.emit(ToolCall, tc)
							res := `{"error": "this tool has already been called three times for this request; answer the caller with what you have"}`
							if ms.session.RecordToolCall(tc.Name) {
								res = ms.dispatchToolCall(ctx, tc)
							}
							calls = append(calls, toolExchange{TC: tc, Result: res})
							ms.emit(ToolResult, map[string]interface{}{
								"tool_call": tc,
								"result":    res,
							})
							return nil
						})
					ms.recordToolExchange("", calls)
					made += len(calls)
					if err != nil {
						return "", made, err
					}
					if endedSilently = ms.orch.endsSilently(calls); endedSilently {
						return responseText, made, nil
					}
					if len(calls) == 0 || round >= maxChainedToolRounds {
						return responseText, made, nil
					}
				}
			}
			responseText, _, err := chain(rCtx)
			if err != nil {
				if rCtx.Err() == nil {
					ms.emit(ErrorEvent, fmt.Sprintf("LLM error after tool calls: %v", err))
				}
				ms.mu.Lock()
				if ms.state != StateInterrupted {
					ms.state = StateIdle
				}
				ms.mu.Unlock()
				return
			}
			// If the response is a tool-call marker, skip speaking it (tool results
			// are handled by the chain above).
			if strings.HasPrefix(responseText, "[TOOL_CALL") {
				ms.mu.Lock()
				if ms.state != StateInterrupted {
					ms.state = StateIdle
				}
				ms.mu.Unlock()
				return
			}
			text := strings.TrimSpace(responseText)
			// The reply after a tool call is spoken whole, so it gets the check round one gives each
			// sentence (unspeakableReply): this path had none, and a tool call written out here, or
			// the model's reasoning, went straight to the caller.
			if reason := unspeakableReply(text, tools); reason != "" {
				ms.logger.Warn("Not speaking after tool calls: the model wrote a tool call or its reasoning as the reply",
					"reason", reason, "gen", gen, "text", ContentForLog(text))
				// At "medium": asked again as it was, the same model writes the call out again 7 times in 9
				// (low), and at medium 1 in 9 (a replay of a computer-control agent's calls against Cerebras,
				// 2026-10-05, finance/measurements/tool_call_written_out_2026-10-05.json). It costs about twice
				// the time to the first token, on a path that is already a second try.
				retry, made, rerr := chain(WithReasoningEffort(rCtx, "medium"))
				retry, _ = OneTurn(rCtx, retry)
				if rerr != nil || unspeakableReply(retry, tools) != "" || (strings.TrimSpace(retry) == "" && made == 0) {
					ms.logger.Warn("Turn abandoned after tool calls: the model's reply was not speech twice in a row",
						"reason", reason, "gen", gen, "retry", retry, "calls_made", made, "error", rerr)
					ms.logRunOns(gen, turnTokens)
					ms.mu.Lock()
					if ms.state != StateInterrupted {
						ms.state = StateIdle
					}
					ms.mu.Unlock()
					return
				}
				ms.logger.Info("Reply after tool calls recovered on the second try", "gen", gen, "calls_made", made)
				text = strings.TrimSpace(retry)
			}
			ms.logRunOns(gen, turnTokens)
			if text == "" && endedSilently {
				ms.logger.Info("Turn ends with nothing said: the agent keeps listening", "gen", gen)
				ms.mu.Lock()
				if ms.state != StateInterrupted {
					ms.state = StateIdle
				}
				ms.updateActivity()
				ms.mu.Unlock()
				return
			}
			if text == "" {
				// In the call's language: this was "Got it." on every call, Spanish ones included.
				text = gotItForLang(ms.session.GetCurrentLanguage())
			}

			ms.session.AddMessage("assistant", text)
			ms.emitBotResponse(text)
			// And it starts once the words before it have played: its new generation makes the client drop what
			// is still playing of the old one, so a reply ready before "Let me check that" had played out cut it.
			ms.waitPlayedOut(rCtx, toolTurnGen, 8*time.Second)
			ms.speakResponse(rCtx, text, gen)
		}()
	}
}

func (ms *ManagedStream) getState() StreamState {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.state
}

// estimateTokens approximates token count for a string (~4 chars/token on average
// for English; a reasonable proxy across languages).
func estimateTokens(s string) int {
	if s == "" {
		return 0
	}
	return len(s) / 4
}

func (ms *ManagedStream) SetClientVAD(enabled bool) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.clientVAD = enabled
	ms.logger.Info("Client VAD mode", "enabled", enabled)
}

// thinkingFillerForLang is what the agent says when the model has produced nothing after three
// seconds, so the caller does not sit in silence. (The line spoken while a tool runs is
// ms.toolFiller, tool_filler.go.)
func thinkingFillerForLang(lang Language) string {
	if latAmSpanish(lang) {
		return "Mmm, dame un momento para pensarlo."
	}
	switch lang.Base() {
	case LanguageEs:
		return "Mmm, déjame pensarlo un momento."
	case LanguageCa:
		return "Mmm, deixa'm pensar-ho un moment."
	case LanguageGl:
		return "Mmm, déixame pensalo un momento."
	case LanguageEu:
		return "Mmm, utzi pentsatzen une batez."
	case LanguageFr:
		return "Hmm, laissez-moi réfléchir un instant."
	case LanguageDe:
		return "Hmm, lassen Sie mich kurz nachdenken."
	case LanguageIt:
		return "Mmm, fammi pensare un attimo."
	case LanguagePt:
		return "Hmm, deixa-me pensar um momento."
	default:
		return "Hmm, let me think about that for a second."
	}
}

// gotItForLang is the acknowledgement said when the model answers a tool result with no words.
func gotItForLang(lang Language) string {
	if latAmSpanish(lang) {
		return "Bueno."
	}
	switch lang.Base() {
	case LanguageEs:
		return "Vale."
	case LanguageCa:
		return "D'acord."
	case LanguageGl:
		return "Vale."
	case LanguageEu:
		return "Ados."
	case LanguageFr:
		return "D'accord."
	case LanguageDe:
		return "Alles klar."
	case LanguageIt:
		return "Va bene."
	case LanguagePt:
		return "Certo."
	default:
		return "Got it."
	}
}

// jsonQuote safely quotes a string for inclusion in a JSON value, escaping any
// quotes, backslashes, and control characters so the resulting JSON is valid.
func jsonQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func (ms *ManagedStream) IsClientVAD() bool {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return ms.clientVAD
}

// waitGroupFor waits for wg, at most d.
func waitGroupFor(wg *sync.WaitGroup, d time.Duration) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
	}
}

// waitPlayedOut returns once gen's audio has played on the caller's side (the playout timeline), at most max later, or
// when ctx ends (the caller spoke and a newer turn took over).
func (ms *ManagedStream) waitPlayedOut(ctx context.Context, gen int, max time.Duration) {
	ms.mu.Lock()
	var end time.Time
	if ms.playout.gen == gen {
		end = ms.playout.end
	}
	ms.mu.Unlock()
	d := time.Until(end)
	if d <= 0 {
		return
	}
	if d > max {
		d = max
	}
	select {
	case <-time.After(d):
	case <-ctx.Done():
	}
}
