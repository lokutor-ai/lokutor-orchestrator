package orchestrator

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/lokutor-ai/lokutor-orchestrator/pkg/providers/prosody"
	"github.com/lokutor-ai/lokutor-orchestrator/pkg/turno"
)

// byteBufPool recycles byte slices to reduce GC pressure in the audio hot path.
var byteBufPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 4096)
		return &b
	},
}

func getByteBuf(size int) []byte {
	bp := byteBufPool.Get().(*[]byte)
	b := *bp
	if cap(b) < size {
		b = make([]byte, size)
	} else {
		b = b[:size]
	}
	return b
}

func putByteBuf(b []byte) {
	if cap(b) > 0 {
		b = b[:0]
		byteBufPool.Put(&b)
	}
}

type StreamState int

const (
	StateIdle StreamState = iota
	StateListening
	StateProcessing
	StateSpeaking
	StateInterrupted
)

type ManagedStream struct {
	eou     eouTracker // end-of-turn decision/outcome logging (eou_outcome.go)
	orch    *Orchestrator
	session *ConversationSession
	ctx     context.Context
	cancel  context.CancelFunc
	events  chan OrchestratorEvent
	vad     VADProvider

	// Turno dual-channel model: additive, not a replacement for VAD above.
	// Runs continuously (see turno_bargein.go: feedTurno) for two
	// purposes: (1) a VAD shadow comparison against ms.vad, logged only,
	// zero behavioral effect; (2) while a tentative barge-in is open
	// (ms.pendingBargeIn), tracks the peak bargein score for this window so
	// processUtterance can relax (never bypass) the STT MinWordsToInterrupt
	// gate when Turno corroborates a real interruption. It never
	// resolves/dismisses a barge-in on its own, and — since the AEC-Challenge
	// retrain (see types.go: TurnoBargeinAssistThreshold) — it no longer
	// confirms one unilaterally either; that decision stays with the
	// existing STT-based checks. nil when TurnoModelPath isn't configured.
	turno *turno.Runtime
	// turnoTurn is a second, independent Turno instance used ONLY to record
	// the TurnState/Horizon heads. It gates nothing; its VAD and bargein
	// outputs are discarded. See TurnoTurnModelPath for why the gating model
	// can't supply these (dead horizon head).
	turnoTurn               *turno.Runtime
	turnoBargeinAssistThr   float32
	turnoBargeinWordsRelief int
	turnoBargeinPeakScore   float32 // max bargein score seen during the current pendingBargeGen window
	turnoNearAccum          []byte  // <320-sample leftover near-channel bytes, 16kHz PCM16
	turnoVadDiagFrames      int     // frame counter gating the periodic VAD-shadow log line

	// Latest turn-completion heads, captured per frame by feedTurno and read
	// once per utterance by processUtterance's mid-thought guard. These are
	// the two heads the model computes on every frame but nothing consumed:
	// TurnState is the prosodic analogue of turnComp.IsLikelyComplete's
	// regex, and Horizon predicts end-of-turn 200/500/800ms ahead. Recorded
	// in shadow so the lexical gate can be scored against them on real
	// traffic before either is trusted to gate anything.
	turnoLastTurnState   [4]float32
	turnoLastHorizon     [3]float32
	turnoLastTurnLabel   string
	turnoTurnStateFrames int    // frames captured since the last utterance, 0 = no Turno audio seen
	farEndBuf            []byte // ring of the bot's own recent outgoing audio, resampled to 16kHz PCM16
	farEndMu             sync.Mutex

	// Acoustic-echo detection for the barge-in confirmation gate (echo_correlation.go). Separate
	// from farEndBuf above: that one is a CONSUMABLE queue Turno drains frame-by-frame
	// (takeFarEndFrame), and echo correlation needs to read the same trailing window repeatedly
	// without racing that consumption, so it keeps its own non-destructive copy fed at the same
	// call site. echoNearEndBuf accumulates near-end (caller mic) audio, 16kHz PCM16, ONLY while
	// a barge-in is tentatively pending — mirrors pendingBargeIn/pendingBargeGen's own scope,
	// reset the moment a new tentative barge-in opens so a stale window's audio can't leak into a
	// newer decision.
	echoFarEndBuf  []byte
	echoNearEndBuf []byte
	echoNearEndGen int
	echoMu         sync.Mutex
	// echoFarPending is outgoing audio not yet played, echoFarClock how far echoFarEndBuf has been
	// filled in real time (echo_correlation.go, advanceFarEndEcho).
	echoFarPending []echoFarChunk
	echoFarClock   time.Time
	// echoHeldPlayThroughAt is the onset of the barge-in for which play-through was kept going
	// because the speech matched the agent's own audio (logged once per barge-in).
	echoHeldPlayThroughAt time.Time
	// echoLoop: an echo that keeps cutting the replay of the same lost reply (echo_loop.go), under mu.
	echoLoop echoLoopState
	// resumeFromWord is the word of the cut sentence the last lost reply starts from (lostReplyLocked), under mu.
	resumeFromWord int
	// echoLagKnown / echoLagFrames: the delay at which this call's own echo was confirmed by its words and its sound
	// (settleEchoVeto), guarded by echoMu. Speech over a later reply that matches the agent's audio at that same delay
	// is judged against echoKnownLagThresholdFor, not the searched-delay bar (acousticEchoCheck).
	// echoLagProven(Frames): the same, for a match strong enough to judge on its own (echoKnownLagThresholdFor).
	echoLagProven       bool
	echoLagProvenFrames int
	echoLagKnown        bool
	echoLagFrames       int

	cmdChan       chan []byte
	interruptChan chan struct{}
	state         StreamState

	// confirmationGate: when VAD fires speech end, onVADEnd sets this field
	// to a channel. If new audio arrives in handleAudio before the channel is
	// closed (by the confirmation timer), the user resumed speaking and the
	// pending response is cancelled. Channel is nil when no gate is active.
	confirmationGate     chan struct{}
	confirmationGateOnce sync.Once

	// pendingBargeIn tracks a tentative barge-in: raw VAD fired while the bot
	// was speaking/processing, so audio delivery is already suppressed (state
	// left StateSpeaking), but the underlying TTS/LLM pipeline is deliberately
	// NOT torn down yet. Once STT confirms real speech, confirmBargeInIfPending
	// commits to the interrupt; if it turns out to be noise or too short,
	// resolvePendingBargeIn resumes playback instead of leaving dead air.
	// pendingBargeGen pins this to the response generation active when the
	// tentative mute began, so a resume/confirm can't act on a stale turn.
	pendingBargeIn  bool
	pendingBargeGen int

	// Audio produced while a TENTATIVE barge-in is muting playback.
	//
	// The design above promises that a rejected barge-in can "resume delivering
	// audio with no re-synthesis and no gap in generation". That was only ever
	// true for audio not yet generated: emitWithGen dropped every frame that
	// arrived while the stream sat in StateListening, so by the time the
	// barge-in was rejected the frames were gone and resuming produced silence.
	//
	// The synthesiser runs far faster than playback (RTF ~0.4-0.7), so a short
	// reply is generated almost entirely inside the tentative window — measured
	// on production, a 1.88s reply was produced and discarded in full while a
	// spurious VAD start held the gate shut. The caller got a turn with a
	// transcript, a "speaking" status, a healthy [versa] synthesis line and no
	// audio whatsoever.
	//
	// So a tentative mute now holds frames rather than dropping them. Rejecting
	// the barge-in flushes them and playback really does resume; confirming it
	// discards them, which is what a real interruption wants anyway.
	heldAudio      [][]byte
	heldAudioGen   int
	heldAudioBytes int

	userAudio []byte

	userSpeakingSince time.Time
	userSpeechEnd     time.Time

	vadSpeaking bool
	// speechHeld: the voice vadSpeaking reports is held back as background (background_speech.go), so it is not the
	// caller speaking. Always false with Config.ReplyOverBackground off. Written with vadSpeaking, in one step, under mu;
	// read through callerSpeakingLocked.
	speechHeld    bool
	vadDiagChunks int

	pipelineCancel context.CancelFunc
	// pipelineCtx is the context pipelineCancel cancels. A multi-sentence
	// response is synthesized one speakText() call per sentence, and each
	// call resets ms.state to StateIdle on its own completion — so between
	// sentences, ms.state genuinely reads Idle even though the turn as a
	// whole is still in flight. pipelineCtx stays un-Done for the entire
	// turn (every entry point that sets pipelineCancel also defers its
	// cancel, firing only on real interruption or the turn's true, final
	// completion), so checking pipelineCtx.Err() is the reliable "is a turn
	// actually still active" signal — unlike ms.state, it isn't blind to the
	// gaps between sentences. See handleInterrupt.
	pipelineCtx context.Context
	ttsCancel   context.CancelFunc

	payloadGen int

	logger Logger

	prosody     *prosody.AdaptiveProcessor
	userProfile *prosody.UserSpeechProfile
	turnComp    *TurnCompletionAnalyzer
	bc          backchannelState // listener sounds at the caller's pauses (backchannel.go), when Config.Backchannels
	// backchannelEnd is when the last backchannel finishes playing (ms.mu): a reply's audio is scheduled after it.
	backchannelEnd time.Time
	// bcShadow is the learned backchannel predictor run in shadow (backchannel_shadow.go), or nil.
	bcShadow *bcShadow

	playbackRate    int
	inputSampleRate int
	// isClosed and eventsMu guard ms.events: isClosed is atomic so any hot
	// path can check it cheaply, and eventsMu (deliberately separate from the
	// general-purpose mu below, which is contended by most of the pipeline)
	// serializes the isClosed-recheck-then-send in emit/emitBackchannel/
	// drainAudioChunks against Close()'s close(ms.events) — without that,
	// a goroutine can read isClosed as false, get pre-empted, and send on
	// ms.events after Close() has already closed it (send-on-closed-channel).
	isClosed  atomic.Bool
	eventsMu  sync.Mutex
	closeOnce sync.Once

	sttStartTime time.Time
	sttEndTime   time.Time
	// sttSpeculative records whether this turn's transcript came from the
	// pass launched during the VAD hangover rather than a blocking call after
	// it. Logged per turn so the win is visible and a regression in the accept
	// rate is noticeable.
	sttSpeculative bool
	specSTT        specSTT
	// bg is the background speech guard (background_speech.go): the caller's level and the segment in progress.
	bg backgroundGuard
	// unconfirmed is the evidence of speech-level caller audio the VAD did not confirm (unconfirmed_speech.go).
	unconfirmed unconfirmedSpeech
	// shortReply follows a one-word reply too short for the VAD's onset (short_reply_recovery.go).
	shortReply shortReplyTracker
	// lastVoicedAt is the last frame on which the VAD saw speech. The VAD
	// hangover sits between this and userSpeechEnd.
	lastVoicedAt time.Time
	// discardedMs accumulates time spent on responses that were generated and
	// then thrown away this turn — the barge-in discard path. Without it that
	// work landed in unaccounted_ms and looked like an unexplained stall: one
	// turn reported 3966ms with 3002ms unaccounted, which was not a wait at
	// all but a response binned and redone.
	discardedMs int64
	// discardStart marks when the work that is about to be discarded began.
	discardStart time.Time
	// Sub-stages of turn_gate_ms (sttEnd -> llmStart). That span measured 10-12
	// SECONDS on two turns of a live call while every component in it is
	// individually bounded — the confirmation gate at 350ms, the speculative
	// await at 4s, RAG async, telemetry non-blocking. Guessing which one is
	// lying is exactly what this log line exists to stop, so the span is split
	// until it accounts for itself.
	confirmWaitMs int64
	// joinWaitMs is how long this turn waited on the joint transcription of a carried fragment and its
	// continuation (mergeCarry). It was the unnamed bulk of gate_other_ms under load (2026-09-29).
	joinWaitMs  int64
	specAwaitMs int64
	// specOutcome is why this turn did or did not use a speculative reply ("used", "stream", "tool_round", or a
	// miss: "not_started", "cancelled", "caller_went_on", "words_differ", "too_late", "failed", "empty_reply",
	// "not_speech", "director_changed", "stale_knowledge", "off"), logged on the turn latency line as spec_outcome
	// (speculation_outcome.go). specRunsSeen is the speculator's run count when the last turn decided, so a turn can
	// tell "no guess was ever started" from "a guess was started and then cancelled".
	specOutcome  string
	specRunsSeen int
	// shortAsides are words said over the agent that did not interrupt it, waiting for the caller's next turn
	// (Config.KeepShortBargeIns, short_asides.go).
	shortAsides []string
	// Checkpoints across the sttEnd -> llmStart span, so a large value points
	// at a line rather than a region. Measured in ms from sttEndTime.
	ckShadowMs int64 // through the noise checks and the Turno shadow block
	ckGateMs   int64 // through the confirmation gate
	ckBargeMs  int64 // through the echo check and barge-in resolution
	ckCacheMs  int64 // through RAG injection (the name is from the response cache, removed 2026-11-12)
	// The last two checkpoints, added after a 25-SECOND turn on a live Catalan call whose
	// turn_gate_ms was 25,264 with every existing checkpoint reading 0 and gate_other_ms carrying
	// the whole span. Four checkpoints at zero and a twenty-five second gate means the stall lives
	// AFTER the last of them, in the one stretch nothing measured — which is precisely the "large
	// value points at a region rather than a line" failure the checkpoints above were added to end.
	ckPreLLMMs int64 // sttEnd -> entering runLLMAndTTS (everything after the cache checkpoint)
	ckLockMs   int64 // time spent waiting for ms.mu INSIDE runLLMAndTTS, which the emit path also holds
	// specAwaitMs was proven bounded (~350ms cap) by production data, yet ckPreLLMMs still read
	// 11-25 SECONDS on turns that took the speculative-miss path — the exact same "large value, no
	// individual checkpoint explains it" shape as the incident above, one layer deeper. Everything
	// between Await returning and trySpeculativeResponse's `return false` (Cancel(), a nil-op
	// prerender.discard() with SPECULATIVE_PRERENDER off) was unmeasured, so it was next in line to
	// be blamed for a stall nobody could otherwise place. This checkpoint exists to prove or clear it
	// rather than guess.
	specMissTailMs int64
	// specMissTailMs cleared its own span (Cancel/discard) as the cause on live production turns
	// that still read ck_pre_llm_ms in the 13-17 SECOND range with ckCacheMs, specAwaitMs and
	// ckLockMs all reading zero — the same shape one layer deeper again. The one remaining
	// unmeasured stretch is the call itself: everything between ckCacheMs being set and
	// trySpeculativeResponse's own first line running, which is ordinary function-call overhead on
	// a healthy scheduler and should read near-zero. If it doesn't, the stall is goroutine
	// scheduling (GC pause, CPU throttling) rather than anything this package's own logic is doing
	// — a different class of problem with a different fix.
	ckEnterSpecMs int64
	// farewellNote is what Farewell told the model (the reason the call is ending).
	farewellNote string
	// hostNoteInstruction is what HostNote asked the model to do now (host_note.go).
	hostNoteInstruction string
	// held is set while the host has the caller on hold (Hold): their audio is dropped before the VAD
	// and the silence check-in waits. heldDropped counts the chunks dropped, logged when the hold ends.
	held        atomic.Bool
	heldDropped atomic.Int64
	// responseTrigger is what started the response now being generated: "" for a caller's turn,
	// or the bot-initiated reason ("opening", "silence_timeout"). A bot-initiated response has no
	// caller turn behind it, so every caller-anchored clock above still holds the LAST caller turn's
	// values — which is how the silence nudge came to be logged as a turn with a 10-25 SECOND
	// ck_pre_llm_ms and every checkpoint at zero. See logBotInitiatedLatency.
	responseTrigger string
	// checkInGen is the last reply that was a silence check-in. responseTrigger cannot say it once the caller has
	// spoken: the end of their speech clears it, before the utterance is judged (short_replies.go).
	checkInGen int
	// lastDropLogGen rate-limits the dropped-audio warning to one line per
	// response rather than one per frame.
	lastDropLogGen int
	// One "channel full" line per generation, same rate-limiting rationale as
	// lastDropLogGen above.
	lastFullLogGen int
	// One "holding" line per generation, same rate-limiting as the two above.
	lastHeldLogGen int
	// Token counts for the turn in flight, accumulated across every provider call the turn makes
	// (a tool chain is more than one). Read by the turn-latency logger; see token_usage.go for why
	// this is a per-turn sink rather than a field on the provider.
	turnTokens *TokenUsage
	// specToolRound is a speculative reply that called tools, matched to the confirmed transcript and handed to
	// runLLMAndTTS to replay as the turn's first round (trySpeculativeResponse, replayedRound).
	specToolRound *specToolRound
	// specStreamRound is a speculative run's live stream, taken over for the turn (TakeStream, streamedRound).
	specStreamRound *specStreamRound
	// primedLen is how much of speechAudioBuf the STT provider was last primed with; priming says a prime is running
	// (stt_prime.go).
	primedLen int
	priming   bool
	// specKnowledge is the knowledge-base retrieval the speculative seed made for its words (seedKnowledge), reused
	// by injectRagContext when the turn's transcript is the same.
	specKnowledge *seedKnowledge
	// knowledgeFromSeed says this turn's passage is the speculative seed's, so a guess made on it may be used.
	knowledgeFromSeed bool
	llmStartTime      time.Time
	llmEndTime        time.Time
	ttsStartTime      time.Time
	ttsFirstChunkTime time.Time
	// Audio for the opening segment, rendered during the hangover. See prerender.go.
	prerender prerendered
	// wantVisemes: the client asked for mouth shapes (SetVisemes); each spoken segment's are emitted as a Visemes
	// event, timed from the reply's first sample, when the TTS provider can time them.
	wantVisemes      atomic.Bool
	ttsEndTime       time.Time
	botSpeakStart    time.Time
	lastAudioSentAt  time.Time
	lastNoSpeechProb float64
	lastActivityAt   time.Time
	// turnAudioBytes accumulates PCM16 bytes sent across every speakText call of the CURRENT turn
	// (reset alongside ttsFirstChunkTime/ttsStartTime — see those comments). It exists so
	// lastActivityAt can be set to when the client will actually FINISH PLAYING what was just sent,
	// not to the moment the server finished generating and sending it — see the comment on its use
	// at the end of speakText for the incident this closes.
	turnAudioBytes int64
	// segIdx counts the segments spoken in the current turn and segPrevTrailMs is the previous segment's trailing silence (tts_segment log).
	segIdx         int
	segPrevTrailMs int64

	// silenceNudgeSent gates monitorInactivity's silence-timeout reprompt to
	// at most once per idle stretch — it used to have no such gate and would
	// refire every ~10s indefinitely while the user stayed silent, each time
	// asking the LLM for a fresh paraphrase of "are you there", producing an
	// unbounded loop of slightly-reworded nudges instead of one prompt
	// followed by real silence. Cleared the moment real speech starts again
	// (onVADStart), so a later genuine silence still gets its own one nudge.
	silenceNudgeSent bool

	// silenceCheckIns counts the check-ins of the current idle stretch, and silenceEnded says the host was told that the
	// last of them went unanswered (Config.SilenceCheckIns, Config.OnSilence). Cleared with silenceNudgeSent.
	silenceCheckIns int
	silenceEnded    bool
	// silenceBefore is that state as it stood when a sound began that has not yet been taken as the caller speaking
	// (silence_stretch.go); checkInsUnanswered counts the check-ins since the caller's last turn; callClosing says the
	// host is ending the call, so nobody is checked on any more (Closing).
	silenceBefore      *silenceStretch
	checkInsUnanswered int
	callClosing        bool

	// What the agent has said, in this call, each time the caller spoke and no words of it arrived (not_heard.go):
	// notHeardSaid its own lines, oldest first; notHeardInRow how many of them since a turn of the caller's was last
	// understood; notHeardFor how long the caller spoke the time being asked about now.
	notHeardSaid  []string
	notHeardInRow int
	notHeardFor   time.Duration

	// notice is the recording notice's own account (recording_notice.go). playoutStoppedGen is the newest generation
	// whose audio an interruption stopped: audio of an older generation than the current one, not stopped, is still
	// playing while the timeline says so (takeFloor).
	notice            recordingNotice
	playoutStoppedGen int

	// listening is what the host has the stream wait for (Listen, listening.go); listeningGen the generation it was set in.
	listening    *Listening
	listeningGen int
	// givenTime is how long the caller asked to be left in peace (GiveTime, give_time.go); givenTimeTurns: the caller's turns since they asked.
	givenTime      time.Duration
	givenTimeTurns int
	dirRun         *directorRun     // the turn director's answer about the latest words (turn_director.go)
	reaskSeed      *reaskSeed       // what the latest hangover guess was asked with, to ask it again from another step
	candidates     []*stepCandidate // guesses asked as the director's likeliest moves would leave the call (turn_director.go)
	// reaskKind and reaskEarlyMs are how this turn's reply was asked again after the director ("" none, "late" after
	// the turn was committed, "early" before it and used, "early_discarded"), and how much sooner it started (turn latency).
	reaskKind    string
	reaskEarlyMs int64
	dictRun      *dictationRun // the dictation judge's answer about the latest words (dictation_judge.go)

	// realUtteranceStarted is set the moment the caller's own audio produces a
	// real utterance worth processing (onVADEnd, before the noise/empty-transcript
	// checks) and never cleared. It exists because FirstSpeakerBot's own opening
	// (types.go's resolveOpening/OpeningTrigger) runs on a goroutine of its own,
	// independent of the normal onVADEnd -> processUtterance pipeline, with its
	// own LLM call when no verbatim OpeningMessage is configured. A caller who
	// starts talking before that goroutine's LLM call returns is not talking over
	// nothing: the opening's own runLLMAndTTS call is still in flight, and it
	// finishing later allocates its own generation and calls speakText same as
	// any real turn -- speakText's existing discard check only catches "the user
	// is talking RIGHT NOW", not "a real turn already superseded this one", so a
	// generic, stale opening (or worse, its OpeningTrigger's own LLM answering a
	// user-role message that was never a caller) could still play, sometimes
	// finishing before the caller's real answer even started, making the bot
	// sound like it answers, restarts, and answers again for one utterance. This
	// flag lets the opening goroutine bail before ever calling speakText once a
	// real utterance exists, whatever the caller said and whatever language.
	realUtteranceStarted bool

	// Spoken-truth context tracking: the last assistant response and how much
	// of it was actually synthesized/played before an interruption. On interrupt,
	// the context is truncated to only what the user heard (Pipecat/OpenAI pattern).
	lastResponseText   string
	spokenTextPrefix   string
	spokenTextLocked   bool
	responseChunksSent int

	// Spoken truth (spoken_truth.go). playout is the caller's playout clock for the current reply,
	// fed where audio actually leaves for the transport (emitWithGen); curSeg is the speakText call
	// whose audio is going out; onset is what the caller had heard when they last started speaking
	// over a reply; lastReply is the text last sent as a BotResponse and for which generation.
	// mergeOnConfirm tells handleInterrupt the caller's words are being merged into their previous
	// turn, so the cut-off reply is dropped rather than truncated. truthAppliedGen is the generation
	// whose heard text has been written to context; replyCommitMu orders that write against the
	// streaming path's own commit of the reply. lastUtt / carry are the utterances a continuation is
	// transcribed together with (see processUtterance).
	playout playoutTimeline
	// pausesOnBargeIn: the transport pauses its playback queue when the caller starts speaking
	// and resumes it on BotResumed, rather than discarding it (SetTransportPausesOnBargeIn).
	pausesOnBargeIn bool
	// playsThroughBargeIn: the transport keeps playing through a tentative barge-in and stops only
	// when told — StopPlayback or Interrupted (SetTransportPlaysThroughBargeIn).
	playsThroughBargeIn bool
	// ducksOnBargeIn: the transport keeps playing, lower, through a tentative barge-in, holds its queue when told
	// (HoldPlayback), plays on at full level on BotResumed and discards on Interrupted (SetTransportDucksOnBargeIn).
	ducksOnBargeIn bool
	// inflightUtterances counts processUtterance calls running (incremented in onVADEnd, before the
	// goroutine starts). A rejected utterance uses it to tell whether StateProcessing is its own.
	inflightUtterances int
	curSeg             segmentRef
	segSeq             int
	// echoReplyGen / echoReplyText: every sentence of the current reply begun so far, for the text echo check.
	// lastResponseText is the sentence being synthesised, which runs ahead of what is playing while the echo
	// arrives behind it, so an echo of the sentence before ("Hey there." over "What are you building today?")
	// never matched it.
	echoReplyGen    int
	echoReplyText   string
	onset           heardSnapshot
	lastReply       replyRecord
	mergeOnConfirm  bool
	truthAppliedGen int
	replyCommitMu   sync.Mutex
	// resumeDiscardGen is the last generation speakText abandoned a sentence of because the caller
	// had started speaking again before it played. With no audio of that generation ever sent, the
	// reply was never heard and must not be recorded as said — see replyUnheardLocked.
	resumeDiscardGen int
	lastUtt          *committedUtterance
	carry            *committedUtterance

	// Post-interrupt backoff: block bot output for a short window after a
	// barge-in so it doesn't talk over the user (Vapi backoffSeconds pattern).
	interruptedAt time.Time

	// Client-side VAD support
	controlChan chan []byte
	clientVAD   bool

	// Speculative LLM execution during speech
	speculator     *SpeculativeExecutor
	lastSpecAt     time.Time
	speechAudioBuf []byte

	// Fast pause-trigger for speculation: independent of, and much quicker
	// than, the main VAD's hangover (which deliberately holds "still
	// speaking" through brief gaps). lastRawEnergyAt is stamped on every
	// chunk whose raw PCM RMS crosses pauseEnergyThreshold, regardless of
	// what the hangover-smoothed VAD currently reports; once ~100ms passes
	// with no such chunk, mid-utterance, that's this stream's guess that
	// the user might be done — worth a speculative shot even though the
	// real VAD won't confirm anything for a few hundred more ms.
	// specTriggeredForRun avoids re-firing every chunk through the same
	// quiet stretch; cleared the moment energy resumes, so a later pause
	// in the same utterance gets its own attempt.
	lastRawEnergyAt     time.Time
	specTriggeredForRun bool

	// preSpeechBuf stores the last ~300ms of audio and the current chunk unconditionally, updated BEFORE VAD.
	// Used in onVADStart to prepend speech onset that VAD's confirmation window missed.
	preSpeechBuf *bytes.Buffer
	// leadInExclude is how many bytes at the end of preSpeechBuf onVADStart leaves out of the lead-in: the chunk
	// the VAD confirmed speech on, which the speech buffers already hold. Set only around that call.
	leadInExclude int
	// speechLeadIn is the copy of preSpeechBuf onVADStart prepended to userAudio for the utterance
	// in progress. The speculative transcription snapshots speechAudioBuf, which never had it, so
	// it has to be added back there — see maybeSpeculateSTT.
	speechLeadIn []byte

	// Streaming STT: process audio incrementally instead of full buffer
	sttChan       chan []byte
	sttResultChan chan string
	sttStarted    bool
	sttAudioChan  chan<- []byte

	// transportReady is closed by the embedding transport (web WS handler,
	// Telnyx/Twilio media handler) the moment it can deliver bot audio —
	// e.g. once the stream ID is known. The FirstSpeakerBot greeting waits
	// on this gate instead of a fixed sleep: no dead air when the
	// transport is already up, no dropped greeting audio when it isn't.
	transportReadyMu sync.Once
	transportReady   chan struct{}

	// Adaptive pacing
	speakingRateWindow []float64

	// Utterance sequence counter: incremented on each VADSpeechEnd.
	// Used to skip LLM for older utterances when consecutive speech arrives,
	// so the newest utterance's LLM call sees all accumulated context.
	utteranceSeq int

	// Bot speech deduplication: tracks the generation of the last BotSpeaking emission
	// to prevent emitting the same event multiple times for a single generation.
	lastBotSpeakGen int

	// ttsMu serializes TTS operations within this session to prevent concurrent
	// WS frame corruption when multiple sentences are queued for synthesis.
	// Deepgram WS is not thread-safe, so we ensure only one StreamSynthesize
	// call at a time per session.
	ttsMu sync.Mutex

	// Client-side tool calls: map of callID -> result channels
	clientToolResults map[string]chan string
	// earlyToolResults holds a result submitted before its waiter registered (see SubmitToolResult).
	earlyToolResults    map[string]string
	clientToolResultsMu sync.Mutex

	// fillers rotates the line spoken while a tool runs (tool_filler.go).
	fillers fillerRotation

	mu sync.Mutex
}

func NewManagedStream(ctx context.Context, o *Orchestrator, session *ConversationSession) *ManagedStream {
	// The conversation's token meter (session_meter.go): the host's, when it installed one on ctx to
	// read the bill from, or a new one.
	meter := SessionMeterFrom(ctx)
	if meter == nil {
		meter = NewSessionMeter()
		ctx = WithSessionMeter(ctx, meter)
	}
	mCtx, mCancel := context.WithCancel(ctx)

	cfg := DefaultConfig()
	if o != nil {
		cfg = o.GetConfig()
	}

	var streamVAD VADProvider
	if o != nil && o.vad != nil {
		streamVAD = o.vad.Clone()
	}

	logger := o.logger
	if logger == nil {
		logger = &NoOpLogger{}
	}

	// Every call's session folds its history rather than losing it (context_budget.go), however the
	// session was built.
	if session != nil && o != nil {
		session.mu.Lock()
		if session.summarizer == nil {
			session.summarizer, session.foldLogger = o.summarizeHistory, o.logger
		}
		session.tokenMeter = meter
		session.mu.Unlock()
	}
	ms := &ManagedStream{
		orch:              o,
		session:           session,
		lastReply:         replyRecord{gen: -1},
		truthAppliedGen:   -1,
		playoutStoppedGen: -1,
		ctx:               mCtx,
		cancel:            mCancel,
		events:            make(chan OrchestratorEvent, 1024),
		cmdChan:           make(chan []byte, 512),
		interruptChan:     make(chan struct{}, 1),
		transportReady:    make(chan struct{}),
		vad:               streamVAD,
		playbackRate:      44100,
		inputSampleRate:   cfg.SampleRate,
		turnComp:          NewTurnCompletionAnalyzer(),
		userProfile:       prosody.NewUserSpeechProfile(),
		prosody: func() *prosody.AdaptiveProcessor {
			c := prosody.DefaultConfig()
			c.ThinkerMode = true
			c.EmphasisLevel = 0.6
			return prosody.NewAdaptiveProcessor(c)
		}(),
		logger:             logger,
		lastActivityAt:     time.Now(),
		controlChan:        make(chan []byte, 64),
		clientVAD:          cfg.ClientVAD,
		speculator:         NewSpeculativeExecutor(cfg.SpeculativeIntervalMs),
		speechAudioBuf:     make([]byte, 0, 44100),
		speakingRateWindow: make([]float64, 0, 20),
		preSpeechBuf:       bytes.NewBuffer(make([]byte, 0, 300*cfg.SampleRate*2/1000)),
		clientToolResults:  make(map[string]chan string),
		earlyToolResults:   make(map[string]string),
	}

	// Initialize Turno if configured. This is additive: VAD shadow
	// logging never affects behavior, and the barge-in assist only ever
	// relaxes a gate the STT-confirmation path would reach anyway — so a
	// load failure just leaves both disabled (logged, not fatal).
	ms.speculator.SetReplyNotes(ms.session.ReplyNotes) // the turn's notes on its guesses too (language_note.go)
	ms.startBackchannelShadow(cfg)
	if cfg.TurnoModelPath != "" {
		if _, err := os.Stat(cfg.TurnoModelPath); err == nil {
			g, err := turno.NewRuntime(cfg.TurnoModelPath)
			if err != nil {
				logger.Warn("failed to load Turno model, disabled", "error", err)
			} else {
				ms.turno = g
				ms.turnoBargeinAssistThr = cfg.TurnoBargeinAssistThreshold
				ms.turnoBargeinWordsRelief = cfg.TurnoBargeinAssistWordsRelief
				logger.Info("Turno loaded (VAD shadow + barge-in assist)", "model", cfg.TurnoModelPath)
			}
		} else {
			logger.Warn("Turno model file not found, disabled", "path", cfg.TurnoModelPath)
		}
	}

	// Second Turno instance for the turn-completion shadow only. Loaded
	// independently of the gating instance above and never consulted by any
	// gate — if this fails, ms.turnoTurn stays nil and the only consequence
	// is that the shadow log line is absent.
	if cfg.TurnoTurnModelPath != "" && ms.turno != nil {
		if _, err := os.Stat(cfg.TurnoTurnModelPath); err == nil {
			g, err := turno.NewRuntime(cfg.TurnoTurnModelPath)
			if err != nil {
				logger.Warn("failed to load Turno turn-completion model, shadow disabled", "error", err)
			} else {
				ms.turnoTurn = g
				logger.Info("Turno turn-completion shadow loaded (TurnState/Horizon only)",
					"model", cfg.TurnoTurnModelPath)
			}
		} else {
			logger.Warn("Turno turn-completion model not found, shadow disabled",
				"path", cfg.TurnoTurnModelPath)
		}
	}

	if cfg.SpeculativeLLM && ms.speculator != nil {
		ms.speculator.SetOnPartial(func(partial string) {
			ms.emit(TranscriptPartial, partial)
		})
		// Every run is paid for, used or not: log what each cost so speculation's share of the
		// language-model bill is measured (it was neither counted nor priced until 2026-10-01).
		ms.speculator.SetOnFinish(func(r SpeculativeRun) {
			p, c, _, ok := r.Tokens.Snapshot()
			if !ok {
				p, c = -1, -1
			}
			cache := r.Tokens.Cache()
			attempt, firstMs := r.Tokens.FirstOutput()
			ms.logger.Info("Speculative LLM run", "run", r.ID, "source", r.Source, "outcome", r.Outcome, "ms", r.Ms,
				"prompt_tokens", p, "completion_tokens", c, "cached_tokens", cache.CachedTokens,
				"cache_write_tokens", cache.CacheWriteTokens, "cost_usd", cache.CostUSD,
				"answered_by", r.Tokens.AnsweredBy(), "upstream", r.Tokens.Upstream(),
				// Which place of the chain produced the first output (0 the talker, 1 its hedge on the next host, from
				// the last resort's place on another model) and how long after the request; -1 = not streamed.
				"attempt", attempt, "first_token_ms", firstMs, "transcript_chars", len(r.Transcript))
		})
		if cfg.SpeculativePrerender {
			// Render the opening segment's audio as soon as the speculative reply exists, which is
			// inside the VAD hangover — so on a hit there is nothing left to synthesise when the
			// turn is confirmed. See prerender.go.
			ms.speculator.SetOnResponse(ms.prerenderFirstSegment)
		}
	}

	ms.armRecordingNotice()
	go ms.audioProcessor()
	go ms.monitorInactivity()

	if o != nil && o.conf().FirstSpeaker == FirstSpeakerBot {
		// Signal-driven wait: fire as soon as the transport can deliver audio.
		go func() {
			if ms.waitTransportReady(3*time.Second) != nil || ms.ctx.Err() != nil {
				return
			}

			// See the realUtteranceStarted field comment: a caller who starts
			// talking during the transport wait (or during the scripted opening's
			// own LLM call below, for the no-verbatim-opening case) has already
			// made the call's real first turn. Speaking a scripted or freshly
			// LLM-generated opening on top of that is not a greeting any more,
			// it is a second, unrelated reply racing the caller's own answer --
			// checked immediately before every place this goroutine would
			// otherwise call speakText or runLLMAndTTS, so the window a real
			// turn can be missed in is the gap between the check and the call,
			// not the (up to several second) wait or LLM round-trip before it.
			realTurn := func() bool {
				ms.mu.Lock()
				defer ms.mu.Unlock()
				return ms.realUtteranceStarted
			}
			if wait := o.conf().OpeningWait; wait > 0 {
				// The person who picked up speaks first (opening_wait.go): their words are the first turn, and the opening is
				// only said when they say nothing. A recorded call waits as any other (it used to speak at once, over
				// their "hello?"): the notice is the head of whatever the agent says first (recording_notice.go).
				if ms.waitForFirstWords(wait) {
					return
				}
				realTurn = ms.openingPreempted
			}
			if realTurn() {
				return
			}

			// A configured opening is spoken verbatim, with no LLM call: the
			// caller hears exactly what was set, and the call starts a full
			// LLM round-trip sooner.
			msg, instr := resolveOpening(*o.conf())
			if msg != "" {
				if realTurn() {
					return
				}
				ms.mu.Lock()
				ms.state = StateSpeaking
				gen := ms.payloadGen
				ms.mu.Unlock()
				said := msg
				// The recording notice comes first, as a segment of its own (speakText says it: recording_notice.go).
				if notice := strings.TrimSpace(o.conf().RecordingNotice); notice != "" && o.conf().RecordingNoticeNatural {
					// Inside the opening, after its first sentence (recording_notice_natural.go).
					ms.mu.Lock()
					said = ms.replyWithNoticeLocked(gen, msg)
					ms.mu.Unlock()
				} else if notice != "" {
					said = notice + " " + msg
				}
				ms.session.AddMessage("assistant", said)
				// Announced like any other reply. It was not: the page's captions and every stored transcript had a
				// fixed opening only when the caller cut it (the interruption wrote what was heard), never when it was
				// said whole.
				ms.emitBotResponseWithGen(said, gen)
				ms.speakText(ms.ctx, msg, gen)
				ms.withdrawUnsaidOpening(gen, said)
				return
			}

			// No verbatim opening: the model makes it. The recording notice (if any) is the head of that reply's own
			// generation, said before the model is asked so it plays while the opening is made (runLLMAndTTS). It was
			// generation 0 with the opening generation 1: the opening's generation was then current while the notice
			// was still playing, and nothing that checks speech over a reply looked at the notice (recording_notice.go).
			if realTurn() {
				return
			}
			if notice := strings.TrimSpace(o.conf().RecordingNotice); notice != "" && !o.conf().RecordingNoticeNatural {
				ms.session.AddMessage("assistant", notice)
			}
			ms.session.mu.RLock()
			lang := ms.session.CurrentLanguage
			ms.session.mu.RUnlock()
			ms.session.AddMessage("user", openingInstructionFor(instr, lang))
			ms.runLLMAndTTS(ms.ctx, "")
			// On a recorded call the opening is made while the notice plays, seconds in which any sound on the line
			// cancels it. When that sound was not the caller, it is made again (recording_notice.go).
			for remake := 1; strings.TrimSpace(o.conf().RecordingNotice) != "" && ms.openingLostToNothing(); remake++ {
				if remake > openingRemakes {
					ms.logger.Warn("Opening not said: cancelled by sounds that were not the caller, and not made again", "remakes", openingRemakes)
					break
				}
				ms.logger.Info("Opening cancelled by a sound that was not the caller: making it again", "remake", remake)
				ms.runLLMAndTTS(ms.ctx, "")
			}
		}()
	}

	return ms
}

// SetPlaybackRate configures the playback sample rate used for frame sizing.
// Must be called before audio processing begins (before audioProcessor goroutine).
func (ms *ManagedStream) SetPlaybackRate(rate int) {
	ms.playbackRate = rate
}

// NotifyTransportReady signals that the embedding transport can now deliver
// bot audio (stream ID known). Closes the gate exactly once; safe to call
// multiple times. Transports that are ready immediately (e.g. web
// WebSocket speakers) should call this as soon as the session is wired.
func (ms *ManagedStream) NotifyTransportReady() {
	ms.transportReadyMu.Do(func() {
		close(ms.transportReady)
	})
}

// waitTransportReady blocks until the transport signals readiness. The
// fallback timeout prevents an indefinite hang if the transport never
// signals; the greeting then proceeds and risks dropping its first chunks
// (same behavior as the old fixed-sleep path, but only in the failure case).
func (ms *ManagedStream) waitTransportReady(timeout time.Duration) error {
	select {
	case <-ms.transportReady:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("transport not ready after %v", timeout)
	case <-ms.ctx.Done():
		return ms.ctx.Err()
	}
}

func (ms *ManagedStream) audioProcessor() {
	for {
		select {
		case <-ms.ctx.Done():
			return
		case <-ms.interruptChan:
			ms.handleInterrupt()
		case chunk := <-ms.cmdChan:
			func() {
				defer func() {
					if r := recover(); r != nil {
						ms.logger.Error("audioProcessor: recovered panic in handleAudio", "panic", r)
					}
				}()
				ms.handleAudio(chunk)
			}()
		case ctrl := <-ms.controlChan:
			func() {
				defer func() {
					if r := recover(); r != nil {
						ms.logger.Error("audioProcessor: recovered panic in handleControl", "panic", r)
					}
				}()
				ms.handleControl(ctrl)
			}()
		}
	}
}

// closeConfirmationGateIfOpen signals the confirmation gate: the caller has
// just been confirmed as actually SPEAKING (not merely "some audio chunk
// arrived" — silence-period packets flow continuously over the media stream
// too) during the post-speech-end window. This tells onVADEnd the user
// resumed and the pending response should be cancelled. Must only be called
// once a chunk has been VAD-confirmed as speech, never unconditionally
// on every incoming chunk — doing so made the gate close on essentially the
// very next packet regardless of silence, defeating the whole point of the
// confirmation window (see the commit that introduced this gate).
func (ms *ManagedStream) closeConfirmationGateIfOpen() {
	ms.mu.Lock()
	if ms.confirmationGate != nil {
		select {
		case <-ms.confirmationGate:
		default:
			close(ms.confirmationGate)
		}
	}
	ms.mu.Unlock()
}

func (ms *ManagedStream) handleAudio(chunk []byte) {
	// While a backchannel plays the rest of this function gets silence in place of the microphone; when its
	// window closes on a caller who is talking, their kept audio goes through first (backchannel.go).
	chunk, replay := ms.backchannelAudioIn(chunk, time.Now())
	if len(replay) > 0 {
		ms.bc.mu.Lock()
		ms.bc.replaying = true
		ms.bc.mu.Unlock()
		for _, c := range replay {
			ms.handleAudio(c)
		}
		ms.bc.mu.Lock()
		ms.bc.replaying = false
		ms.bc.mu.Unlock()
	}

	ms.mu.Lock()
	state := ms.state
	clientVAD := ms.clientVAD
	// The pre-speech buffer holds the last 300 ms before this chunk, and this chunk: when it is the one the VAD
	// confirms speech on, it goes into the speech buffers below and onVADStart leaves it out of the lead-in
	// (leadInExclude).
	ms.preSpeechBuf.Write(chunk)
	maxPreSpeech := 300*int(ms.inputSampleRate)*2/1000 + len(chunk)
	if ms.preSpeechBuf.Len() > maxPreSpeech {
		data := ms.preSpeechBuf.Bytes()
		keep := data[len(data)-maxPreSpeech:]
		ms.preSpeechBuf.Reset()
		ms.preSpeechBuf.Write(keep)
	}
	ms.mu.Unlock()

	// In client VAD mode, the client sends control frames for speech boundaries.
	// The audio processor only buffers audio.
	if clientVAD {
		isSpeaking := ms.vadSpeaking
		if isSpeaking {
			ms.closeConfirmationGateIfOpen()
			ms.userAudio = append(ms.userAudio, chunk...)
			ms.speechAudioBuf = append(ms.speechAudioBuf, chunk...)
			ms.maybePrimeSTT()
		}

		if isSpeaking {
			ms.updateActivity()
		}
		return
	}

	if ms.vad == nil {
		return
	}

	event, err := ms.vad.Process(chunk)
	if err != nil {
		ms.logger.Warn("VAD process error", "error", err)
		return
	}

	// Diagnostic: log the raw probability periodically even when no event
	// fires, so a call with zero VADSpeechStart events is distinguishable
	// between "genuinely near-zero probability the whole call" (garbled/
	// wrong-codec audio) and "probability crossed threshold briefly but
	// never sustained minSpeechFrames" — the silent VADProvider interface
	// otherwise gives no visibility into that difference.
	ms.vadDiagChunks++
	if ms.vadDiagChunks%50 == 0 {
		if p, ok := ms.vad.(interface{ LastProbability() float64 }); ok {
			ms.logger.Info("VAD diag", "lastProbability", p.LastProbability(), "chunks", ms.vadDiagChunks)
		}
	}

	isSpeaking := ms.vad.IsSpeaking()
	// Speech far quieter than the caller's own is held back from the floor (background_speech.go). Off: false, false.
	bgHeld, bgUpgrade := ms.backgroundHold(event, isSpeaking, state)
	// Both at once: a reply about to be spoken on its own goroutine must not see the voice before the verdict on it.
	heldNotCaller := bgHeld && ms.orch.conf().ReplyOverBackground
	ms.mu.Lock()
	ms.vadSpeaking, ms.speechHeld = isSpeaking, heldNotCaller
	ms.mu.Unlock()

	// Echo correlation's near-end feed runs regardless of whether Turno is loaded, same reasoning
	// as noteFarEndEcho in emitFrames — resample once, feed both.
	audioChunk16k := chunk
	if ms.inputSampleRate != 16000 {
		audioChunk16k = resampleTo16k(chunk, ms.inputSampleRate)
	}
	ms.backchannelShadowAudio(audioChunk16k, time.Now())
	ms.mu.Lock()
	pendingGenForEcho := ms.pendingBargeGen
	pendingForEcho := ms.pendingBargeIn
	echoNeeded := ms.echoReferenceNeededLocked()
	ms.mu.Unlock()
	if echoNeeded {
		ms.advanceFarEndEcho(time.Now())
		if pendingForEcho {
			ms.noteNearEndEcho(audioChunk16k, pendingGenForEcho)
		}
	}
	ms.noteUnconfirmedSpeech(audioChunk16k, isSpeaking, time.Now())
	ms.noteShortReply(chunk, audioChunk16k, isSpeaking, state, time.Now())
	if ms.turno != nil {
		ms.feedTurno(audioChunk16k)
	}

	if event != nil && (event.Type == VADSpeechStart || event.Type == VADSpeechEnd || event.Type == VADSpeechPotential) {
		ms.logger.Info("VAD event",
			"type", event.Type,
			"state", state)
	}

	if isSpeaking {
		// Background speech is not the caller resuming: a turn waiting to see if they go on keeps waiting.
		if !bgHeld {
			ms.closeConfirmationGateIfOpen()
		}
		ms.userAudio = append(ms.userAudio, chunk...)
		ms.speechAudioBuf = append(ms.speechAudioBuf, chunk...)
		ms.stopPlayThroughIfDue(time.Now())

		// Feed audio to streaming STT for incremental processing
		if ms.sttStarted && ms.sttAudioChan != nil {
			select {
			case ms.sttAudioChan <- chunk:
			default:
			}
		}

		// The last frame that actually carried voice. This — not userSpeechEnd,
		// which is a whole hangover later — is where the caller's own clock
		// starts: they stopped talking, and everything after it is us. Without
		// it the turn log could only measure from a point ~480ms into our own
		// latency budget, which flatters every number in it.
		if sf, ok := ms.vad.(silenceFramesProvider); ok && sf.SilenceFrames() == 0 {
			ms.lastVoicedAt = time.Now()
			ms.specSTT.noteVoiced(ms.lastVoicedAt)
		}
		// And by level: a soft last word can stay under the VAD's threshold all the way through.
		ms.specSTT.noteAudio(audioChunk16k, time.Now())

		// Spend the VAD hangover transcribing rather than waiting. By the time
		// the hangover starts counting, every speech sample is already in the
		// buffer — see speculative_stt.go.
		// Not for speech held back as background (background_speech.go): it is dropped at its end, and a guess at it
		// would spend recognition and language-model quota on a TV.
		if !bgHeld {
			ms.maybeSpeculateSTT()
			ms.maybePrimeSTT()
		}

		// The audio-triggered guesses (this one and the pause trigger) only run when the hangover seed
		// is off: they transcribe a fragment mid-sentence, rarely match the confirmed words (5-10% of
		// turns used one), and held the executor so the seed was refused (2026-10-01 audit).
		if !bgHeld && ms.speculator != nil && ms.orch.conf().SpeculativeLLM && !ms.hangoverSeedActive() {
			speechDuration := time.Since(ms.userSpeakingSince)
			if ms.speculator.ShouldSpeculate(speechDuration, ms.lastSpecAt) {
				ms.startSpeculation()
			}
		}
	}

	// Fast pause-trigger, independent of isSpeaking above: raw energy is
	// checked on every chunk regardless of what the hangover-smoothed VAD
	// currently reports, specifically so a brief in-utterance gap can
	// trigger speculation well before the real VAD's ~448ms hangover would
	// ever say the user stopped talking.
	ms.updatePauseSpeculationTrigger(chunk)

	// Turno early end. Speculation above only pre-computes; the hangover is
	// still what commits the turn, so it is the hangover that has to shrink
	// for the caller to hear a reply sooner. The horizon head predicts
	// end-of-turn ~200ms ahead, which is precisely the certainty the hangover
	// is spending time to establish from energy alone.
	ms.maybeArmTurnoEarlyEnd()

	switch {
	case event != nil && event.Type == VADSpeechStart:
		// The chunk that confirmed speech is already in the speech buffers (isSpeaking, above) and is the newest
		// in preSpeechBuf. Taken into the lead-in as well, it was in every utterance twice: 20 ms repeated where
		// the lead-in meets the speech, the rest shifted by it. Psst then dropped a soft last word it kept on the
		// same audio without the repeat ("...an appointment for" came back "...an appointment.", 2026-10-22).
		if isSpeaking {
			ms.mu.Lock()
			ms.leadInExclude = len(chunk)
			ms.mu.Unlock()
		}
		ms.onVADStart(state)
		ms.mu.Lock()
		ms.leadInExclude = 0
		ms.mu.Unlock()
	case event != nil && event.Type == VADSpeechEnd:
		ms.onVADEnd(state)
	}
	if bgUpgrade {
		// Speech held back as background turned out loud enough to be the caller's: it takes the floor now, from the
		// state the stream is in now (the agent may have finished synthesising meanwhile).
		ms.mu.Lock()
		now := ms.state
		ms.mu.Unlock()
		ms.takeFloor(now)
	}

	ms.backchannelAfterVAD(chunk, isSpeaking && !heldNotCaller, time.Now()) // a held voice is not the caller's speech

	if isSpeaking {
		ms.updateActivity()
	}
}

// maybeArmTurnoEarlyEnd shortens the current utterance's hangover when Turno's
// horizon head is confident the turn is ending.
//
// Only ever shortens, only for the utterance in flight, and only while the
// caller is actually speaking — arming during silence would let a stale frame
// clip the very next utterance. Every downstream guard still runs, so the
// worst case is answering a shade early, not talking over someone.
func (ms *ManagedStream) maybeArmTurnoEarlyEnd() {
	thr := ms.orch.conf().TurnoEarlyEndThreshold
	if thr <= 0 || ms.turnoTurn == nil || ms.turnoTurnStateFrames == 0 {
		return
	}
	if !ms.vadSpeaking {
		return
	}
	// Horizon[0] is the 200ms-ahead prediction — the shortest and most
	// confident of the three, and the only one worth acting on this late.
	if ms.turnoLastHorizon[0] < thr {
		return
	}

	earlyMs := ms.orch.conf().TurnoEarlyEndMs
	if earlyMs <= 0 {
		earlyMs = 200
	}
	if earlyMs < turnoEarlyEndMinMs {
		earlyMs = turnoEarlyEndMinMs
	}

	if v, ok := ms.vad.(interface{ ArmEarlyEnd(time.Duration) }); ok {
		v.ArmEarlyEnd(time.Duration(earlyMs) * time.Millisecond)
	}
}

// turnoEarlyEndMinMs is the floor on the shortened hangover. Below roughly
// this, normal within-sentence breathing pauses start ending turns, which is
// the failure the hangover exists to prevent in the first place.
const turnoEarlyEndMinMs = 150

// logTurnLatency emits one structured line per turn with the stage breakdown
// behind time-to-first-audio.
//
// Every timestamp it reads already existed and nothing consumed them, so the
// system could not answer "which stage is slow" — the documented latency
// budget drifted badly out of date (it still credited the LLM with 550ms when
// the provider had changed and measures ~40ms) and nobody could tell, because
// there was no per-turn ground truth to contradict it. The Prometheus
// VoiceAgentTTFB histogram beside it is declared and never observed, so it
// emits nothing at all.
//
// A log line rather than a metric on purpose: it survives pod restarts in the
// log aggregator, carries the full breakdown rather than one number, and needs
// no scrape target to be useful.
func trimmedHistory(s *ConversationSession) int {
	if s == nil {
		return -1
	}
	return s.TrimmedMessages()
}

func foldedHistory(s *ConversationSession) int {
	if s == nil {
		return -1
	}
	return s.FoldedMessages()
}

func (ms *ManagedStream) logTurnLatency() {
	ms.mu.Lock()
	trigger := ms.responseTrigger
	ms.mu.Unlock()
	if trigger != "" {
		ms.logBotInitiatedLatency(trigger)
		return
	}

	end := ms.userSpeechEnd
	first := ms.ttsFirstChunkTime
	if end.IsZero() || first.IsZero() || first.Before(end) {
		return // bot-initiated turn, or clocks that make the split meaningless
	}

	// The number that matters is the one the caller experiences: from the last
	// frame on which they were actually speaking, to the first byte of audio
	// leaving us. Everything else in this line is a component of it.
	//
	// ttfa_ms used to be the headline, and it is anchored at userSpeechEnd —
	// which is a full VAD hangover (480ms in production) after the caller
	// stopped. That silently excluded the single largest fixed cost in the
	// pipeline from the number we were optimising against. Both are logged now,
	// but e2e_ms is the real one.
	voiced := ms.lastVoicedAt
	hangover := stageMs(voiced, end)
	e2e := int64(-1)
	if !voiced.IsZero() && !first.Before(voiced) {
		e2e = first.Sub(voiced).Milliseconds()
	}

	ttfa := first.Sub(end).Milliseconds()
	sttQueue := stageMs(end, ms.sttStartTime)
	stt := stageMs(ms.sttStartTime, ms.sttEndTime)
	gate := stageMs(ms.sttEndTime, ms.llmStartTime)
	llm := stageMs(ms.llmStartTime, ms.llmEndTime)
	llmToTTS := stageMs(ms.llmEndTime, ms.ttsStartTime)
	ttsFirst := stageMs(ms.ttsStartTime, first)

	// Work that was done and then thrown away — a response generated for a turn
	// the caller then talked over. Real elapsed time that is not attributable
	// to any stage of the response we finally played, so it is named rather
	// than left to swell unaccounted_ms and read as a mystery stall.
	discarded := ms.discardedMs

	// Whatever the named stages still fail to explain. On a healthy turn this
	// should be single-digit milliseconds; anything larger means a stage is
	// missing from this list, not that the turn was slow for free.
	unaccounted := e2e
	if unaccounted < 0 {
		unaccounted = ttfa
	}
	for _, d := range []int64{hangover, sttQueue, stt, gate, llm, llmToTTS, ttsFirst, discarded} {
		if d > 0 {
			unaccounted -= d
		}
	}

	// turn_gate_ms split into its parts, so a large value names its own cause
	// instead of being a span nobody can attribute.
	ms.mu.Lock()
	confirmWait, specAwait, joinWait := ms.confirmWaitMs, ms.specAwaitMs, ms.joinWaitMs
	ckShadow, ckGate, ckBarge, ckCache := ms.ckShadowMs, ms.ckGateMs, ms.ckBargeMs, ms.ckCacheMs
	ckPreLLM, ckLock := ms.ckPreLLMMs, ms.ckLockMs
	specMissTail := ms.specMissTailMs
	specOutcome := ms.specOutcome
	ckEnterSpec := ms.ckEnterSpecMs
	reaskKind, reaskEarly := ms.reaskKind, ms.reaskEarlyMs
	turnTokens := ms.turnTokens
	gen := ms.payloadGen
	ms.mu.Unlock()

	// Token counts for this turn. -1, not 0, when the provider reported nothing: language-model
	// cost per call-minute is 42% of variable cost and was the one estimated figure in the
	// unit-economics report, so these lines are what replaces the estimate with measurement. A
	// genuine zero and "the provider did not tell us" would average very differently, and only one
	// of them is a reason to go looking.
	gateOther := gate
	if gateOther > 0 {
		gateOther -= confirmWait + specAwait + joinWait
		if gateOther < 0 {
			gateOther = 0
		}
	}

	sttSpeculative := ms.sttSpeculative
	trimmed, folded := trimmedHistory(ms.session), foldedHistory(ms.session)
	// Everything but the tokens is read now; see whenTokensSettled for why they may come later.
	whenTokensSettled(turnTokens, func() {
		promptTok, completionTok, totalTok := -1, -1, -1
		if p, c, t, ok := turnTokens.Snapshot(); ok {
			promptTok, completionTok, totalTok = p, c, t
		}
		attempt, firstMs := turnTokens.FirstOutput()
		ms.logTurnLatencyLine(e2e, hangover, sttQueue, stt, gate, confirmWait, joinWait, specAwait, gateOther,
			ckShadow, ckGate, ckBarge, ckCache, ckEnterSpec, ckPreLLM, ckLock, specMissTail, llm,
			turnTokens.AnsweredBy(), turnTokens.Upstream(), attempt, firstMs, promptTok, completionTok, totalTok, turnTokens.Cache(), trimmed, folded,
			llmToTTS, ttsFirst, discarded, unaccounted, ttfa, sttSpeculative, gen, reaskKind, reaskEarly, specOutcome)
	})
}

// whenTokensSettled runs log once the turn's token counts are in. They normally are by first audio,
// but a reply cut where the model's next message began is returned at once while the rest of its
// stream is read in the background for the counts (providers/llm drainAfterCut); logging then read
// -1 for every cut turn, the turns that cost most. So when a drain is still running, log waits for
// it on its own goroutine, at most 2 s: this is called on the audio path and must not block it.
func whenTokensSettled(u *TokenUsage, log func()) {
	ch := u.Draining()
	if ch == nil {
		log()
		return
	}
	go func() {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
		}
		log()
	}()
}

func (ms *ManagedStream) logTurnLatencyLine(e2e, hangover, sttQueue, stt, gate, confirmWait, joinWait, specAwait, gateOther,
	ckShadow, ckGate, ckBarge, ckCache, ckEnterSpec, ckPreLLM, ckLock, specMissTail, llm int64,
	provider, upstream string, attempt int, firstTokenMs int64, promptTok, completionTok, totalTok int, cache TokenCache, trimmed, folded int,
	llmToTTS, ttsFirst, discarded, unaccounted, ttfa int64, sttSpeculative bool, gen int, reaskKind string, reaskEarly int64,
	specOutcome string) {
	ms.logger.Info("turn latency",
		// The turn's generation, as on "Turn tokens after tools": the token counts below are the turn's
		// running total at first audio, and that line's the total once its tools are done, so a host that
		// adds them up per turn subtracts the one from the other.
		"gen", gen,
		// The caller's clock: last voiced frame -> first audio out.
		"e2e_ms", e2e,
		// Silence the VAD required before it would call the turn over.
		"hangover_ms", hangover,
		"stt_queue_ms", sttQueue,
		"stt_ms", stt,
		// Whether this turn's transcript came free from the hangover window.
		// When false on a turn that should have qualified, the accept check in
		// specSTT.awaitUsable rejected it — worth knowing, because the
		// difference between true and false here is most of stt_ms.
		"stt_speculative", sttSpeculative,
		"turn_gate_ms", gate,
		// Where turn_gate_ms went: the mid-thought confirmation wait, the
		// speculative-LLM await, and whatever is left over.
		"gate_confirm_ms", confirmWait,
		"gate_join_ms", joinWait,
		"gate_spec_await_ms", specAwait,
		"gate_other_ms", gateOther,
		// Cumulative milliseconds from sttEnd to each checkpoint, so a slow
		// span names the step it is stuck on rather than a region of code.
		"ck_shadow_ms", ckShadow,
		"ck_gate_ms", ckGate,
		"ck_barge_ms", ckBarge,
		"ck_cache_ms", ckCache,
		// sttEnd -> trySpeculativeResponse's own first line. Ordinary function-call overhead;
		// should read near-zero. If it doesn't while ck_pre_llm_ms is large, the goroutine was not
		// scheduled for that long — GC pause or CPU throttling, not this package's own logic.
		"ck_enter_spec_ms", ckEnterSpec,
		// sttEnd -> runLLMAndTTS entry, and the lock wait once inside it. A large ck_pre_llm_ms
		// with a small ck_lock_ms is work in the gate; the reverse is contention with a turn that
		// is still speaking.
		"ck_pre_llm_ms", ckPreLLM,
		"ck_lock_ms", ckLock,
		// Cancel() + the (currently no-op, SPECULATIVE_PRERENDER off) prerender.discard() on a
		// speculative miss — the one stretch inside trySpeculativeResponse specAwaitMs does not
		// cover. Should read near-zero; if ckPreLLMMs is large while THIS is also large, the stall
		// is here, not in the gate logic above it.
		"spec_miss_tail_ms", specMissTail,
		// Why the speculative reply was or was not this turn's (speculation_outcome.go); "" = the turn never asked.
		"spec_outcome", specOutcome,
		"llm_ms", llm,
		// What the language model actually charged us for this turn. -1 = not reported.
		"llm_provider", provider,
		// The host behind a router (OpenRouter's "provider": "Google", "Amazon Bedrock") that served the
		// turn's last request; "" where the provider names none.
		"llm_upstream", upstream,
		// The place in the chain of the provider whose output this is (0 the talker, 1 its hedge on the next host,
		// then the last resort, another model) and its first output's delay after the request, for the turn's last
		// streamed request (a speculative reply taken over included); -1 = none noted.
		"llm_attempt", attempt,
		"llm_first_token_ms", firstTokenMs,
		"llm_prompt_tokens", promptTok,
		"llm_completion_tokens", completionTok,
		"llm_total_tokens", totalTok,
		// Of llm_prompt_tokens, what the provider's prompt cache served and wrote, and the provider's
		// price for the turn's requests in USD (0 where it reports none). Ours to pay, not the customer's.
		"llm_cached_tokens", cache.CachedTokens,
		"llm_cache_write_tokens", cache.CacheWriteTokens,
		"llm_cost_usd", cache.CostUSD,
		// Conversation dropped WITHOUT a summary (only past the hard ceiling): history the model can
		// no longer see in any form. Must read 0; see context_budget.go.
		"context_trimmed_msgs", trimmed,
		// Conversation folded into the call summary: still known to the model, condensed.
		"context_folded_msgs", folded,
		"llm_to_tts_ms", llmToTTS,
		"tts_first_chunk_ms", ttsFirst,
		"discarded_ms", discarded,
		"unaccounted_ms", unaccounted,
		// Kept for continuity with earlier measurements: same clock as before,
		// anchored after the hangover.
		"ttfa_ms", ttfa,
		// A workflow's director changed what the model is asked with, and the reply was asked again: "late" once the turn
		// was committed, "early" before it (and used), "early_discarded" (asked early, not as the call ended up); "" when
		// it was not. director_reask_early_ms is how much sooner an early one started than a late one would have.
		"director_reask", reaskKind,
		"director_reask_early_ms", reaskEarly,
	)
}

// stageMs returns a stage duration in milliseconds, or -1 when either end is
// unset — an explicit "not measured" rather than a zero that reads as instant.
func stageMs(from, to time.Time) int64 {
	if from.IsZero() || to.IsZero() || to.Before(from) {
		return -1
	}
	return to.Sub(from).Milliseconds()
}

// resampleTo16k resamples audio from the input sample rate to 16kHz using linear interpolation.
func resampleTo16k(audio []byte, inputSampleRate int) []byte {
	if inputSampleRate == 16000 {
		return audio
	}

	// Calculate output length
	ratio := float64(16000) / float64(inputSampleRate)
	outLen := int(float64(len(audio)/2) * ratio * 2)
	if outLen%2 != 0 {
		outLen--
	}
	if outLen <= 0 {
		return audio
	}

	out := make([]byte, outLen)
	inSamples := len(audio) / 2
	if inSamples < 2 {
		// One sample upsampled (an 8 kHz chunk or last frame of 2 or 3 bytes): there is nothing to interpolate
		// towards, and the clamp below set srcIdx to -1, an index panic. In emitWithGen that panic was swallowed by
		// its recover while ms.mu was held, which would freeze the stream. Hold the one sample instead.
		for i := 0; i+1 < outLen; i += 2 {
			out[i], out[i+1] = audio[0], audio[1]
		}
		return out
	}

	for i := 0; i < outLen/2; i++ {
		srcPos := float64(i) / ratio
		srcIdx := int(srcPos)
		frac := srcPos - float64(srcIdx)

		if srcIdx >= inSamples-1 {
			srcIdx = inSamples - 2
		}

		// Linear interpolation
		s0 := int16(audio[srcIdx*2]) | int16(audio[srcIdx*2+1])<<8
		s1 := int16(audio[(srcIdx+1)*2]) | int16(audio[(srcIdx+1)*2+1])<<8
		sample := int16(float64(s0)*(1-frac) + float64(s1)*frac)

		out[i*2] = byte(sample)
		out[i*2+1] = byte(sample >> 8)
	}

	return out
}

func (ms *ManagedStream) onVADStart(prevState StreamState) {
	ms.mu.Lock()
	ms.silenceStretchPausedLocked()
	ms.mu.Unlock()
	ms.specTriggeredForRun = false
	ms.lastRawEnergyAt = time.Time{}

	// Cooldown: ignore VAD start if a speech end happened <200ms ago AND the
	// bot hasn't started speaking yet. If the bot is already processing/speaking,
	// allow immediate barge-in — the user didn't actually finish speaking.
	if prevState != StateSpeaking && prevState != StateProcessing {
		if !ms.userSpeechEnd.IsZero() && time.Since(ms.userSpeechEnd) < 200*time.Millisecond {
			// A segment the background guard holds back stays held (background_speech.go): a TV's next sentence often
			// starts inside this cooldown, and is still judged at its end.
			ms.logger.Info("VAD start ignored (cooldown)", "since_end_ms", time.Since(ms.userSpeechEnd).Milliseconds())
			return
		}
	}

	ms.userSpeakingSince = time.Now()

	ms.userSpeakingSince = time.Now()

	// Reset tool call counts for a new user turn — prevents the 3-call-per-tool
	// limit from aborting legitimate repeated tool use in long sessions.
	ms.session.ResetToolCallCounts()

	// Start streaming STT session — process audio incrementally
	// This saves ~400ms by not waiting for VAD speech end
	if streamingSTT, ok := ms.orch.stt.(StreamingSTTProvider); ok {
		// Guard against a duplicate/back-to-back VAD start (e.g. a jittery
		// client sending two vad_speech_start control frames with no
		// intervening end, or a raw-VAD retrigger) leaking the PREVIOUS
		// streaming STT session: without this, ms.sttAudioChan/sttResultChan
		// below would simply be overwritten, orphaning the old session's
		// channels — nothing would ever close them, so the underlying
		// provider goroutine (and its STT connection/state) would run for
		// the rest of the call with no matching real workload, exactly the
		// leak onVADEnd's cleanup below was written to prevent for the
		// normal one-session-per-utterance case. Close it the same way
		// onVADEnd does before replacing it.
		if ms.sttStarted {
			if ms.sttResultChan != nil {
				close(ms.sttResultChan)
			}
			if ms.sttAudioChan != nil {
				close(ms.sttAudioChan)
			}
			ms.sttStarted = false
		}
		ms.sttResultChan = make(chan string, 10) // Buffer for partials
		audioChan, err := streamingSTT.StreamTranscribe(ms.ctx, ms.session.GetCurrentLanguage(), func(transcript string, isFinal bool) error {
			// Store partials in channel — processUtterance will read the latest
			select {
			case ms.sttResultChan <- transcript:
			default:
				// Channel full, discard old partial
				select {
				case <-ms.sttResultChan:
				default:
				}
				ms.sttResultChan <- transcript
			}
			return nil
		})
		if err == nil && audioChan != nil {
			ms.sttAudioChan = audioChan
			ms.sttStarted = true
			ms.logger.Info("Streaming STT session started")
		} else if err != nil {
			ms.logger.Info("Streaming STT unavailable; using final STT provider", "error", err)
		}
	}

	// Prepend 300ms of pre-speech audio to capture the speech onset
	// that VAD may have missed during its confirmation window (first ~1-2 chunks).
	// Without the chunk that confirmed speech, which the speech buffers already start with (leadInExclude).
	ms.mu.Lock()
	ms.speechLeadIn = nil
	buf := ms.preSpeechBuf.Bytes()
	if n := ms.leadInExclude; n > 0 && n <= len(buf) {
		buf = buf[:len(buf)-n]
	}
	if len(buf) > 0 {
		leadIn := make([]byte, len(buf))
		copy(leadIn, buf)
		ms.speechLeadIn = leadIn
		ms.userAudio = append(append([]byte(nil), leadIn...), ms.userAudio...)
	}
	ms.mu.Unlock()

	if ms.bg.watching && ms.bgGuardDb() > 0 {
		// Heard as background (background_speech.go): the agent keeps the floor, no barge-in, no status change. It takes
		// the floor later if it gets loud enough (handleAudio), and is dropped at its end if it does not (onVADEnd).
		return
	}
	ms.takeFloor(prevState)
}

// takeFloor is what the caller starting to speak does to the stream: it goes to listening, a reply they speak over
// becomes a tentative barge-in, and the client is told. onVADStart runs it at the onset; for speech the background
// guard held back, handleAudio or onVADEnd runs it once the speech is loud enough to be the caller's.
func (ms *ManagedStream) takeFloor(prevState StreamState) {
	ms.mu.Lock()
	ms.state = StateListening
	if ms.clientVAD {
		ms.vadSpeaking = true
	}
	ms.mu.Unlock()

	if prevState != StateSpeaking && prevState != StateProcessing {
		// Synthesis finishes long before playback does, so the stream can be Idle while the caller
		// is still hearing the reply. A transport that pauses its queue can resume it, so this is a
		// tentative barge-in like any other — held to the same word-count and echo checks, and
		// resumed on a false alarm. One that discards its queue cannot, so what was heard is
		// settled now.
		now := time.Now()
		ms.mu.Lock()
		// An older generation's audio can still be playing when the current one has sent none: a reply made and
		// discarded while the one before it played out. It is the agent's voice all the same, so speech over it is
		// held to the same checks (it used to be taken as the caller's with none: a notice's own echo was answered
		// as a turn, 2026-12-18). Not audio an interruption already stopped: its timeline is not always cut.
		olderPlaying := ms.playout.gen < ms.payloadGen && ms.playout.gen > ms.playoutStoppedGen
		overPlayout := (ms.playout.gen == ms.payloadGen || olderPlaying) && ms.playout.end.After(now)
		if overPlayout && olderPlaying {
			ms.logger.Info("Speech over an earlier reply still playing: held to the barge-in checks",
				"playing_gen", ms.playout.gen, "gen", ms.payloadGen, "left_ms", ms.playout.end.Sub(now).Milliseconds())
		}
		tentative := ms.pausesOnBargeIn || ms.playsThroughBargeIn || ms.ducksOnBargeIn
		if overPlayout && tentative {
			ms.pendingBargeIn = true
			ms.pendingBargeGen = ms.payloadGen
			ms.turnoBargeinPeakScore = 0
			gen := ms.payloadGen
			ms.snapshotHeardAtOnsetLocked(now)
			ms.mu.Unlock()
			ms.resetNearEndEcho(gen)
			ms.emit(UserSpeaking, nil)
			return
		}
		ms.mu.Unlock()
		if overPlayout {
			ms.noteSpeechOverPlayout(now)
		}
	}

	if prevState == StateSpeaking || prevState == StateProcessing {
		// Tentative barge-in only: ms.state was already set to StateListening
		// above, which makes emitWithGen's AudioChunk gate suppress outbound
		// audio immediately (as fast as the old cancelPipeline() call was) —
		// but we deliberately do NOT cancel the pipeline here. If this turns
		// out to be a false alarm (noise, too short, or too few words), the
		// still-running TTS goroutine can resume delivering audio with no
		// re-synthesis and no gap in generation. The pipeline is only
		// destructively cancelled once onVADEnd/processUtterance below
		// confirms real speech via confirmBargeInIfPending.
		ms.mu.Lock()
		ms.pendingBargeIn = true
		ms.pendingBargeGen = ms.payloadGen
		ms.turnoBargeinPeakScore = 0
		gen := ms.payloadGen
		// What the caller had heard of the reply when they started speaking over it: the transport
		// flushes its playback queue now, so this is what they got, whatever happens next.
		ms.snapshotHeardAtOnsetLocked(time.Now())
		ms.mu.Unlock()
		ms.resetNearEndEcho(gen)
		ms.emit(UserSpeaking, nil)
		return
	}

	ms.emit(UserSpeaking, nil)
}

// resolvePendingBargeIn reverts a tentative barge-in that turned out to be a
// false alarm. If the previous turn's pipeline is still alive, playback
// resumes (state goes back to whatever it was actively doing); otherwise it
// falls back to the normal idle reset. No-ops if there is no pending barge-in
// for the current response generation (e.g. it was already confirmed, or a
// newer turn has since started).
func (ms *ManagedStream) resolvePendingBargeIn() { ms.resolvePendingBargeInFor(false) }

// resolvePendingBargeInFor is resolvePendingBargeIn called by a processUtterance that rejected its
// own utterance (fromUtterance): onVADEnd put the stream in StateProcessing for it, and if no other
// utterance is in flight and no reply is being generated, that state is its own to undo. Leaving it
// made the caller's NEXT utterance a "barge-in" on a reply that did not exist, held to the barge-in
// word count — so after any rejected noise, a one-word answer ("Sí.") was dropped.
func (ms *ManagedStream) resolvePendingBargeInFor(fromUtterance bool) {
	resumedGen := -1
	ms.mu.Lock()
	if !ms.pendingBargeIn && fromUtterance && ms.state == StateProcessing && ms.inflightUtterances <= 1 &&
		(ms.pipelineCtx == nil || ms.pipelineCtx.Err() != nil) {
		ms.state = StateIdle
		ms.mu.Unlock()
		return
	}
	if !ms.pendingBargeIn {
		// Nothing was tentatively muted (e.g. a short/noisy utterance that
		// never opened a barge-in at all) — normally safe to normalize back to
		// idle. But this utterance's own noise classification says nothing
		// about whether some OTHER, unrelated turn is in flight right now: a
		// real utterance's own processUtterance can be many seconds into its
		// own pre-LLM work (state StateProcessing) when a brief, separate
		// sound -- a breath, room noise, a stray click -- gets its own
		// onVADStart/onVADEnd cycle, is classified as noise, and calls this.
		// Forcing StateIdle here would tell monitorInactivity's silence-timeout
		// nudge the stream is idle when it is not, and the nudge would then
		// speak a "want more?" style reply on top of the real turn's own
		// answer once THAT finally arrives -- the same class of bug as the
		// pendingBargeGen mismatch below, just reached from the branch that
		// never checked for it. StateProcessing and StateSpeaking both mean
		// something else already owns this turn; leave them alone.
		if ms.state != StateInterrupted && ms.state != StateProcessing && ms.state != StateSpeaking {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
		return
	}
	if ms.pendingBargeGen != ms.payloadGen {
		// A pending barge-in exists, but not for the CURRENT generation: this
		// call is a stale resolve racing in from an already-superseded
		// utterance (e.g. its async processUtterance goroutine finally
		// reaches isLikelyNoise/resolvePendingBargeIn well after a newer
		// turn already started). A newer turn's pipeline may be legitimately
		// StateProcessing/StateSpeaking right now — forcing ms.state to Idle
		// here would clobber that active turn's state out from under it,
		// which makes emitWithGen's AudioChunk gate (state == StateSpeaking)
		// silently drop that turn's real audio. Per the doc comment above,
		// a stale call must be a true no-op: don't touch ms.state at all.
		ms.mu.Unlock()
		return
	}

	// Never resume playback into someone who is still talking.
	//
	// A tentative barge-in is rejected for several reasons that say nothing
	// about whether the caller has stopped: the utterance was under minDur,
	// isLikelyNoise, or it carried fewer than MinWordsToInterrupt words. All
	// of those can fire while the caller is mid-sentence — they remembered
	// something, started again, and the first fragment was simply too short
	// to clear the gate. Resuming there is the worst possible moment: the
	// agent talks straight over a speaking human.
	//
	// If VAD still reports speech, stay muted and leave the pipeline alone.
	// The utterance in flight will resolve this on its own — confirming a
	// real barge-in once enough words arrive, or calling back here once the
	// caller actually stops.
	// The barge-in stays PENDING here on purpose. Clearing it before this early
	// return is what made the callback this comment promises impossible: the next
	// call would take the !pendingBargeIn branch and force StateIdle, ending the
	// response it was supposed to resume, and frames arriving in the meantime
	// would be dropped rather than held.
	//
	// A voice held back as background is not the caller still talking: the reply resumes under it, and a held voice
	// that turns out to be the caller's barges in as any other (takeFloor).
	if ms.callerSpeakingLocked() {
		ms.state = StateListening
		ms.mu.Unlock()
		return
	}

	ms.pendingBargeIn = false
	// A transport that paused its queue at the onset resumes it now: everything scheduled after
	// the onset plays that much later (spoken_truth.go).
	resumePlayout := false
	if ms.pausesOnBargeIn && ms.onset.gen == ms.payloadGen && !ms.onset.at.IsZero() {
		ms.playout.shiftFrom(ms.onset.at, time.Since(ms.onset.at))
		resumePlayout = !ms.onset.complete
	} else if ms.ducksOnBargeIn && ms.onset.gen == ms.payloadGen && !ms.onset.at.IsZero() {
		if ms.onset.stopped {
			// Held since heldAt: everything after it plays that much later.
			ms.playout.shiftFrom(ms.onset.heldAt, time.Since(ms.onset.heldAt))
			resumePlayout = !ms.onset.complete
		} else {
			// Ducked, never held: it kept playing, lower.
			resumePlayout = ms.playout.gen == ms.payloadGen && ms.playout.end.After(time.Now())
		}
	} else if ms.playsThroughBargeIn && ms.onset.gen == ms.payloadGen && !ms.onset.stopped {
		// It never stopped: the reply is still playing if its audio has not run out.
		resumePlayout = ms.playout.gen == ms.payloadGen && ms.playout.end.After(time.Now())
	}

	// onVADStart already told the client "listening" the moment this barge-in
	// looked tentatively real (see the emit(UserSpeaking, ...) above it) —
	// before STT, MinWordsToInterrupt, or the echo check got a chance to say
	// otherwise. If one of them now says false alarm, the client is sitting on
	// a stale status and needs to be told what actually happened, or its UI
	// (the sphere/visualizer included) shows the caller has the floor while
	// the bot is audibly still talking. resumedStatus carries that correction;
	// emitted below, once the real destination state is known.
	resumedStatus := ""
	// Set when nothing resumes a reply the caller had not finished hearing: a caller losing audio
	// must leave evidence. The echo check says again what was lost (settleEchoVeto); the other false
	// alarms (noise, too few words) leave it lost.
	lostGen, lostLen, heldDropped := -1, 0, 0
	// Set when the held frames are played with synthesis already finished: the state is put back
	// once they have gone out.
	settleAfterFlush := false
	switch {
	case ms.ttsCancel != nil:
		ms.state = StateSpeaking
		resumedGen = ms.payloadGen
		resumedStatus = "speaking"
	case ms.heldAudioGen == ms.payloadGen && len(ms.heldAudio) > 0:
		// Synthesis has finished, but frames it made during the barge-in never reached the caller.
		// A short reply is synthesised in ~150-220 ms, so a sound just after it starts holds nearly
		// all of it: these frames were dropped, and the caller heard a blip of the reply and nothing
		// more ("False alarm over a reply that cannot be resumed", 14 of 705 turns in the 7 days to
		// 2026-10-22; a probe's trailing "for", transcribed empty, lost "Sure, what day and time works
		// for you?" whole). They are played now, as while synthesis is still running.
		ms.state = StateSpeaking
		resumedGen = ms.payloadGen
		resumedStatus = "speaking"
		settleAfterFlush = true
	case ms.pipelineCancel != nil && ms.pipelineCtx != nil && ms.pipelineCtx.Err() == nil:
		// A turn still in flight (the reply is being generated). pipelineCancel alone is not
		// that: it stays set after a turn finishes, so a false alarm over a finished reply used to
		// land here and leave the stream in Processing with nothing running.
		ms.state = StateProcessing
		resumedStatus = "thinking"
	default:
		ms.state = StateIdle
		if ms.heldAudioGen == ms.payloadGen {
			heldDropped = ms.heldAudioBytes
		}
		// Nothing is left to play into, so nothing should be kept.
		ms.discardHeldAudioLocked()
		if resumePlayout {
			// Synthesis had finished, but the paused transport still holds the rest of the reply.
			resumedStatus = "speaking"
		} else if lost := ms.lostReplyLocked(ms.payloadGen, time.Now()); lost != "" {
			lostGen, lostLen = ms.payloadGen, len(lost)
		}
	}
	ms.mu.Unlock()

	if lostGen >= 0 {
		ms.logger.Info("False alarm over a reply that cannot be resumed: the caller has not heard the rest of it",
			"gen", lostGen, "lost_len", lostLen, "held_bytes_dropped", heldDropped)
	}

	// Emitted outside the lock: these re-enter emitWithGen, which takes ms.mu.
	// Status first, matching the order a fresh turn uses (BotSpeaking/BotThinking
	// before any audio) — not that a client relies on the order, but there's no
	// reason to invert it here.
	if resumedStatus != "" {
		ms.emit(BotResumed, resumedStatus)
	}
	if resumedGen >= 0 {
		for _, c := range ms.takeHeldAudio(resumedGen) {
			ms.emitWithGen(AudioChunk, c, resumedGen)
		}
	}
	if settleAfterFlush {
		// Where synthesis ending would have left it: idle, or processing while the turn is still
		// generating its next sentence. Unless something has moved on since (a new sentence started
		// synthesising, a new barge-in, a new turn).
		ms.mu.Lock()
		if ms.state == StateSpeaking && ms.payloadGen == resumedGen && ms.ttsCancel == nil && !ms.pendingBargeIn {
			if ms.pipelineCancel != nil && ms.pipelineCtx != nil && ms.pipelineCtx.Err() == nil {
				ms.state = StateProcessing
			} else {
				ms.state = StateIdle
			}
		}
		ms.mu.Unlock()
	}
}

// replyWillResumeLocked reports whether a false alarm now would put the caller back in the reply they spoke over
// (ms.mu held): the cases of resolvePendingBargeInFor that resume something, which must stay in step with it.
// Synthesis still running, frames held for the reply, a turn still generating, a paused transport with the reply
// unfinished, or a play-through transport still playing it.
func (ms *ManagedStream) replyWillResumeLocked(now time.Time) bool {
	if !ms.pendingBargeIn || ms.pendingBargeGen != ms.payloadGen {
		return false
	}
	switch {
	case ms.ttsCancel != nil:
		return true
	case ms.heldAudioGen == ms.payloadGen && len(ms.heldAudio) > 0:
		return true
	case ms.pipelineCancel != nil && ms.pipelineCtx != nil && ms.pipelineCtx.Err() == nil:
		return true
	case ms.pausesOnBargeIn && ms.onset.gen == ms.payloadGen && !ms.onset.at.IsZero():
		return !ms.onset.complete
	case ms.ducksOnBargeIn && ms.onset.gen == ms.payloadGen && !ms.onset.at.IsZero():
		if ms.onset.stopped {
			return !ms.onset.complete
		}
		return ms.playout.gen == ms.payloadGen && ms.playout.end.After(now)
	case ms.playsThroughBargeIn && ms.onset.gen == ms.payloadGen && !ms.onset.stopped:
		return ms.playout.gen == ms.payloadGen && ms.playout.end.After(now)
	}
	return false
}

// confirmBargeInIfPending finalizes a tentative barge-in once STT confirms the
// interrupting audio was real speech, running the same cancel + spoken-truth
// truncation + Interrupted-event bookkeeping as handleInterrupt(), but
// synchronously at the point of confirmation rather than depending on a
// separate async re-signal from the transport layer (which is what produced
// the double-cancellation race this replaces). No-ops if there's no pending
// barge-in for the current generation.
// heldAudioMaxSeconds bounds how much muted playback is kept for a possible resume.
//
// Two different costs sit on either side of this number. Too small and a legitimate
// resume loses the tail of the sentence it was meant to restore. Too large and a
// rejected barge-in dumps a wall of stale audio at a caller who has long since moved
// on, and the memory is held per stream for the whole window. Four seconds is longer
// than any single synthesised segment (maxSpokenSegment caps a segment at 140 chars,
// roughly 7s of speech at worst, but the first frames are what matter for a resume)
// and short enough that a resume still feels like the same sentence continuing.
const heldAudioMaxSeconds = 4

func (ms *ManagedStream) maxHeldAudioBytesLocked() int {
	rate := ms.playbackRate
	if rate <= 0 {
		rate = 44100
	}
	return rate * 2 * heldAudioMaxSeconds
}

// takeHeldAudio removes and returns the frames held during a tentative barge-in.
// Callers must NOT hold ms.mu: emitting the frames re-enters emitWithGen, which
// takes it.
func (ms *ManagedStream) takeHeldAudio(gen int) [][]byte {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.heldAudioGen != gen || len(ms.heldAudio) == 0 {
		return nil
	}
	frames := ms.heldAudio
	ms.heldAudio = nil
	ms.heldAudioBytes = 0
	return frames
}

// discardHeldAudio throws away held frames — the barge-in was real, so the
// response they belong to is not wanted. Safe to call with ms.mu held.
func (ms *ManagedStream) discardHeldAudioLocked() {
	ms.heldAudio = nil
	ms.heldAudioBytes = 0
}

func (ms *ManagedStream) confirmBargeInIfPending() {
	ms.mu.Lock()
	pending := ms.pendingBargeIn && ms.pendingBargeGen == ms.payloadGen
	if pending {
		ms.pendingBargeIn = false
		// The interrupt is real: the muted frames belong to a response the caller
		// has talked over, and playing them now is precisely what a barge-in is
		// meant to prevent.
		ms.discardHeldAudioLocked()
		// A transport that played through the barge-in stops now (on the Interrupted that
		// handleInterrupt emits), so the caller heard the reply up to this moment, not the onset.
		ms.rereadHeardForPlayThroughLocked(time.Now())
	}
	ms.mu.Unlock()
	if pending {
		ms.handleInterrupt()
	}
}

func (ms *ManagedStream) onVADEnd(prevState StreamState) {
	ms.userSpeechEnd = time.Now()
	// Each caller turn accounts for its own discarded work. Carrying it across
	// turns would charge one turn for a response abandoned on a previous one.
	ms.mu.Lock()
	ms.discardedMs = 0
	ms.discardStart = time.Time{}
	ms.confirmWaitMs = 0
	ms.specAwaitMs = 0
	ms.joinWaitMs = 0
	ms.ckShadowMs = 0
	ms.ckPreLLMMs = 0
	ms.ckLockMs = 0
	ms.ckGateMs = 0
	ms.ckBargeMs = 0
	ms.ckCacheMs = 0
	ms.specMissTailMs = 0
	ms.specOutcome = ""
	ms.ckEnterSpecMs = 0
	// A caller's turn from here on, whatever the bot last said unprompted. The speculative-hit path
	// never enters runLLMAndTTS, so this is the only reset it gets.
	ms.responseTrigger = ""
	ms.mu.Unlock()
	ms.emit(UserStopped, nil)

	// Finalize streaming STT session. Closing sttAudioChan is what lets
	// StreamTranscribe's goroutine leave its `case data, ok := <-audioChan`
	// loop via the `!ok` branch and free its whisper stream (kv-cache +
	// compute buffers) — previously only sttResultChan was closed here, so
	// every single utterance leaked its streaming STT goroutine and whisper
	// state until the whole call ended (ctx.Done()), compounding CPU/memory
	// use across a call's utterances with no matching real workload.
	if ms.sttStarted {
		if ms.sttResultChan != nil {
			close(ms.sttResultChan)
		}
		if ms.sttAudioChan != nil {
			close(ms.sttAudioChan)
			ms.sttAudioChan = nil
		}
		ms.sttStarted = false
	}

	ms.mu.Lock()
	if ms.clientVAD {
		ms.vadSpeaking = false
	}
	ms.mu.Unlock()

	duration := ms.userSpeechEnd.Sub(ms.userSpeakingSince)
	audioData := ms.userAudio
	ms.userAudio = nil

	speechAudio := ms.speechAudioBuf
	ms.speechAudioBuf = make([]byte, 0, 44100)
	ms.primedLen = 0
	// With the buffer it belongs to: a VAD start the cooldown ignores never sets a new one.
	ms.speechLeadIn = nil

	// Adaptive VAD: if energy was rising before speech end, the user is likely
	// pausing mid-thought — extend the minimum duration to avoid splitting
	// consecutive sentences across separate turns.
	minDur := 100 * time.Millisecond
	minLen := 80
	if !ms.clientVAD {
		if trendVAD, ok := ms.vad.(interface{ GetEnergyTrend() float64 }); ok {
			trend := trendVAD.GetEnergyTrend()
			if trend > 0.0005 {
				minDur = 450 * time.Millisecond
				minLen = 320
				ms.logger.Debug("Adaptive VAD: energy rising, extending silence window",
					"trend", trend, "minDur", minDur.String())
			}
		}
	}

	// Adaptive pacing: adjust silence limit based on speaking rate
	if ms.orch.conf().AdaptivePacing && len(speechAudio) > 0 {
		words := countWords(string(audioData))
		if words > 1 {
			ms.speakingRateWindow = append(ms.speakingRateWindow, float64(words)/duration.Seconds())
			if len(ms.speakingRateWindow) > 10 {
				ms.speakingRateWindow = ms.speakingRateWindow[1:]
			}
			var avgRate float64
			for _, r := range ms.speakingRateWindow {
				avgRate += r
			}
			if len(ms.speakingRateWindow) > 0 {
				avgRate /= float64(len(ms.speakingRateWindow))
			}
			if avgRate > 3.5 {
				minDur = 150 * time.Millisecond
				minLen = 120
				ms.logger.Debug("Adaptive pacing: fast talker, shorter silence window",
					"rate", avgRate, "minDur", minDur.String())
			} else if avgRate < 1.5 {
				minDur = 350 * time.Millisecond
				minLen = 240
				ms.logger.Debug("Adaptive pacing: slow talker, longer silence window",
					"rate", avgRate, "minDur", minDur.String())
			}
		}
	}

	if duration < minDur || len(audioData) < minLen {
		// Too brief to even bother with STT — if this cut off a tentative
		// barge-in, resume the bot rather than leaving it silent.
		ms.logger.Info("onVADEnd: utterance too brief, skipping processUtterance",
			"duration_ms", duration.Milliseconds(), "audioBytes", len(audioData), "minDur_ms", minDur.Milliseconds(), "minLen", minLen)
		ms.bg.watching = false
		ms.resolvePendingBargeIn()
		return
	}

	// Someone else's speech, far quieter than the caller's (background_speech.go): never transcribed or answered, and
	// the reply in flight is left alone. Logged there with its numbers. Off: false.
	if ms.dropBackground(audioData, duration, prevState) {
		ms.specSTT.invalidate()
		ms.resolvePendingBargeIn()
		return
	}

	// STT+LLM+TTS generation starts immediately — no blocking wait here.
	// "Did the user actually finish talking" is rechecked once, late, right
	// before speakText plays anything (see the vadSpeaking check there):
	// generation itself already takes hundreds of ms to a couple seconds in
	// practice, which is what a fixed pre-generation wait was mostly there
	// to cover, so by the time audio is ready to play we usually already
	// know whether the user resumed. A phantom interrupt (brief pause
	// between sentences) now costs a wasted STT+LLM call instead of wasted
	// wall-clock time on every single turn — worth it for how much this
	// used to add to every response's latency (see SILENCE_CONFIRMATION_MS
	// change tonight). ms.confirmationGate/closeConfirmationGateIfOpen are
	// now unused (nothing sets the gate non-nil anymore) — left in place
	// rather than ripped out mid-incident.
	ms.mu.Lock()
	ms.utteranceSeq++
	seq := ms.utteranceSeq
	ms.state = StateProcessing
	// See the realUtteranceStarted field comment: this is the earliest point a
	// real utterance is known to exist, before FirstSpeakerBot's own opening
	// goroutine (if still in flight) gets a chance to speak a stale reply over it.
	// realTurn() in that goroutine covers the case where it hasn't called
	// runLLMAndTTS yet; this covers the case where it already has and is mid
	// LLM-call or mid-TTS -- cancelling its pipelineCtx right here, rather than
	// waiting for some future runLLMAndTTS call to get around to it, matters
	// because that wait is exactly what let a stale opening play in full: its
	// own LLM call can finish and reach speakText before this real utterance's
	// pipeline has even started (the STT+turn-gate work between here and this
	// utterance's own runLLMAndTTS is not instant), so by the time that call
	// would have cancelled the opening it is too late -- the opening already
	// played. speakText's ctx.Err() check at the top is what actually turns
	// this cancellation into silence for a not-yet-started opening sentence.
	ms.realUtteranceStarted = true
	if ms.pipelineCancel != nil {
		ms.pipelineCancel()
	}
	ms.mu.Unlock()

	ms.mu.Lock()
	ms.inflightUtterances++
	ms.mu.Unlock()
	go ms.processUtterance(audioData, duration, seq)
}

func (ms *ManagedStream) processUtterance(audioData []byte, duration time.Duration, seq int) {
	ms.logger.Info("processUtterance: entered", "seq", seq, "duration_ms", duration.Milliseconds(), "audioBytes", len(audioData))
	uttEndedAt := time.Now()
	ms.resolveEOUOutcome(uttEndedAt.Add(-duration))
	defer func() {
		ms.mu.Lock()
		ms.inflightUtterances--
		ms.mu.Unlock()
	}()
	defer func() {
		if r := recover(); r != nil {
			ms.logger.Error("processUtterance: recovered panic", "panic", r)
			ms.mu.Lock()
			if ms.state != StateInterrupted {
				ms.state = StateIdle
			}
			ms.mu.Unlock()
		}
	}()
	timeout := 15 * time.Second
	if l := ms.listeningTo(); l != nil {
		timeout += l.Patience // the wait below is part of this turn's time
	}
	ctx, cancel := context.WithTimeout(ms.ctx, timeout)
	defer cancel()

	// Skip STT entirely if a newer utterance already superseded this one.
	ms.mu.Lock()
	currentSeq := ms.utteranceSeq
	ms.mu.Unlock()
	if currentSeq > seq {
		ms.logger.Info("Skipping STT for superseded utterance", "seq", seq, "currentSeq", currentSeq)
		ms.mu.Lock()
		if ms.state != StateInterrupted {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
		return
	}

	// A carried fragment (the caller paused mid-thought, then carried on), or the utterance whose reply
	// this one was spoken over, is transcribed together with this utterance, whatever its own words: the
	// recogniser closes nearly every fragment with a full stop ("Manuel de."), so a fragment's punctuation
	// says nothing about whether its words are settled (settledOnItsOwn). The joint pass runs beside this
	// utterance's own transcription, not after it (see jointWaitBudget): the VAD hangover's speculative
	// pass started one from its snapshot when it found the same earlier utterance, and that one is taken
	// below if the speculative transcript is the one this turn uses; otherwise it starts now. mergeCarry
	// and mergeBarge below use it only if it is still the same earlier utterance.
	var joint *jointTranscription
	ms.mu.Lock()
	peek := ms.continuationPeekLocked(time.Now(), seq)
	ms.mu.Unlock()
	if peek != nil && !ms.specSTT.hasJointFor(seq, peek) {
		joint = ms.startJointTranscription(ctx, peek, audioData)
	}
	defer func() {
		if joint != nil {
			joint.cancel()
		}
	}()

	ms.sttStartTime = time.Now()

	// Read the LATEST streaming partial — don't wait, just grab what's available
	var result TranscriptionResult
	var err error
	if ms.sttResultChan != nil {
		// Drain channel to get the latest partial
		var latestPartial string
		for {
			select {
			case transcript := <-ms.sttResultChan:
				if transcript != "" {
					latestPartial = transcript
				}
			default:
				// No more partials available
				goto gotPartial
			}
		}
	gotPartial:
		if latestPartial != "" {
			result = TranscriptionResult{Text: latestPartial}
			ms.logger.Info("Using streaming STT partial", "text", ContentForLog(latestPartial))
		}
		ms.sttResultChan = nil
	}

	// A speculative pass launched at the start of the VAD hangover has usually
	// already finished by now, which takes the whole STT stage out of
	// time-to-first-audio. It is only used when the audio appended since the
	// snapshot is short enough to be the hangover's own silence rather than
	// speech the caller resumed with.
	specUsed := false
	if result.Text == "" {
		bytesPerMs := int(ms.inputSampleRate) * 2 / 1000
		if spec, ok, waited := ms.specSTT.awaitUsable(ctx, seq, len(audioData), bytesPerMs, specSTTMaxTailMs()); ok {
			result = spec
			specUsed = true
			ms.logger.Info("Using speculative STT from the VAD hangover",
				"waited_ms", waited.Milliseconds(), "text", ContentForLog(result.Text))
			// The joint pass over the same snapshot: its words are the ones the hangover seed asked the model.
			if sj := ms.specSTT.takeJoint(seq, peek); sj != nil {
				if joint != nil {
					joint.cancel()
				}
				joint = sj
			}
		} else if voiced, loudMs := ms.specSTT.heardAfter(); voiced >= specVoicedFramesAfter || loudMs >= specLoudMsAfter {
			// Costs the turn a full transcription (~100-250 ms); logged so the rate can be read.
			ms.logger.Info("Speculative STT not used: the caller said more after its snapshot",
				"voiced_frames_after", voiced, "loud_ms_after", loudMs)
		}
	}

	// The speculative pass held this utterance's joint pass, but its transcript is not the one this turn uses:
	// start the joint pass over the whole utterance, beside its own transcription below.
	if peek != nil && joint == nil {
		joint = ms.startJointTranscription(ctx, peek, audioData)
	}

	// Use batch STT if streaming didn't produce a result (more accurate)
	if result.Text == "" {
		result, err = ms.orch.Transcribe(ctx, audioData, ms.session.GetCurrentLanguage())
	}
	ms.specSTT.invalidate()
	ms.sttSpeculative = specUsed
	if err != nil {
		ms.mu.Lock()
		if ms.state != StateInterrupted {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
		if ctx.Err() == nil {
			ms.emit(ErrorEvent, fmt.Sprintf("Transcription error: %v", err))
			ms.logger.Warn("Utterance abandoned: transcription failed", "seq", seq, "error", err)
		} else {
			// The silent one, and the expensive one. A cancelled context here
			// emits NOTHING and logged NOTHING, so a turn that entered
			// processUtterance simply stopped existing: no reply, no error to the
			// caller, no line in the log. Traced from production, a failing
			// session read
			//
			//   processUtterance > Utterance discarded as noise > processUtterance > (nothing)
			//
			// against a healthy one ending in "turn latency", and there was no way
			// to tell from the logs which had happened or why. A caller losing a
			// turn must always leave evidence.
			ms.logger.Warn("Utterance abandoned: pipeline cancelled mid-transcription — the caller gets no reply for this turn",
				"seq", seq, "ctx_err", ctx.Err(), "stt_err", err,
				"duration_ms", duration.Milliseconds())
		}
		return
	}

	ms.sttEndTime = time.Now()
	ms.lastNoSpeechProb = result.NoSpeechProb

	// A turn the end-of-turn wait held (ms.carry) is answered whatever its continuation turns out to be. The caller
	// resumed, so the wait abandoned the turn's reply and left it for this utterance to complete; when this one is
	// noise, a filler or empty (a lone "hours" the recogniser cannot read on its own), discarding it as before dropped
	// the held turn as well, and the caller got silence. With a held turn, such a continuation falls through to the
	// merge below, which uses the two transcribed together if that pass is ready, else the held words alone.
	ms.mu.Lock()
	heldTurn := ms.carry != nil && time.Since(ms.carry.endedAt) <= continuationMergeWindow
	ms.mu.Unlock()
	keepHeld := func(why string) bool {
		if !heldTurn {
			return false
		}
		ms.logger.Info("Continuation of a held turn is "+why+": answering the held turn",
			"transcript", ContentForLog(result.Text), "no_speech_prob", result.NoSpeechProb,
			"audio_duration_ms", duration.Milliseconds())
		result.Text = ""
		return true
	}

	// A long utterance the recogniser returned nothing for is real speech it failed on, not noise: it goes on to the
	// empty-transcript branch below, which asks the caller to repeat. isLikelyNoise calls every empty transcript noise,
	// so since that branch was added (2026-09-19) it never once ran and every such caller got silence: 6 in the 30
	// days to 2026-10-22 on the web, among them a probe's whole "How does Lokutor compare to ElevenLabs?" spoken over
	// the opening (2.16 s; the recogniser's greedy pass returned "", its beam the sentence). Not when the recogniser
	// itself says no speech, nor when a false alarm puts the caller back in a reply (the old behaviour: it resumes).
	// While listening (listening.go) a piece is never dropped for being short: "a", "punto", a lone letter.
	listen := ms.listeningTo()
	if listen != nil && strings.TrimSpace(result.Text) == "" && !heldTurn && ms.keepUnheardPiece(audioData, uttEndedAt, seq, result.NoSpeechProb) {
		ms.resolvePendingBargeInFor(true)
		return
	}
	ms.mu.Lock()
	unheardSpeech := strings.TrimSpace(result.Text) == "" && result.NoSpeechProb <= 0.7 && duration >= time.Second &&
		!ms.replyWillResumeLocked(time.Now())
	ms.mu.Unlock()
	shortPiece := listen != nil && strings.TrimSpace(result.Text) != "" && result.NoSpeechProb <= 0.7
	if !unheardSpeech && !shortPiece && ms.isLikelyNoise(result, duration) && !keepHeld("noise") {
		// False alarm — if this cut off a tentative barge-in, resume the bot
		// instead of leaving the caller with dead air. Logged with the raw
		// (possibly gibberish) transcript and the scores that drove the
		// call — otherwise a real, quiet utterance getting discarded here
		// is indistinguishable after the fact from actual silence/noise.
		ms.logger.Info("Utterance discarded as noise, resuming bot",
			"transcript", ContentForLog(result.Text), "no_speech_prob", result.NoSpeechProb,
			"audio_duration_ms", duration.Milliseconds())
		ms.silenceStretchGoesOn()
		// resolvePendingBargeIn emits BotResumed itself now, with the actual
		// resulting status -- a second nil-payload emission here would just be
		// a redundant, less-informative duplicate.
		ms.resumeOrSayTheRest(ctx)
		return
	}

	// A filler phrase ("Thank you.", "Okay.", "Yeah.") is either the caller's short reply or what the
	// recogniser falls back to on too little signal; recogniserFillerVerdict tells them apart by who
	// had the floor and the call's language.
	var lang Language
	if ms.session != nil {
		lang = ms.session.GetCurrentLanguage()
	}
	ms.mu.Lock()
	overAgent := ms.pendingBargeIn && ms.pendingBargeGen == ms.payloadGen
	ms.mu.Unlock()
	verdict := recogniserFillerVerdict(result.Text, lang, duration, overAgent)
	if verdict != fillerNone && result.Text != "" && keepHeld("a filler") {
		verdict = fillerNone
	}
	if listen != nil {
		verdict = fillerNone // it is transcribed again with the pieces around it
	}
	switch verdict {
	case fillerDiscard:
		ms.logger.Info("Utterance discarded as noise, resuming bot",
			"transcript", ContentForLog(result.Text), "reason", "recogniser_filler", "over_agent", overAgent,
			"no_speech_prob", result.NoSpeechProb, "audio_duration_ms", duration.Milliseconds())
		ms.silenceStretchGoesOn()
		ms.resumeOrSayTheRest(ctx)
		return
	case fillerAskRepeat:
		ms.logger.Warn("Recogniser returned an English filler for the caller's turn in another language — asking the caller to repeat",
			"transcript", ContentForLog(result.Text), "audio_duration_ms", duration.Milliseconds())
		ms.confirmBargeInIfPending()
		ms.askToSayAgain(ctx, duration, "recogniser_filler")
		return
	}

	transcript := strings.TrimSpace(result.Text)
	// Parakeet emits punctuation but never '?', so a question arrives as a
	// statement and the model answers as though nothing was asked. Restore it
	// before anything downstream reads the text — the lexical gate, the LLM and
	// the stored conversation history all benefit from knowing it was a
	// question. See question_mark.go for why this is lexical and conservative.
	if restored := restoreQuestionMark(transcript, ms.session.GetCurrentLanguage()); restored != transcript {
		ms.logger.Info("Restored question mark the recogniser omitted",
			"before", ContentForLog(transcript), "after", ContentForLog(restored))
		transcript = restored
	}
	if transcript == "" && !heldTurn {
		// A short empty transcript is a cough, a door, a breath — silence is the
		// right answer and saying anything would be worse.
		//
		// A LONG one is not. The caller said something real and the recogniser
		// returned nothing, and answering that with silence is the single worst
		// thing this system can do: from their side the product simply stopped
		// working, with no way to tell whether to repeat themselves or hang up.
		// Caught on a real call — 2459 ms of Spanish came back as "" and the agent
		// said nothing, so the caller had to speak again to get any response at
		// all.
		//
		// So past a second, ask. It costs one short sentence when the recogniser
		// was right that there was nothing there, and it rescues the turn when it
		// was wrong.
		if duration >= time.Second {
			ms.logger.Warn("Empty transcript for a long utterance — asking the caller to repeat",
				"no_speech_prob", result.NoSpeechProb, "audio_duration_ms", duration.Milliseconds())
			// Over a reply that will not resume: the barge-in is real, settled as any other before the agent speaks.
			ms.confirmBargeInIfPending()
			ms.askToSayAgain(ctx, duration, "empty_transcript")
			return
		}
		ms.logger.Info("Utterance discarded: empty transcript, resuming bot",
			"no_speech_prob", result.NoSpeechProb, "audio_duration_ms", duration.Milliseconds())
		ms.silenceStretchGoesOn()
		ms.resolvePendingBargeInFor(true)
		return
	}

	// Continuation (spoken_truth.go): if this utterance carries on the previous one — which either
	// waited below and was abandoned when the caller resumed, or was answered by a reply the caller
	// started speaking over before hearing more than a word or two — the two halves are one turn.
	// Transcribed apart, the second half loses the first as context ("Grillo" without "Pito") and
	// both show as separate turns. So transcribe them together. The echo check further down still
	// judges the continuation on its own words: it decides whether the NEW speech is real. The word
	// count judges the turn being answered, which for a held fragment is the two halves together.
	//
	// The fragment the mid-thought wait abandoned is joined here, before that wait runs again, so
	// the wait judges the whole sentence. A merge over a reply is joined later, only once the
	// barge-in checks have accepted the continuation as real speech: joining noise wastes a
	// transcription and makes the result worse.
	ownTranscript := transcript
	uttAudio := audioData
	var revisedFrom *committedUtterance
	ms.mu.Lock()
	carryBase := ms.takeCarryLocked(time.Now())
	ms.mu.Unlock()
	if carryBase != nil {
		transcript, uttAudio = ms.mergeCarry(ctx, carryBase, audioData, ownTranscript, joint)
	}

	// Mid-thought pause guard: VAD's silence-based end-of-turn has no way to
	// know a brief pause (e.g. after a comma, mid-clause) isn't the user
	// actually finishing -- it just measures silence duration. A transcript
	// ending on a trailing comma/conjunction ("...and then,") is a cheap,
	// already-built-and-tested signal that this is exactly that case (see
	// turn_completion.go / TestIsLikelyComplete's "trailing comma = mid-
	// thought" case) -- but nothing in the pipeline actually consulted it
	// before this. Give a short, bounded window for a continuation before
	// committing the LLM to answering a half-sentence and the bot to
	// speaking right as the user keeps talking. Applied narrowly (only when
	// the text itself looks incomplete), not as a blanket wait on every
	// turn -- see the SILENCE_CONFIRMATION_MS removal above for why an
	// unconditional version of this was deliberately cut for latency.
	// Shadow-score Turno's turn-completion heads against the lexical gate.
	// This is the comparison that would justify promoting them: the lexical
	// verdict comes from a regex over the transcript after STT returns, the
	// Turno verdict from prosody during the speech itself. Neither gates
	// anything here -- but which branch we take below is a free ground-truth
	// label (user resumed = the turn really was incomplete), so every
	// incomplete-looking turn in production scores both predictors at once.
	ms.mu.Lock()
	ms.ckShadowMs = time.Since(ms.sttEndTime).Milliseconds()
	ms.mu.Unlock()

	lexicalComplete := ms.turnComp == nil || ms.turnComp.IsLikelyComplete(transcript)

	// The recogniser's end-of-turn probability, when it gives one: logged beside the lexical verdict on every turn
	// (the same ground truth below scores both), and the decision when EndOfTurnThreshold is set.
	eouThr := ms.orch.conf().EndOfTurnThreshold
	eouVal, eouHas := result.EndOfTurn, result.HasEndOfTurn
	if ms.orch.conf().EndOfTurnUseAlt {
		eouVal, eouHas = result.EndOfTurnAlt, result.HasEndOfTurnAlt
	}
	eouDecides := eouHas && eouThr > 0
	eouComplete := !eouHas || eouVal >= eouThr
	if result.HasEndOfTurn || result.HasEndOfTurnAlt {
		ms.logger.Info("End of turn",
			"eou", eouOrNil(result), "eou_alt", eouAltOrNil(result), "eou_text", eouTextOrNil(result), "uses_alt", ms.orch.conf().EndOfTurnUseAlt,
			"lexical_complete", lexicalComplete, "threshold", eouThr, "decides", eouDecides,
			"transcript", ContentForLog(transcript))
	}
	ms.mu.Lock()
	turnoLabel, turnoFrames := ms.turnoLastTurnLabel, ms.turnoTurnStateFrames
	turnoState, turnoHorizon := ms.turnoLastTurnState, ms.turnoLastHorizon
	ms.turnoTurnStateFrames = 0
	ms.mu.Unlock()
	if ms.turnoTurn != nil && turnoFrames > 0 {
		ms.logger.Info("Turno turn-completion shadow",
			"turno_model", "v6",
			"lexical_complete", lexicalComplete,
			"turno_label", turnoLabel,
			"p_complete", turnoState[0], "p_incomplete", turnoState[1],
			"p_backchannel", turnoState[2], "p_wait", turnoState[3],
			"p_end_200ms", turnoHorizon[0], "p_end_500ms", turnoHorizon[1],
			"p_end_800ms", turnoHorizon[2],
			"speech_frames", turnoFrames,
			"transcript", ContentForLog(transcript))

		// Same observation, durably. The log line stays for live debugging;
		// this is what the analysis actually reads. No transcript goes in —
		// rows are aggregated across companies, so only derived features are
		// safe here.
		ms.recordExperiment(turnoTurnCompletionExperiment, "v6", ms.openingUnitID(seq),
			map[string]interface{}{
				"lexical_complete": lexicalComplete,
				"turno_label":      turnoLabel,
				"p_complete":       turnoState[0],
				"p_incomplete":     turnoState[1],
				"p_backchannel":    turnoState[2],
				"p_wait":           turnoState[3],
				"p_end_200ms":      turnoHorizon[0],
				"p_end_500ms":      turnoHorizon[1],
				"p_end_800ms":      turnoHorizon[2],
				"speech_frames":    turnoFrames,
				"transcript_chars": len(transcript),
				"transcript_words": countWords(transcript),
				"eou":              eouOrNil(result),
				"eou_alt":          eouAltOrNil(result),
				"eou_text":         eouTextOrNil(result),
			}, nil)
	}

	// The caller's words so far refresh the backchannel pick (backchannel.go), in the background.
	ms.noteCallerText(transcript, true)

	// Turno hold: the transcript reads as finished, but prosody says the
	// speaker is not. Without this a sentence that merely *ends* — "I ordered
	// it last Tuesday." followed by a breath and "...and it never arrived" —
	// gets no confirmation window at all, because the lexical gate only fires
	// on text that looks incomplete. That is the case where the agent talks
	// over a continuation.
	turnoSaysHold := false
	// Turno's prosody joins the recogniser's heads: when TURNO_HOLD_THRESHOLD is set, a turn it reads as unfinished is held whoever else says finished.
	if thr := ms.orch.conf().TurnoHoldThreshold; thr > 0 && ms.turnoTurn != nil && turnoFrames > 0 {
		// p_incomplete + p_wait: "not finished" and "pausing, expecting to go
		// on" are both reasons to keep the floor with the caller.
		turnoSaysHold = (turnoState[1] + turnoState[3]) >= thr
	}

	// The verdict: the recogniser's when it decides, the lexical gate's (and Turno's hold) otherwise.
	unfinished := !lexicalComplete || turnoSaysHold
	if eouDecides {
		unfinished = !eouComplete || turnoSaysHold
		// Words that read as clearly unfinished ("I want to book a flight to", "... uh") hold the turn WHATEVER the audio head
		// says (2026-11-04): a confident eou used to answer them at once, and the longer open wait below was only reached
		// by turns the eou had already marked unfinished.
		// Only for a turn of three words or more: the text head's score on a one- or two-word reply ("sí", "vale", "gracias") is not
		// reliable, and holding such a reply for seconds reads as the agent ignoring the caller (2026-11-04).
		if countWords(transcript) >= 3 {
			if thr := ms.orch.conf().EndOfTurnOpenThreshold; thr > 0 {
				if open, ok := openScore(result, eouVal); ok && open < thr {
					unfinished = true
				}
			}
		}
	}
	adaptMs := ms.eouAdaptMs()
	adaptOnly := false
	listen, dictated := ms.dictationVerdict(ctx, listen, transcript, ownTranscript)
	if listen != nil {
		unfinished, adaptMs = true, 0 // the pieces of a dictation read as finished turns: the wait below is the listening one
	}
	if eouDecides && !unfinished && adaptMs > 0 && ms.orch.conf().EndOfTurnAdaptAnswerNow {
		// A caller who has shown in this call that they resume gets a pause even when the heads say finished.
		unfinished, adaptOnly = true, true
	}
	eouLogged := false
	if ms.turnComp != nil && unfinished {
		waitMs := ms.orch.conf().SilenceConfirmationMs
		if waitMs <= 0 {
			waitMs = 800
		}
		if eouDecides && ms.orch.conf().EndOfTurnWaitMs > 0 {
			waitMs = ms.orch.conf().EndOfTurnWaitMs
		}
		// Clearly unfinished, by the words (eou_text) or by how it sounded (the deciding probability itself): give the
		// caller the longer margin.
		open, ok := openScore(result, eouVal)
		if eouDecides && ok && ms.orch.conf().EndOfTurnOpenThreshold > 0 &&
			ms.orch.conf().EndOfTurnOpenWaitMs > waitMs && open < ms.orch.conf().EndOfTurnOpenThreshold {
			ms.logger.Info("End of turn: the words read as clearly unfinished, longer wait",
				"open_score", open, "threshold", ms.orch.conf().EndOfTurnOpenThreshold,
				"wait_ms_before", waitMs, "wait_ms_after", ms.orch.conf().EndOfTurnOpenWaitMs)
			waitMs = ms.orch.conf().EndOfTurnOpenWaitMs
		}
		if !eouDecides && lexicalComplete && turnoSaysHold {
			// Text looks done and only prosody disagrees, so this is a grace
			// window rather than a full mid-thought wait.
			hold := ms.orch.conf().TurnoHoldMs
			if hold <= 0 {
				hold = 350
			}
			if hold < waitMs {
				waitMs = hold
			}
			ms.logger.Info("Turno hold: text looked complete but prosody says the speaker is not done",
				"p_incomplete", turnoState[1], "p_wait", turnoState[3],
				"threshold", ms.orch.conf().TurnoHoldThreshold, "hold_ms", waitMs,
				"transcript", ContentForLog(transcript))
		}

		// Turno horizon assist: when the head predicts the speaker was
		// finishing, shorten this wait instead of running it in full.
		//
		// Safe to drive from a low-precision signal specifically because of
		// where it sits. VAD has already reported end-of-turn by the time we
		// reach here, so a false positive cannot talk over anyone — the worst
		// it does is answer a half-finished sentence a little sooner, which is
		// the same risk the lexical gate beside it is already taking. The gate
		// still runs, and a user who resumes inside the shortened window still
		// reclaims the turn.
		// Not when the recogniser decided: its probability is the stronger signal, and shortening its wait to 150 ms
		// on Turno's low-precision horizon would undo it. In production the recogniser always decides (EOU_THRESHOLD
		// set) and no live horizon head crosses 0.5 (v6 peaks at 0.48 on real speech), so this assist does not fire
		// there (re-checked 2026-12-02); it serves hosts whose recogniser gives no end-of-turn probability.
		horizonAssisted := false
		if thr := ms.orch.conf().TurnoHorizonAssistThreshold; thr > 0 && !eouDecides &&
			!lexicalComplete && !turnoSaysHold &&
			ms.turnoTurn != nil && turnoFrames > 0 && turnoHorizon[0] >= thr {
			factor := ms.orch.conf().TurnoHorizonAssistFactor
			if factor <= 0 || factor >= 1 {
				factor = 0.25
			}
			floor := ms.orch.conf().TurnoHorizonAssistMinMs
			if floor <= 0 {
				floor = 120
			}
			shortened := int(float64(waitMs) * factor)
			if shortened < floor {
				shortened = floor
			}
			if shortened < waitMs {
				ms.logger.Info("Turno horizon assist: shortening confirmation wait",
					"p_end_200ms", turnoHorizon[0], "threshold", thr,
					"wait_ms_before", waitMs, "wait_ms_after", shortened)
				waitMs = shortened
				horizonAssisted = true
			}
		}
		if adaptOnly {
			waitMs = adaptMs
		} else if adaptMs > 0 {
			waitMs += adaptMs
		}
		if listen != nil {
			whole := dictated == DictationWhole || (dictated == "" && listen.done(transcript))
			waitMs = int(listen.wait(whole).Milliseconds())
			ms.logger.Info("Listening: waiting for more", "wait_ms", waitMs, "complete", whole, "transcript", ContentForLog(transcript))
		}
		eouRule := "waited"
		if listen != nil {
			eouRule = "listening"
		} else if adaptOnly {
			eouRule = "adapt_wait"
		} else if eouDecides && ms.orch.conf().EndOfTurnOpenWaitMs > 0 && waitMs-adaptMs == ms.orch.conf().EndOfTurnOpenWaitMs && waitMs-adaptMs > ms.orch.conf().EndOfTurnWaitMs {
			eouRule = "open_wait"
		}
		ms.logEOUDecision(seq, result, transcript, eouRule, waitMs, lexicalComplete, turnoState, turnoFrames, adaptMs)
		eouLogged = true
		ms.mu.Lock()
		gate := make(chan struct{})
		ms.confirmationGate = gate
		ms.mu.Unlock()

		gateEnteredAt := time.Now()
		// Recorded immediately after the select below, NOT in a defer: defer
		// runs at function exit, which is after speakText has already called
		// logTurnLatency — so a deferred write is read as the reset zero every
		// time, which is exactly how this field came to exonerate the
		// confirmation gate without evidence.
		select {
		case <-gate:
			// User resumed speaking before the window elapsed: a mid-thought
			// pause, not a real turn end. Abandon this response -- the
			// continuation is already being captured as its own utterance by
			// onVADStart/handleAudio and will reach processUtterance on its
			// own once it, in turn, looks complete (or times out here too).
			// truly_incomplete=true is ground truth: the user did resume, so
			// the lexical gate was right to wait. The full Turno prediction
			// is repeated here rather than left to be joined against the
			// shadow line above -- log lines carry no call/utterance id, so
			// in a pod running concurrent calls a join would be guesswork.
			// Self-contained lines make the analysis a single pass.
			ms.logger.Info("Utterance looked incomplete and user resumed speaking, abandoning response",
				"transcript", ContentForLog(transcript), "wait_ms", waitMs,
				"truly_incomplete", true, "horizon_assisted", horizonAssisted,
				"turno_model", "v6", "turno_label", turnoLabel,
				"p_complete", turnoState[0], "p_incomplete", turnoState[1],
				"p_backchannel", turnoState[2], "p_wait", turnoState[3],
				"p_end_200ms", turnoHorizon[0], "p_end_500ms", turnoHorizon[1],
				"p_end_800ms", turnoHorizon[2], "speech_frames", turnoFrames)
			ms.recordExperiment(turnoTurnCompletionExperiment, "v6", ms.openingUnitID(seq), nil,
				map[string]interface{}{"truly_incomplete": true, "wait_ms": waitMs,
					"horizon_assisted": horizonAssisted})
			ms.mu.Lock()
			if ms.confirmationGate == gate {
				ms.confirmationGate = nil
			}
			// Not dropped: the caller's next utterance is transcribed together with this one.
			ms.carry = &committedUtterance{audio: uttAudio, transcript: transcript, endedAt: uttEndedAt, gen: ms.payloadGen, seq: seq}
			ms.mu.Unlock()
			ms.resolvePendingBargeInFor(true)
			return
		case <-time.After(time.Duration(waitMs) * time.Millisecond):
			ms.mu.Lock()
			if ms.confirmationGate == gate {
				ms.confirmationGate = nil
			}
			ms.confirmWaitMs = time.Since(gateEnteredAt).Milliseconds()
			ms.mu.Unlock()
			// truly_incomplete=false: the lexical gate made us wait waitMs for
			// a continuation that never came. If Turno said "complete" here,
			// that wait was latency the horizon head could have saved. Note
			// this label means "did not resume within waitMs", not "the turn
			// was definitively over" -- a user resuming at waitMs+1 lands
			// here too, so it is a slightly optimistic negative.
			ms.logger.Info("Utterance looked incomplete but no continuation arrived, proceeding",
				"transcript", ContentForLog(transcript), "wait_ms", waitMs,
				"truly_incomplete", false, "horizon_assisted", horizonAssisted,
				"turno_model", "v6", "turno_label", turnoLabel,
				"p_complete", turnoState[0], "p_incomplete", turnoState[1],
				"p_backchannel", turnoState[2], "p_wait", turnoState[3],
				"p_end_200ms", turnoHorizon[0], "p_end_500ms", turnoHorizon[1],
				"p_end_800ms", turnoHorizon[2], "speech_frames", turnoFrames)
			ms.recordExperiment(turnoTurnCompletionExperiment, "v6", ms.openingUnitID(seq), nil,
				map[string]interface{}{"truly_incomplete": false, "wait_ms": waitMs,
					"horizon_assisted": horizonAssisted})
		case <-ctx.Done():
			// The last silent exit in this function, and the expensive one. The
			// turn sits here waiting to see whether the caller is going to carry
			// on, and anything that cancels the pipeline during that window used
			// to return with no log, no event and no reply — the turn simply
			// evaporated. From the outside that is indistinguishable from the
			// service being down, and from the logs it is indistinguishable from
			// nothing having happened at all: a session read
			//
			//   processUtterance: entered > Utterance discarded > processUtterance: entered
			//
			// and then stopped, with a correct transcript already in hand.
			ms.logger.Warn("Utterance abandoned: cancelled while waiting to see if the caller continued — no reply for this turn",
				"seq", seq, "transcript", ContentForLog(transcript), "wait_ms", waitMs,
				"ctx_err", ctx.Err())
			return
		}
	}

	if !eouLogged {
		ms.logEOUDecision(seq, result, transcript, "answer_now", 0, lexicalComplete, turnoState, turnoFrames, adaptMs)
	}

	// Barge-in confirmation gate: if this utterance tentatively interrupted a
	// still-speaking/processing bot, require at least MinWordsToInterrupt
	// words before committing to the interrupt — short interjections ("uh",
	// "yeah") that don't trip isLikelyNoise still shouldn't cut the bot off.
	// Below the threshold, resume instead of committing.
	//
	// Turno assist: if the bargein score peaked at/above
	// turnoBargeinAssistThr during this pending window, relax the word-count
	// requirement by turnoBargeinWordsRelief. This corroborates rather than
	// replaces the STT check — it can only ever lower the bar, never skip
	// it, and the echo check below still runs unmodified regardless.
	ms.mu.Lock()
	pendingBarge := ms.pendingBargeIn && ms.pendingBargeGen == ms.payloadGen
	pendingGen := ms.pendingBargeGen
	turnoPeak := ms.turnoBargeinPeakScore
	ms.mu.Unlock()
	if pendingBarge && ms.dropOverOpening(seq, duration) {
		ms.logger.Info("Short speech over the opening's first second: opening goes on, not answered",
			"transcript", ContentForLog(ownTranscript), "audio_duration_ms", duration.Milliseconds())
		ms.resolvePendingBargeInFor(true)
		return
	}
	if pendingBarge {
		minWords := ms.orch.conf().MinWordsToInterrupt
		if listen != nil {
			minWords = 0 // a single word over the agent's "tell me" is the first piece
		}
		if ms.overCheckIn() {
			minWords = 0 // "are you still there?" is answered with one word (short_replies.go)
		}
		effectiveMinWords := minWords
		turnoAssisted := ms.turno != nil && turnoPeak >= ms.turnoBargeinAssistThr
		if turnoAssisted {
			effectiveMinWords -= ms.turnoBargeinWordsRelief
			if effectiveMinWords < 0 {
				effectiveMinWords = 0
			}
		}
		// The words of the turn being answered. For the continuation of a held turn that is the whole turn: the
		// caller had resumed, so the end-of-turn wait abandoned the held turn's reply and left it to this utterance,
		// and nothing of that turn is being interrupted. Counting the continuation alone ("11." after "How does
		// Locke compared to?") called it a one-word barge-in and the false alarm dropped the held turn with it: no
		// reply, and nothing to resume (2026-10-22, live, a sentence the VAD split in two). The echo check below
		// still judges the continuation's own words.
		gateWords := ownTranscript
		if carryBase != nil {
			gateWords = transcript
		} else {
			// The same over a reply the caller barely heard (bargeBaseLocked: this utterance continues the one
			// that reply answers) when a false alarm would resume nothing of it: the play-through transport stops
			// a reply after 400 ms of the caller's speech, before this gate runs, so a one-word "Tuesday." after
			// "I'd like to book an appointment for" was rejected, the stopped reply could not resume, and the
			// caller heard half a sentence and then silence ("False alarm over a reply that cannot be resumed",
			// 2026-10-22, live). While the reply would resume, the gate still keeps a "yeah" from cutting it off.
			ms.mu.Lock()
			now := time.Now()
			if bb := ms.bargeBaseLocked(now, seq, true); bb != nil && !ms.replyWillResumeLocked(now) {
				gateWords = strings.TrimSpace(bb.transcript + " " + ownTranscript)
			}
			ms.mu.Unlock()
		}
		if effectiveMinWords > 0 && countWords(gateWords) < effectiveMinWords {
			// Keep the two-word guard for short noise/backchannels, but do
			// not make a sustained one-word command impossible to use. With
			// the current VAD hangover, a real "yes", "no", or "stop" turn
			// remains active long enough to qualify here; brief noise still
			// resolves as a false barge-in.
			if !acceptsSustainedSingleWordBargeIn(gateWords, duration) {
				ms.logger.Info("Barge-in below MinWordsToInterrupt, resuming bot",
					"transcript", ContentForLog(gateWords), "word_count", countWords(gateWords),
					"audio_duration_ms", duration.Milliseconds(), "held_turn", carryBase != nil)
				ms.keepShortAside(ownTranscript)
				ms.resolvePendingBargeInFor(true)
				ms.answerShortReplyLater()
				return
			}
		} else if turnoAssisted && countWords(gateWords) < minWords {
			ms.logger.Info("Turno assist relaxed MinWordsToInterrupt",
				"transcript", ContentForLog(gateWords), "word_count", countWords(gateWords),
				"turno_bargein_peak", turnoPeak)
		}
		// Echo check: client-side echo cancellation (browser WebRTC AEC, requested by the SDK's
		// getUserMedia constraints) is best-effort, not a guarantee — it can still let the bot's
		// own voice bleed back into the mic, especially over speaker playback rather than
		// headphones. Confirming that bleed as a real barge-in cuts the bot off mid-sentence and
		// starts a new turn on the echoed fragment, which is what shows up in production as the
		// bot restarting or re-saying itself.
		//
		// This used to compare the STT transcript against ms.lastResponseText by word overlap.
		// Production logs showed it inconsistent: in the same burst, the identical "Hola." echo
		// of the opening greeting was caught for some simultaneous sessions and not for others —
		// a short bot utterance leaves little room for the STT errors a bleed-through echo
		// commonly carries (network/codec artifacts, a second STT pass on already-synthesized
		// audio) before word overlap drops below the accept threshold. It also cannot fire until
		// STT produces a transcript at all.
		//
		// isLikelyAcousticEcho (echo_correlation.go) makes a different, more direct claim: is the
		// near-end audio captured during this pending window well-explained as a delayed,
		// attenuated copy of audio the bot is known to have just played — amplitude-envelope
		// correlation against the bot's own recent output, needing neither STT nor a trained
		// model. The text check counts too, with acoustic support (echoVerdict). Neither can call
		// speech an echo when the agent was silent while it began (correlateEnvelopesFrom), and a
		// veto never drops the caller into silence: settleEchoVeto resumes the reply, joins the
		// utterance to the one before it, or says again what the echo cost.
		if !ms.orch.conf().DisableEchoVeto {
			ms.mu.Lock()
			currentlySpeaking := ms.lastResponseText
			replySoFar := ""
			if ms.echoReplyGen == pendingGen {
				replySoFar = ms.echoReplyText
			}
			ms.mu.Unlock()
			acoustic := ms.acousticEchoCheck(pendingGen)
			textEcho := isLikelyEcho(ownTranscript, currentlySpeaking) || isLikelyEcho(ownTranscript, replySoFar)
			ms.logger.Info("Echo check",
				"acoustic_echo", acoustic.echo, "acoustic_score", acoustic.score,
				"acoustic_lag_ms", acoustic.lagMs, "acoustic_near_frames", acoustic.nearFrames, "acoustic_threshold", acoustic.threshold,
				"acoustic_unsourced_score", acoustic.unsourcedScore,
				"text_echo", textEcho, "transcript", ContentForLog(ownTranscript), "bot_was_saying", ContentForLog(currentlySpeaking))
			soundAlone := acoustic.echo && echoSoundAloneVetoes(acoustic)
			if acoustic.echo && !textEcho && !soundAlone {
				ms.logger.Info("Echo check: matched on sound alone, the words are not the agent's: answered",
					"score", acoustic.score, "lag_ms", acoustic.lagMs, "near_frames", acoustic.nearFrames,
					"transcript", ContentForLog(ownTranscript), "bot_was_saying", ContentForLog(currentlySpeaking))
			}
			if echo, method := echoVerdict(soundAlone, acoustic.score, textEcho); echo {
				if !ms.settleEchoVeto(ctx, seq, pendingGen, pendingBarge, carryBase != nil, method, acoustic, textEcho,
					ownTranscript, currentlySpeaking) {
					return
				}
			}
		}
	}
	ms.mu.Lock()
	ms.ckGateMs = time.Since(ms.sttEndTime).Milliseconds()
	ms.mu.Unlock()

	// The barge-in checks accepted this as real speech. If the caller had heard next to nothing of
	// the reply they spoke over, this utterance continues their previous one: join them.
	if carryBase == nil {
		ms.mu.Lock()
		bargeBase := ms.bargeBaseLocked(time.Now(), seq, pendingBarge)
		ms.mu.Unlock()
		if bargeBase != nil {
			// Ground truth for the end-of-turn verdicts: the caller went on talking over the reply to their previous
			// utterance before hearing much of it, so that turn was answered mid-sentence. Filed under the earlier
			// turn's unit, beside the eou and lexical verdict recorded for it, as the gate's own resume label is.
			ms.recordExperiment(turnoTurnCompletionExperiment, "v6", ms.openingUnitID(bargeBase.seq), nil,
				map[string]interface{}{"truly_incomplete": true, "via": "spoke_over_reply"})
			ms.session.mu.Lock()
			_, tailOK := mergeableTail(ms.session.Context)
			ms.session.mu.Unlock()
			if tailOK {
				if merged, joined, ok := ms.mergeBarge(ctx, bargeBase, audioData, ownTranscript, joint); ok {
					transcript = merged
					uttAudio = joined
					revisedFrom = bargeBase
				}
			}
		}
	}

	// Real, sufficient speech — commit to the interrupt now (cancels the old
	// pipeline, records what the caller actually heard, emits Interrupted). No-op if
	// there was no pending barge-in for this generation. When merging, the reply the
	// caller barely heard is dropped rather than truncated.
	if revisedFrom != nil {
		ms.mu.Lock()
		ms.mergeOnConfirm = true
		ms.mu.Unlock()
	}
	ms.confirmBargeInIfPending()
	if revisedFrom != nil {
		ms.mu.Lock()
		ms.mergeOnConfirm = false
		ms.mu.Unlock()
	}

	ms.mu.Lock()
	ms.ckBargeMs = time.Since(ms.sttEndTime).Milliseconds()
	ms.mu.Unlock()

	if ms.userProfile.HasBaseline() {
		wc := countWords(transcript)
		ms.userProfile.RecordUtterance(wc, int(duration.Milliseconds()), 0)
	}

	// Accepted as the caller's: its level is theirs (background_speech.go). Off: nothing is measured.
	ms.noteCallerLevel(audioData)

	if revisedFrom != nil && ms.session.reviseLastUserTurn(transcript) {
		ms.emit(TranscriptRevised, RevisedTranscript{Previous: revisedFrom.transcript, Text: transcript})
	} else {
		if revisedFrom != nil {
			ms.logger.Warn("Continuation: context changed before the merge could be applied; recording it as a new turn",
				"previous", ContentForLog(revisedFrom.transcript), "merged", ContentForLog(transcript))
		}
		ms.emit(TranscriptFinal, transcript)
		ms.session.AddMessage("user", ms.withShortAsides(transcript))
	}
	ms.mu.Lock()
	ms.lastUtt = &committedUtterance{audio: uttAudio, transcript: transcript, endedAt: uttEndedAt, gen: ms.payloadGen, seq: seq}
	ms.mu.Unlock()

	// If a newer utterance already arrived, skip LLM — the newest
	// utterance's pipeline will see all accumulated context.
	ms.mu.Lock()
	currentSeq = ms.utteranceSeq
	ms.mu.Unlock()
	if currentSeq > seq {
		ms.logger.Info("Skipping LLM for older utterance",
			"seq", seq, "currentSeq", currentSeq)
		return
	}

	ms.beginAnswer(ctx, seq, transcript)

	switch ms.directed(ctx, transcript) {
	case directedChanged:
		if ms.speculator != nil {
			ms.noteSpecOutcome("director_changed", true)
			ms.speculator.Cancel() // the guess answered from where the call no longer is
		}
		ms.runLLMAndTTS(ctx, transcript)
	default: // the guess stands, or was asked again early from where the call now is (turn_director.go)
		if !ms.trySpeculativeResponse(ctx, transcript) {
			ms.runLLMAndTTS(ctx, transcript)
		}
	}

	// Log latency breakdown for observability
	bd := ms.GetLatencyBreakdown()
	ms.logger.Info("utterance_latency",
		"stt_ms", bd.STT,
		"llm_ms", bd.LLM,
		"tts_first_ms", bd.LLMToTTSFirstByte,
		// ttfa_ms: true time-to-first-audio since the user actually
		// stopped speaking (userSpeechEnd -> first TTS byte) — this was
		// computed (UserToTTSFirstByte) but never logged; everything else
		// here is a narrower sub-interval of it (llm_ms is LLM-only,
		// tts_first_ms is LLM-end-to-TTS-first-byte, neither includes the
		// VAD hangover + STT time that comes first). This is the number
		// that answers "how fast does it respond after I stop talking".
		"ttfa_ms", bd.UserToTTSFirstByte,
		"tts_total_ms", bd.TTSTotal,
		"e2e_ms", bd.UserToPlay,
		"bot_start_ms", bd.BotStartLatency,
		"transcript", ContentForLog(transcript),
	)
}

func (ms *ManagedStream) runLLMAndTTS(ctx context.Context, transcript string) {
	rCtx, rCancel := context.WithCancel(ctx)

	// Two measurements, not one: how long it took to REACH here from the end of STT, and how long
	// the lock itself took once here. They fail for different reasons — the first is work in the
	// gate, the second is contention with a turn that is still speaking — and a single number
	// cannot tell them apart.
	enteredAt := time.Now()
	ms.mu.Lock()
	lockWait := time.Since(enteredAt)
	if ms.pipelineCancel != nil {
		ms.pipelineCancel()
	}
	ms.pipelineCancel = rCancel
	ms.pipelineCtx = rCtx
	ms.payloadGen++
	gen := ms.payloadGen
	ms.responseTrigger = responseTriggerFor(transcript)
	switch {
	case transcript == silenceTimeoutTrigger:
		ms.checkInGen = gen
		ms.checkInsUnanswered++
	case ms.responseTrigger == "": // the caller's turn: whatever was asked into the silence has its answer
		ms.givenTimeTurns++
		ms.checkInsUnanswered = 0
		ms.silenceBefore = nil
		ms.notHeardInRow = 0 // and their words arrived: the next time they do not is a first time in a row again
	}
	// Only a caller's turn has an sttEnd of its own to measure from. For a bot-initiated response
	// sttEndTime belongs to the previous caller turn, and the span to it is how long the caller has
	// been quiet, not how long anything took.
	if ms.responseTrigger == "" && !ms.sttEndTime.IsZero() {
		ms.ckPreLLMMs = enteredAt.Sub(ms.sttEndTime).Milliseconds()
	}
	ms.ckLockMs = lockWait.Milliseconds()
	ms.mu.Unlock()

	defer rCancel()

	// A recording notice still owed is the head of this reply, said now so that it plays while the model writes the
	// rest (recording_notice.go).
	ms.speakRecordingNoticeIfDue(rCtx, gen)

	// BotThinking is NOT emitted here even though gen is already known — see the comment on the
	// emission inside speakText's discard check for why: this generation may still be thrown away
	// below (caller resumed before playback started), and telling the client about it this early
	// makes it stop real, currently-playing audio for a reply that might never arrive.
	// Work from here is discardable: if the caller resumes before playback
	// starts, everything after this point is thrown away.
	ms.mu.Lock()
	ms.discardStart = time.Now()
	ms.mu.Unlock()
	ms.llmStartTime = time.Now()
	// runStreamingLLM below only sets llmEndTime the first time it's zero
	// (capturing first-token arrival, not stream completion) — but that
	// guard never gets reset between turns, so from the second turn of a
	// call onward it kept the very first turn's value forever, making
	// every later llmEndTime - llmStartTime go strongly negative. Reset it
	// here so each turn's "first token" gets captured fresh.
	ms.llmEndTime = time.Time{}
	// Same reset, same reason, for ttsFirstChunkTime: it must capture only
	// the FIRST audio byte of this turn's response. speakText is called
	// once per sentence for multi-sentence responses, so without this
	// reset (and the matching fix removing speakText's own unconditional
	// overwrite — see there), a later sentence's start time silently
	// replaced the real first-byte timestamp, making ttfa_ms/tts_first_ms
	// measure "time to the LAST sentence" instead of the first — inflating
	// reported TTS latency by however long the earlier sentences took to
	// finish playing, on every multi-sentence reply.
	ms.ttsFirstChunkTime = time.Time{}
	// Reset with it: they are two ends of the same measurement and must come
	// from the same turn.
	ms.ttsStartTime = time.Time{}
	// Reset with them: turnAudioBytes accumulates across every sentence of THIS turn, same lifetime
	// as ttsStartTime above — see its field comment.
	ms.turnAudioBytes = 0
	ms.segIdx, ms.segPrevTrailMs = 0, 0

	if sProvider, ok := ms.orch.GetLLMProvider().(StreamingLLMProvider); ok {
		ms.mu.Lock()
		round := ms.specToolRound
		ms.specToolRound = nil
		sround := ms.specStreamRound
		ms.specStreamRound = nil
		ms.mu.Unlock()
		if sround != nil && sround.transcript == transcript {
			sProvider = &streamedRound{real: sProvider, round: sround}
		} else if sround != nil {
			sround.cancel() // taken for other words: nothing will read it
		}
		if round != nil && round.transcript == transcript && sround == nil {
			sProvider = &replayedRound{real: sProvider, text: round.text, calls: round.calls, tokens: round.tokens}
		}
		ms.runStreamingLLM(rCtx, sProvider, gen, transcript)
		return
	}

	response, err := ms.orch.GetLLMProvider().Complete(rCtx, ms.llmMessages(transcript), ms.toolsOffered(transcript))
	if err != nil {
		ms.mu.Lock()
		if ms.state != StateInterrupted {
			ms.state = StateIdle
		}
		ms.mu.Unlock()
		if rCtx.Err() == nil {
			ms.emit(ErrorEvent, fmt.Sprintf("LLM error: %v", err))
		}
		return
	}

	// Non-streaming providers (Anthropic, OpenAI) signal a tool call by
	// returning a "[TOOL_CALLS] <json>" marker string instead of invoking a
	// callback, since they don't implement StreamingLLMProvider. Previously
	// this marker was never checked here — it went straight to speakText, so
	// the caller heard the tool-call JSON read aloud verbatim and the tool
	// itself never ran.
	if calls, isToolCall := parseToolCallMarker(response); isToolCall {
		ms.handleNonStreamingToolCalls(rCtx, gen, transcript, calls)
		return
	}

	ms.llmEndTime = time.Now()
	ms.lastResponseText = response
	ms.spokenTextPrefix = ""
	ms.spokenTextLocked = false
	// responseChunksSent is truncateSpokenContext's signal for "did this
	// response actually play any audio before being interrupted" (see the
	// chunksSent==0 branch there). It was never reset per-turn anywhere in
	// this file — only ever incremented in speakText's chunk callback — so
	// once any earlier turn in the session had delivered at least one audio
	// chunk, the counter stayed >=1 for the rest of the call. A LATER turn
	// interrupted before its own TTS produced a single byte was then wrongly
	// treated as "something was spoken", and its never-spoken assistant
	// message was left in context instead of being removed. Reset here,
	// alongside the neighboring per-turn resets above, so the counter
	// reflects only the response about to be spoken.
	ms.responseChunksSent = 0
	ms.session.AddMessage("assistant", response)
	ms.emitBotResponse(response)

	// Full-response TTS (single pass, no sentence pipelining — avoids residual audio on interrupt)
	ms.speakText(rCtx, response, gen)
	ms.withdrawUnheardReply(gen, response)
}

func (ms *ManagedStream) speakText(ctx context.Context, text string, gen int) {
	ms.speakTextWith(ctx, text, gen, nil)
}

// speakTextWith is speakText; feed (non-nil only with mid-sentence arrivals, arrivals.go) is the stream's arrival
// feeder: once the provider's stream has delivered its first audio, the reply's next sentences are handed to it while
// it speaks, and its audio is placed on those sentences for spoken truth.
func (ms *ManagedStream) speakTextWith(ctx context.Context, text string, gen int, feed *arrivalFeed) {
	// A multi-sentence response is queued and spoken one sentence per
	// speakText call. If the turn's pipeline was already cancelled (e.g. the
	// user interrupted during the gap between two sentences — see
	// handleInterrupt's pipelineCtx check) by the time a later sentence's
	// turn comes up, don't speak it: without this, an interrupt landing
	// between sentences stopped emitting further audio for the CURRENT
	// sentence but still went on to speak every queued sentence after it,
	// since nothing here checked whether the pipeline had already been torn
	// down before starting a new one.
	if ctx.Err() != nil {
		// Say so. This return is correct but it was silent, and silent is what
		// made it untraceable: an utterance would be transcribed, answered, and
		// then produce no audio and no log line at all — the caller hears
		// nothing and the turn leaves no evidence it existed. Four turns of one
		// live call ended here or at the AudioChunk state gate with nothing
		// recorded anywhere.
		ms.logger.Info("Not speaking: pipeline already cancelled for this turn",
			"gen", gen, "text_len", len(text), "reason", ctx.Err().Error())
		return
	}
	if ms.session != nil {
		if reason := unspeakableReply(text, ms.session.GetTools()); reason != "" {
			ms.logger.Warn("Not speaking: the reply text is not speech", "reason", reason, "gen", gen, "text", ContentForLog(text))
			return
		}
	}

	// Prosody processor: disabled — it modifies text in unpredictable ways
	// (adds filler words, inserts "...", changes pacing) which causes the TTS
	// model to skip or repeat words. Raw LLM text goes directly to TTS.

	// Post-interrupt backoff: if the user just barged in, wait a bit before
	// speaking so we don't talk over them (Vapi backoffSeconds pattern).
	// Measured from the interrupt itself, not from now — the STT+LLM work
	// already done to get here usually covers most or all of this window,
	// so this rarely adds its configured value in full on top.
	// A recording notice from an earlier generation that is still playing, uncut, plays out first (recording_notice.go).
	ms.waitForRecordingNotice(ctx, gen)
	if ctx.Err() != nil {
		ms.logger.Info("Not speaking: pipeline context cancelled while the recording notice played out",
			"gen", gen, "text_len", len(text))
		return
	}

	backoff := ms.orch.conf().PostInterruptBackoff
	ms.mu.Lock()
	sinceInterrupt := time.Since(ms.interruptedAt)
	ms.mu.Unlock()
	if backoff > 0 && sinceInterrupt > 0 && sinceInterrupt < backoff {
		ms.logger.Info("Post-interrupt backoff: delaying speech",
			"since_interrupt_ms", sinceInterrupt.Milliseconds(), "backoff_ms", backoff.Milliseconds())
		time.Sleep(backoff - sinceInterrupt)
	}

	// The late "did the user actually finish talking" recheck that onVADEnd
	// documents and depends on. Generation deliberately starts without a
	// pre-generation wait — that wait was most of the old per-turn latency —
	// and the design rests on catching a resumed speaker here instead. The
	// check was described in onVADEnd but never implemented, so a caller who
	// started talking again during generation got spoken over: no bot audio
	// existed yet, so nothing registered as a barge-in, no interrupt fired,
	// the pipeline context stayed live, and playback began on top of them.
	//
	// Abandon rather than queue. This response answers a turn the caller has
	// already moved on from, and the utterance they are speaking now will
	// produce its own.
	//
	// Not for a voice held back as background (Config.ReplyOverBackground): it is dropped at its end and produces no reply,
	// so discarding this one for it left the caller in silence. If it turns out loud enough to be the caller, it barges
	// in on whatever is playing by then (takeFloor).
	ms.mu.Lock()
	userTalking := ms.callerSpeakingLocked()
	heldVoice := ms.vadSpeaking && ms.speechHeld
	ms.mu.Unlock()
	if userTalking && ms.holdBehindRecordingNotice(ctx, gen) {
		// The reply waited behind its recording notice while there was sound on the line (recording_notice.go).
		if ctx.Err() != nil {
			ms.logger.Info("Not speaking: pipeline context cancelled while the reply waited behind the recording notice",
				"gen", gen, "text_len", len(text))
			return
		}
		ms.mu.Lock()
		userTalking = ms.callerSpeakingLocked()
		ms.mu.Unlock()
	}
	if userTalking {
		// Charge the abandoned work to discarded_ms rather than letting it swell
		// unaccounted_ms on whichever turn eventually plays. This is what made
		// one turn read 3966ms with 3002ms unexplained: not a stall, but a
		// response built for a turn the caller talked over, then rebuilt.
		ms.mu.Lock()
		if !ms.discardStart.IsZero() {
			ms.discardedMs += time.Since(ms.discardStart).Milliseconds()
			ms.discardStart = time.Time{}
		}
		if ms.state == StateProcessing {
			ms.state = StateListening
		}
		discarded := ms.discardedMs
		ms.resumeDiscardGen = gen
		ms.mu.Unlock()
		ms.logger.Info("Discarding generated response: caller started speaking again before playback began",
			"gen", gen, "text_len", len(text), "discarded_ms_total", discarded)
		return
	}
	if heldVoice {
		ms.logger.Info("Background speech: the reply is spoken over a voice held back as background",
			"gen", gen, "text_len", len(text))
	}

	// Whatever the agent says first begins with the recording notice, and so does the reply after a notice that was
	// cut (recording_notice.go). A no-op for the notice's own call here: its generation is already saying it.
	ms.speakRecordingNoticeIfDue(ctx, gen)
	// Or, said inside the agent's own words (Config.RecordingNoticeNatural), it is part of this text.
	text = ms.weaveRecordingNotice(gen, text)
	if ctx.Err() != nil {
		ms.logger.Info("Not speaking: pipeline context cancelled while the recording notice was said",
			"gen", gen, "text_len", len(text))
		return
	}

	// BotThinking is emitted HERE, not at the top of runLLMAndTTS/trySpeculativeResponse/the
	// tool-call continuation goroutine where the generation is actually allocated, and that gap
	// is deliberate: the client SDK treats a "thinking" status as authoritative — on seeing a
	// higher generation number it bumps its own currentGeneration AND stops whatever is currently
	// playing immediately (handleBinaryMessage's own generation<currentGeneration check then
	// discards any straggling audio from the OLD generation as "ghost audio" — the client has no
	// way to un-ring that bell). Emitting this at generation-allocation time told the client to
	// stop real, valid, still-playing audio for a generation that might be discarded moments
	// later right here by the check above — the caller's own reply cut off mid-sentence, replaced
	// by silence, then eventually a DIFFERENT reply starting fresh once a real utterance finally
	// produces one. That is "the bot restarts itself" as heard from the browser, and it has
	// nothing to do with acoustic echo. Only a sentence that has passed the discard check above
	// is at all events going to play, so this is the earliest point the client can safely be told
	// a new generation exists. Harmless to call once per sentence of a multi-sentence reply: gen
	// only actually changes on the first one, so emitWithGen's own state==StateSpeaking dedupe
	// (via the eventual audio chunks) makes every later call here a no-op signal.
	ms.emitWithGen(BotThinking, nil, gen)

	if ms.userProfile.HasBaseline() {
		rate := ms.userProfile.GetSuggestedSpeechRate()
		ms.orch.SetTTSRate(rate)
	}

	sCtx, sCancel := context.WithCancel(ctx)
	defer sCancel()

	ms.mu.Lock()
	ms.ttsCancel = sCancel
	ms.botSpeakStart = time.Now()
	// Only the FIRST sentence of a turn sets ttsStartTime. speakText runs once
	// per sentence and used to overwrite it every time, while ttsFirstChunkTime
	// is captured once — so the two drifted apart within a turn and could even
	// end up from different turns, producing a tts_first_chunk_ms larger than
	// the whole e2e_ms it is supposedly part of (observed: 2029ms inside a
	// 1686ms turn, and a negative unaccounted_ms as a result). Reset per turn
	// alongside ttsFirstChunkTime, so this always means "start of synthesis for
	// this turn's first sentence".
	if ms.ttsStartTime.IsZero() {
		ms.ttsStartTime = ms.botSpeakStart
		// The turn's first sentence is the one the caller is waiting on; later ones synthesize while it plays.
		// The TTS provider may let it skip waiting for a batch to form (TurnOpener).
		sCtx = WithTurnOpener(sCtx)
	}
	ms.state = StateSpeaking
	// Tracks whatever's actively coming out of the speaker right now — used
	// to detect a barge-in that's actually an echo of the bot's own voice
	// (see isLikelyEcho in processUtterance). In the streaming path this is
	// the current sentence, not the full multi-sentence response, since
	// that's what's actually audible at any given moment.
	ms.lastResponseText = text
	ms.beginSegmentLocked(gen, text)
	ms.mu.Unlock()

	ms.endListeningOnSpeech(gen)
	ms.endGivenTimeOnSpeech(gen)
	ms.emitWithGen(BotSpeaking, nil, gen)

	isStreaming := ms.orch.GetProviders()["tts"] == "deepgram"

	jitterMs := 0
	if !isStreaming {
		if env := os.Getenv("JITTER_BUFFER_MS"); env != "" {
			if v, err := strconv.Atoi(env); err == nil && v >= 0 {
				jitterMs = v
			}
		}
	}

	frameSize := int(float64(ms.playbackRate)*0.06) * 2
	if frameSize <= 0 {
		frameSize = 5292
	}
	jitterTarget := int(float64(ms.playbackRate)*float64(jitterMs)/1000.0) * 2
	var jitterBuf []byte
	var started bool

	// Deliberately NOT setting ms.ttsFirstChunkTime here unconditionally —
	// speakText runs once per sentence for multi-sentence responses, and an
	// unconditional set here stomped whatever the first sentence's real
	// first-byte time was every time a later sentence started, silently
	// turning "time to first audio" into "time to the LAST sentence's
	// first audio". The IsZero()-guarded set inside the chunk callback
	// below is the only place this should be written; runLLMAndTTS resets
	// it to zero once per turn so that guard fires exactly once, on this
	// turn's true first byte.

	// Serialize TTS operations to prevent concurrent WS frame corruption.
	// Only one StreamSynthesize call per session at a time.
	ms.ttsMu.Lock()
	voice, lang := ms.session.GetCurrentVoice(), ms.session.GetCurrentLanguage()
	probe := newSegmentProbe(ms.playbackRate)
	segStart := time.Now()
	ms.mu.Lock()
	bytesBefore, segIdx, prevTrail := ms.turnAudioBytes, ms.segIdx, ms.segPrevTrailMs
	ms.segIdx++
	ms.mu.Unlock()
	// providerStream: the audio comes from the provider's stream (not a pre-rendered opening), which is what an arrival
	// joins. Set before the synthesis starts, read only in onChunk.
	providerStream := false
	onChunk := func(chunk []byte) error {
		probe.add(chunk)
		ms.mu.Lock()
		ms.lastAudioSentAt = time.Now()
		ms.responseChunksSent++
		ms.turnAudioBytes += int64(len(chunk))
		// Once the first audio chunk is delivered, mark the spoken prefix as
		// locked — the user has started hearing the response.
		if ms.spokenTextLocked == false && ms.lastResponseText == text {
			ms.spokenTextPrefix = text
			ms.spokenTextLocked = true
		}
		if feed != nil && providerStream {
			feed.attributeLocked(ms, gen, len(chunk))
		}
		ms.mu.Unlock()
		if feed != nil && providerStream {
			feed.start(ms, sCtx, gen, voice, lang)
		}

		if ms.ttsFirstChunkTime.IsZero() {
			ms.ttsFirstChunkTime = time.Now()
			ms.logTurnLatency()
		}

		if isStreaming {
			ms.emitFrames(chunk, frameSize, gen)
			return nil
		}

		if !started {
			jitterBuf = append(jitterBuf, chunk...)
			if len(jitterBuf) >= jitterTarget {
				started = true
				ms.emitFrames(jitterBuf, frameSize, gen)
				jitterBuf = nil
			}
			return nil
		}

		ms.emitFrames(chunk, frameSize, gen)
		return nil
	}

	// If this exact segment was already rendered during the hangover, play it instead of
	// synthesising it again. Same bytes, same callback, same bookkeeping — the only difference is
	// that the work happened before the turn was confirmed rather than after, which is the entire
	// saving. See prerender.go.
	var err error
	// Mouth shapes for this segment, moved from its own first sample to the reply's: the turn's audio before it
	// (bytesBefore, PCM16 at the playback rate), so they line up with the audio the client plays.
	var onVis func([]Viseme)
	if ms.wantVisemes.Load() && ms.playbackRate > 0 {
		base := float64(bytesBefore) / float64(2*ms.playbackRate)
		onVis = func(v []Viseme) {
			out := make([]Viseme, len(v))
			for i, x := range v {
				x.Start += base
				x.End += base
				out[i] = x
			}
			ms.emitWithGen(Visemes, out, gen)
		}
	}
	if pre, preVis := ms.prerender.take(text, voice, lang); pre != nil {
		ms.logger.Info("Speaking pre-rendered opening segment", "chunks", len(pre), "chars", len(text))
		if onVis != nil && len(preVis) > 0 {
			onVis(preVis)
		}
		for _, c := range pre {
			if sCtx.Err() != nil {
				break
			}
			if e := onChunk(c); e != nil {
				err = e
				break
			}
		}
	} else {
		providerStream = true
		err = ms.orch.SynthesizeStreamVisemes(sCtx, text, voice, lang, onChunk, onVis)
	}
	ms.ttsMu.Unlock()
	segText, arrived := text, 0
	if feed != nil {
		feed.finish(sCtx.Err() != nil)
		if err == nil && sCtx.Err() == nil {
			ms.mu.Lock()
			feed.settleLocked(ms, gen)
			ms.mu.Unlock()
		}
		segText, arrived = feed.joined(), feed.arrived()
	}
	ms.logTTSSegment(probe, segText, string(lang), segIdx, bytesBefore, prevTrail, segStart, sCtx.Err() != nil, arrived)

	if !started && len(jitterBuf) > 0 {
		ms.emitFrames(jitterBuf, frameSize, gen)
	}

	if err != nil && sCtx.Err() == nil {
		ms.emit(ErrorEvent, fmt.Sprintf("TTS error: %v", err))
	}

	ms.mu.Lock()
	if ms.state != StateInterrupted {
		ms.state = StateIdle
	}
	ms.ttsCancel = nil
	ms.ttsEndTime = time.Now()
	// Inactivity is measured from when the caller can actually respond — which, for audio still
	// queued or playing on the client, is not NOW. This used to be plain time.Now(), which is the
	// moment the SERVER finished GENERATING and SENDING this turn's audio, not the moment the
	// CLIENT finishes PLAYING it. Synthesis runs faster than real time (RTF < 1), and speakText is
	// called once per sentence with no wait for client-side playback between calls, so on a long,
	// multi-sentence reply the server can finish sending well before the client finishes playing it
	// back. monitorInactivity's silence timeout was then measured from that too-early timestamp: on
	// a response long enough, its full silence-timeout window could elapse while the caller was
	// still mid-story, and the nudge fired its own "want more?" reply on top of audio that was
	// still playing — reported repeatedly as the bot interrupting and restarting itself.
	//
	// turnAudioBytes (reset once per turn, accumulated across every sentence — see its field
	// comment) times the playback rate approximates when the client will actually finish playing
	// everything sent so far, counting from ttsStartTime (this turn's first byte). Only ever
	// advances lastActivityAt, never regresses it — a short reply must not un-defer whatever a
	// longer, still-in-flight one already pushed forward, and playbackRate <= 0 (misconfigured)
	// degrades to the old now-only behaviour rather than dividing by zero.
	estimatedPlayEnd := time.Now()
	if ms.playbackRate > 0 {
		playDur := time.Duration(ms.turnAudioBytes) * time.Second / time.Duration(int64(ms.playbackRate)*2)
		if candidate := ms.ttsStartTime.Add(playDur); candidate.After(estimatedPlayEnd) {
			estimatedPlayEnd = candidate
		}
	}
	if estimatedPlayEnd.After(ms.lastActivityAt) {
		ms.lastActivityAt = estimatedPlayEnd
	}
	ms.mu.Unlock()
}

func (ms *ManagedStream) emitFrames(data []byte, frameSize, gen int) {
	// Turno's far-end channel. The echo check's own copy is fed later, where each chunk goes on
	// the playout clock (emitWithGen), so it lines up with what the caller's speaker plays.
	if ms.turno != nil {
		farChunk16k := data
		if ms.playbackRate != 16000 {
			farChunk16k = resampleTo16k(data, ms.playbackRate)
		}
		ms.noteFarEndAudio(farChunk16k)
	}
	for i := 0; i < len(data); i += frameSize {
		end := i + frameSize
		if end > len(data) {
			end = len(data)
		}
		c := make([]byte, end-i)
		copy(c, data[i:end])
		ms.emitWithGen(AudioChunk, c, gen)
	}
}

func (ms *ManagedStream) handleInterrupt() {
	// Capture state BEFORE cancelling anything: cancelPipeline()'s cancel()
	// calls wake the in-flight TTS/pipeline goroutine, whose own cleanup
	// path (reacting to ctx.Done()) can win the race to grab ms.mu and reset
	// ms.state to something other than Speaking/Processing before this
	// function gets to read it below. That race meant "was this actually
	// interrupting something" sometimes read the POST-cancellation state
	// instead of the state at the moment the interrupt was requested — the
	// Interrupted event would silently never fire, which is what a real
	// barge-in on a call looks like getting dropped (bot doesn't stop, or
	// the next turn starts from stale state).
	ms.mu.Lock()
	oldState := ms.state
	// A multi-sentence response is synthesized one speakText() call per
	// sentence, and each call resets ms.state to StateIdle the moment its
	// own sentence finishes — so oldState can genuinely read Idle while the
	// turn as a whole is still very much in flight, waiting on the next
	// sentence. Checking pipelineCtx (un-Done for the turn's full duration,
	// not just one sentence of it) alongside oldState catches an interrupt
	// landing in exactly that gap, which oldState alone would silently miss
	// — the bot would keep talking through the rest of the response with no
	// Interrupted event ever firing.
	hadActiveTurn := ms.pipelineCtx != nil && ms.pipelineCtx.Err() == nil
	ms.state = StateInterrupted
	ms.interruptedAt = time.Now()
	// An interrupt is final. Anything held for a possible resume belongs to the
	// response being cut off, and must never surface on a later turn.
	ms.discardHeldAudioLocked()
	// Spoken truth: what the caller actually heard of the reply being cut off (spoken_truth.go).
	// Read before cancelling, so the streaming path sees it once its context is done.
	truthGen := ms.payloadGen
	now := time.Now()
	truth, hasTruth := ms.spokenTruthLocked(now)
	if ms.truthAppliedGen == truthGen {
		// Already recorded when the caller started speaking over the reply (noteSpeechOverPlayout).
		hasTruth = false
	}
	// Synthesis finishes long before playback does, so "no turn in flight" does not mean "nothing
	// playing": audio still on the caller's playout clock is being cut off too.
	playingOut := (ms.playout.gen == truthGen || ms.playout.gen > ms.playoutStoppedGen) && ms.playout.end.After(now)
	ms.settleRecordingNoticeOnInterruptLocked(truthGen, now)
	ms.playoutStoppedGen = ms.playout.gen
	ms.mu.Unlock()

	ms.cancelPipeline()

	// The model must remember only what the caller heard. A reply is committed to context once it
	// is synthesized — long before it has played — so without this it "remembers" having said all
	// of it.
	if hasTruth {
		ms.applySpokenTruthToContext(truthGen, truth)
	}

	if oldState == StateSpeaking || oldState == StateProcessing || hadActiveTurn || playingOut {
		ms.drainAudioChunks()
		ms.mu.Lock()
		gen := ms.payloadGen
		ms.mu.Unlock()
		ms.emitWithGen(Interrupted, nil, gen)
		if hasTruth {
			// Every transcript got the whole reply as a BotResponse; this corrects it.
			ms.emitWithGen(BotResponseTruncated, truth, gen)
		}
	}
}

// injectRagContext retrieves knowledge-base context for this turn and puts it
// in front of the model BEFORE the LLM call.
//
// It used to run in a detached goroutine "so it doesn't block the turn", which
// meant the retrieved context landed in the session at an arbitrary point —
// usually after the LLM call it was meant to inform had already been made. The
// turn it was retrieved for did not see it. Retrieval that arrives after the
// answer is not retrieval-augmented generation; it is a race the model usually
// loses.
//
// So this is synchronous, and bounded instead: the provider carries its own
// timeout (a few hundred milliseconds) and returns empty rather than erroring
// when nothing matches. The cost is real and it is on the critical path, which
// is the honest trade — it replaces a tool call that cost an entire extra LLM
// round trip plus a filler utterance to cover the gap.
// beginAnswer starts the answer to committed utterance seq: the dead-air guard's clock first, so it times the caller's
// wait from the commit, then the turn-time knowledge lookup (injectRagContext), which can run inline on the critical path.
// The guard used to be armed after the lookup: with a 700 ms lookup and a 400 ms guard the sound came 1.1 s after the
// commit while the log said since_commit_ms 401 (found by Sadiq's agents against a slow knowledge base, 2026-11-30).
func (ms *ManagedStream) beginAnswer(ctx context.Context, seq int, transcript string) {
	ms.armDeadAirGuard(seq)

	// Turn-time RAG: if a RAG provider is configured, retrieve relevant context
	// for the user's transcript and inject it into context before the LLM call
	// (LiveKit pattern — avoids extra tool round-trips).
	ms.injectRagContext(ctx, transcript)

	ms.mu.Lock()
	ms.ckCacheMs = time.Since(ms.sttEndTime).Milliseconds()
	ms.mu.Unlock()
}

func (ms *ManagedStream) injectRagContext(ctx context.Context, transcript string) {
	if ms.orch == nil || ms.orch.rag == nil {
		return
	}
	ms.mu.Lock()
	ms.knowledgeFromSeed = false
	ms.mu.Unlock()
	started := time.Now()
	// The speculative seed retrieved for these words already (seedKnowledge): reuse it, off the critical path.
	ms.mu.Lock()
	sk := ms.specKnowledge
	ms.specKnowledge = nil
	ms.mu.Unlock()
	if sk != nil && sameUtterance(sk.seed, transcript) {
		if sk.content != "" {
			ms.session.SetKnowledgeContext(knowledgeMessage(sk.content))
		}
		ms.mu.Lock()
		ms.knowledgeFromSeed = true
		ms.mu.Unlock()
		ms.logger.Info("RAG context from the speculative seed", "context_len", len(sk.content), "retrieved_ms_before", time.Since(sk.at).Milliseconds())
		return
	}
	contextText, err := ms.orch.rag.Retrieve(ctx, transcript)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		// A knowledge base that is down must cost this turn its context, not
		// the turn itself. The model answers from its prompt.
		ms.logger.Warn("RAG retrieval failed, answering without knowledge context",
			"error", err, "elapsed_ms", elapsed)
		return
	}
	if contextText == "" {
		ms.logger.Info("RAG: nothing matched", "elapsed_ms", elapsed)
		return
	}
	// A system message, not a user one: this is reference material the model
	// may use, not something the caller said.
	ms.session.SetKnowledgeContext(knowledgeMessage(contextText))
	ms.logger.Info("RAG context injected",
		"query_len", len(transcript), "context_len", len(contextText), "elapsed_ms", elapsed)
}

func (ms *ManagedStream) cancelPipeline() {
	ms.mu.Lock()

	// Abort TTS while still holding ms.mu to prevent a new utterance
	// from acquiring a connection (via speakText → StreamSynthesize)
	// before we close the old one. Without this guard, Abort() can
	// close a connection that a concurrent utterance just opened,
	// causing "received unknown opcode" frame corruption.
	if ms.orch != nil && ms.orch.tts != nil {
		ms.orch.tts.Abort()
	}

	pCancel := ms.pipelineCancel
	tCancel := ms.ttsCancel
	ms.pipelineCancel = nil
	ms.pipelineCtx = nil
	ms.ttsCancel = nil
	ms.mu.Unlock()

	if pCancel != nil {
		pCancel()
	}
	if tCancel != nil {
		tCancel()
	}
}

func (ms *ManagedStream) drainAudioChunks() {
	deadline := time.Now().Add(100 * time.Millisecond)
	var controlEvents []OrchestratorEvent

	for {
		select {
		case ev := <-ms.events:
			if ev.Type != AudioChunk {
				controlEvents = append(controlEvents, ev)
			}
		default:
			goto DrainDone
		}
		if time.Now().After(deadline) {
			goto DrainDone
		}
	}
DrainDone:
	// Same eventsMu guard as emitWithGen/emitBackchannel: a concurrent
	// Close() may have closed ms.events between the drain loop above and
	// this resend.
	ms.eventsMu.Lock()
	defer ms.eventsMu.Unlock()
	if ms.isClosed.Load() {
		return
	}
	for _, ev := range controlEvents {
		select {
		case ms.events <- ev:
		default:
		}
	}
}

func (ms *ManagedStream) Interrupt() {
	select {
	case ms.interruptChan <- struct{}{}:
	default:
	}
}

func (ms *ManagedStream) internalInterrupt() {
	ms.handleInterrupt()
}

func (ms *ManagedStream) Write(chunk []byte) error {
	if ms.held.Load() { // on hold (Hold): counted and logged when the hold ends
		ms.heldDropped.Add(1)
		return nil
	}
	buf := make([]byte, len(chunk))
	copy(buf, chunk)
	select {
	case ms.cmdChan <- buf:
	default:
		ms.logger.Warn("Write dropped audio", "len", len(chunk), "cmdChanFull", true)
	}
	return nil
}

func (ms *ManagedStream) IsVADSpeaking() bool {
	return ms.vadSpeaking
}

func (ms *ManagedStream) isLikelyNoise(result TranscriptionResult, audioDuration time.Duration) bool {
	if result.NoSpeechProb > 0.7 {
		return true
	}
	clean := strings.TrimSpace(result.Text)
	if clean == "" {
		return true
	}
	if audioDuration < 300*time.Millisecond && len(clean) <= 1 {
		return true
	}
	return false
}

// recogniserFillers are the short English phrases Parakeet emits when handed too
// little signal to work with. They are not transcription errors in the ordinary
// sense — nothing like them was said — they are what the model falls back to, and
// the same handful recurs across the industry ("thank you" above all). Most of them
// are also perfectly ordinary things for a caller to say, which is the whole
// difficulty: see recogniserFillerVerdict.
//
// Compared case-insensitively with surrounding punctuation stripped, so entries
// here carry none of their own.
var recogniserFillers = map[string]fillerKind{
	"thank you": fillerReply, "thanks": fillerReply, "you": fillerReply,
	"bye": fillerReply, "okay": fillerEveryLanguage, "ok": fillerEveryLanguage,
	"uh": fillerHesitation, "um": fillerHesitation, "hmm": fillerHesitation, "mm": fillerHesitation,
	"thanks for watching": fillerCaption, "thank you for watching": fillerCaption,
	"subtitles by the amara.org community": fillerCaption,
	// Added 2026-09-23 from a Spanish phone call: 280–700 ms fragments came back as each of
	// these, and "Yeah." was answered as a turn. Deliberately not "no" or "sí": both are words.
	"yeah": fillerReply, "yep": fillerReply, "i see": fillerReply, "i guess": fillerReply,
	"so i know": fillerReply, "i know": fillerReply, "oh": fillerReply, "so": fillerReply,
	"right": fillerReply, "alright": fillerReply, "all right": fillerReply,
}

// fillerKind is how plausible a filler phrase is as something a caller actually said.
type fillerKind int

const (
	// fillerReply: a short reply people really give ("okay", "thank you", "yeah").
	fillerReply fillerKind = iota + 1
	// fillerHesitation: a sound made while thinking. Never a turn on its own.
	fillerHesitation
	// fillerCaption: subtitle-corpus boilerplate nobody says in under a second.
	fillerCaption
	// fillerEveryLanguage: a reply that is a word in every language served ("okay"). Asking a
	// Spanish caller to repeat their "okay" threw a real answer back at them twice in one call
	// (2026-10-01: "Perdona, no te he oído bien" / "He dicho okay").
	fillerEveryLanguage
)

// fillerVerdict is what processUtterance does with a transcript.
type fillerVerdict int

const (
	fillerNone      fillerVerdict = iota // not a filler phrase: an ordinary turn
	fillerTurn                           // a filler phrase the caller plausibly said: an ordinary turn
	fillerDiscard                        // dropped; the agent carries on with what it was doing
	fillerAskRepeat                      // the recogniser failed on real speech: ask the caller to repeat
)

// recogniserFillerVerdict decides whether a filler-phrase transcript is something the caller said
// or something the recogniser made up. overAgent is whether the caller spoke over the agent — a
// tentative barge-in is pending, so dropping the utterance resumes the reply rather than leaving
// silence.
//
// Why it depends on who had the floor. The rule used to be the phrase and the audio length alone: in
// a non-English call always rejected; in English, rejected under 700 ms. Its justification was that
// a wrongly rejected "thanks" "costs one missed turn the caller can simply repeat". On a real English
// session (2026-09-23) it cost the whole conversation: a spoken "Okay", "Yeah" or "Thank you" runs
// 300–650 ms, so each one was dropped, the repeat was dropped the same way, and the agent sat silent
// through eight single-word turns in a row. The drop is deterministic; repeating never helps.
//
// Over the agent, dropping costs nothing — the reply resumes — and a short "yeah"/"okay" there is a
// backchannel, not a request for the floor. So every filler is dropped there, in any language. With
// the floor, silence is the worst answer this system can give, so:
//   - English (or auto-detect, where the caller may be speaking English): a reply-like filler is a
//     turn. The failure this guarded — a caller's opening word misheard as "Thank you" and answered
//     while their sentence continued — is now caught downstream: the continuation merge
//     (spoken_truth.go) joins the two halves and drops the barely-heard reply.
//   - Any other language: an English phrase is essentially never what was said (440 ms of a Spanish
//     caller's opening word came back as "Thank you."), but the caller did say something, so ask
//     them to repeat — at any length. It used to be dropped under a second, and on a Spanish call
//     (2026-09-24) a caller answering "¿cómo te llamas?" with just their name, 440 and 420 ms, got
//     "Yeah." and "Okay." back, both dropped: the agent said nothing to either, exactly the English
//     failure above. A short answer is still a whole answer. One short "¿Puedes repetirlo?" costs
//     little when the audio was only a noise the gates before this let through.
//
// Hesitations are never a turn by themselves. Caption boilerplate keeps the old corroboration: in
// English it counts only when the audio is long enough to have said it.
func recogniserFillerVerdict(transcript string, lang Language, audioDuration time.Duration, overAgent bool) fillerVerdict {
	norm := strings.ToLower(strings.TrimSpace(transcript))
	norm = strings.TrimFunc(norm, func(r rune) bool {
		return unicode.IsPunct(r) || unicode.IsSpace(r)
	})
	kind := recogniserFillers[norm]
	if norm == "" || kind == 0 {
		return fillerNone
	}
	english := lang.Base() == LanguageEn || lang == ""
	switch {
	case overAgent, kind == fillerHesitation:
		return fillerDiscard
	case kind == fillerEveryLanguage:
		return fillerTurn
	case !english:
		return fillerAskRepeat
	case kind == fillerCaption && audioDuration < 700*time.Millisecond:
		return fillerDiscard
	}
	return fillerTurn
}

func countWords(s string) int {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	return len(strings.Fields(s))
}

func acceptsSustainedSingleWordBargeIn(transcript string, duration time.Duration) bool {
	words := strings.Fields(transcript)
	if len(words) != 1 || duration < 600*time.Millisecond {
		return false
	}
	word := strings.TrimFunc(words[0], unicode.IsPunct)
	return len([]rune(word)) >= 2
}

// isLikelyEcho reports whether transcript looks like the mic picked up the
// bot's own currently-speaking text rather than the caller actually talking
// over it. There's no acoustic echo cancellation on telephony calls (Telnyx/
// Twilio), and the browser path only gets whatever the client's WebRTC AEC
// manages, so the bot's voice bleeding back into the mic is a real and
// common source of false barge-ins — confirming one cuts the bot off
// mid-sentence, which is what shows up in production as the bot restarting
// or re-saying the same sentence over and over.
func isLikelyEcho(transcript, currentlySpeaking string) bool {
	t := normalizeForEchoCompare(transcript)
	s := normalizeForEchoCompare(currentlySpeaking)
	if t == "" || s == "" {
		return false
	}
	if strings.Contains(s, t) {
		return true
	}
	// STT on a bleed-through echo is often imperfect — phone-network
	// compression plus speaker-to-mic bleed plus a second STT pass produces
	// real insertions/deletions/substitutions, not just noise. On telephony
	// (no client-side AEC at all — see the caller's comment) this is the
	// only thing standing between the bot's own echo and a self-triggered
	// interrupt, so it needs real tolerance for garbled transcripts rather
	// than a near-exact match. 0.6 (was 0.8) accepts more of that noise;
	// worth erring toward "it's an echo" here since the failure mode of
	// wrongly resuming instead of interrupting is `wait`/`stop` occasionally
	// not landing, while the failure mode of missing a real echo is the
	// bot audibly restarting/repeating itself.
	tWords := strings.Fields(t)
	if len(tWords) == 0 {
		return false
	}
	sWords := make(map[string]bool, len(tWords))
	for _, w := range strings.Fields(s) {
		sWords[w] = true
	}
	matched := 0
	for _, w := range tWords {
		if sWords[w] {
			matched++
		}
	}
	return float64(matched)/float64(len(tWords)) >= 0.6
}

// normalizeForEchoCompare lowercases s and keeps its words: apostrophes are dropped inside a word ("didn't" and
// "didn’t" both become "didnt"), every other punctuation mark separates words. It used to drop them all, which glued
// the words around a dash together: replies are full of em dashes, and "catch that—could you say it" became
// "catch thatcould you say it", so the echo "Didn't touch that. Could you say it?" matched 4 of 7 words, under the bar.
func normalizeForEchoCompare(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(r)
		case r == '\'' || r == '’' || r == 'ʼ':
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// echoTextAcousticFloor is the acoustic score under which a transcript made of the agent's own words is still taken
// for the caller. The text check alone cannot tell a caller repeating the agent from its echo, and the acoustic one
// misses echo the browser's canceller has distorted (it scores 0.5-0.75 where the canceller left a residual). Over 14
// days of production barge-ins to 2026-10-16, every transcript the text check flagged at an acoustic score from 0.5 up
// was the agent's own words coming back ("¿Quieres escuchar?" over "¿Quieres escuchar cómo suena nuestra voz…?",
// "Part of the studio are you?" over "What part of the studio are you looking at…"), and those were answered as the
// caller: the agent replying to itself. Under 0.5 the two flagged cases with no acoustic support stay the caller's.
const echoTextAcousticFloor = 0.5

// echoVerdict decides whether a barge-in is the agent's own voice: the acoustic match on its own, or the agent's own
// words with acoustic support. method is for the log.
func echoVerdict(acousticEcho bool, acousticScore float64, textEcho bool) (bool, string) {
	switch {
	case acousticEcho:
		return true, "acoustic"
	case textEcho && acousticScore >= echoTextAcousticFloor:
		return true, "text+acoustic"
	}
	return false, ""
}

type rmsProvider interface {
	LastRMS() float64
}

func (ms *ManagedStream) LastRMS() float64 {
	if ms.vad == nil {
		return 0
	}
	if rms, ok := ms.vad.(rmsProvider); ok {
		return rms.LastRMS()
	}
	return 0
}

func (ms *ManagedStream) IsUserSpeaking() bool {
	return ms.vadSpeaking
}

func (ms *ManagedStream) Events() <-chan OrchestratorEvent {
	return ms.events
}

func (ms *ManagedStream) SubmitToolResult(callID string, result string) {
	ms.clientToolResultsMu.Lock()
	ch, ok := ms.clientToolResults[callID]
	if ok {
		delete(ms.clientToolResults, callID)
	} else if callID != "" {
		// The ToolCall event is emitted before dispatchToolCall registers its waiter, so a client that
		// answers at once (the phone's transfer_call does, 2026-12-19) can get here first. The result was
		// dropped and the waiter timed out 10 s later: the transfer never dialled. Kept for the waiter.
		if ms.earlyToolResults == nil || len(ms.earlyToolResults) > 64 {
			ms.earlyToolResults = make(map[string]string)
		}
		ms.earlyToolResults[callID] = result
	}
	ms.clientToolResultsMu.Unlock()
	if ok {
		select {
		case ch <- result:
		default:
		}
	}
}

// splitSentences splits text into segments to synthesise, one per sentence, preserving the
// punctuation. Returns at least one segment.
//
// Only real sentence ends count: splitting at every '.' cut "a las 4 p.m." into three pieces and
// "3.14" into two, each becoming its own synthesis call — an audible gap between them, and too
// little text for the language token to condition, so a fragment came out English-sounding. A
// segment shorter than minSpokenSegment is joined to the next for the same reason. See
// sentence_boundary.go.
func splitSentences(text string) []string {
	var res []string
	rest := text
	for len(rest) > 0 {
		end := nextFlushPoint(rest, true, false, 0, minSpokenSegment)
		if end < 0 || end >= len(rest) {
			break
		}
		if s := strings.TrimSpace(rest[:end]); s != "" {
			res = append(res, s)
		}
		rest = strings.TrimLeft(rest[end:], " \t\n\r")
	}
	if s := strings.TrimSpace(rest); s != "" {
		res = append(res, s)
	}
	if len(res) == 0 {
		res = []string{text}
	}
	return res
}

func (ms *ManagedStream) Close() {
	ms.closeOnce.Do(func() {
		ms.isClosed.Store(true)
		ms.flushEOUOutcome()
		ms.logRecordingNoticeAtClose()

		ms.cancelPipeline()
		ms.cancel()

		// Give the audio goroutine a moment to notice ms.cancel() and stop feeding
		// Turno BEFORE the models are freed. This sleep used to come after the
		// Destroy calls, which meant a chunk already inside handleAudio could
		// reach turno.Step() on freed tensors and panic. Turno now refuses a Step
		// after Destroy rather than panicking, so this ordering is belt-and-braces
		// — but the right order is still this one, and depending on a guard to
		// paper over a known-wrong sequence is how the guard eventually gets
		// removed by someone who cannot see why it was there.
		time.Sleep(10 * time.Millisecond)

		// Clean up Turno models (gating instance + turn-completion shadow)
		if ms.turno != nil {
			ms.turno.Destroy()
		}
		if ms.turnoTurn != nil {
			ms.turnoTurn.Destroy()
		}
		ms.stopBackchannelShadow()

		// Closing under eventsMu (the same lock emit/emitBackchannel/
		// drainAudioChunks hold across their isClosed-recheck-and-send) makes
		// this safe without relying on the sleep above as the only guard: any
		// of those calls that started before this point either finishes its
		// send while holding eventsMu (channel still open) or observes
		// isClosed=true and returns before ever reaching the send.
		ms.eventsMu.Lock()
		close(ms.events)
		ms.eventsMu.Unlock()
	})
}

func (ms *ManagedStream) ExportLastUserAudio() (raw []byte, processed []byte) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.userAudio) == 0 {
		return nil, nil
	}
	rawCopy := make([]byte, len(ms.userAudio))
	copy(rawCopy, ms.userAudio)
	return rawCopy, rawCopy
}

type LatencyBreakdown struct {
	UserToSTT          int64
	UserToSTTStart     int64
	STT                int64
	STT_Internal       int64
	UserToLLM          int64
	LLM                int64
	UserToTTSFirstByte int64
	LLMToTTSFirstByte  int64
	TTSTotal           int64
	BotStartLatency    int64
	UserToPlay         int64
	NoSpeechProb       float64
}

func (ms *ManagedStream) GetLatencyBreakdown() LatencyBreakdown {
	var bd LatencyBreakdown

	ue := ms.userSpeechEnd

	if !ue.IsZero() {
		if !ms.sttEndTime.IsZero() {
			bd.UserToSTT = ms.sttEndTime.Sub(ue).Milliseconds()
		}
		if !ms.sttEndTime.IsZero() {
			bd.STT = ms.sttEndTime.Sub(ms.sttStartTime).Milliseconds()
		}
		if !ms.llmEndTime.IsZero() {
			bd.UserToLLM = ms.llmEndTime.Sub(ue).Milliseconds()
		}
		if !ms.llmEndTime.IsZero() && !ms.llmStartTime.IsZero() {
			bd.LLM = ms.llmEndTime.Sub(ms.llmStartTime).Milliseconds()
		}
		if !ms.ttsFirstChunkTime.IsZero() {
			bd.UserToTTSFirstByte = ms.ttsFirstChunkTime.Sub(ue).Milliseconds()
		}
		if !ms.llmEndTime.IsZero() && !ms.ttsFirstChunkTime.IsZero() {
			bd.LLMToTTSFirstByte = ms.ttsFirstChunkTime.Sub(ms.llmEndTime).Milliseconds()
		}
		if !ms.botSpeakStart.IsZero() {
			bd.BotStartLatency = ms.botSpeakStart.Sub(ue).Milliseconds()
		}
		if !ms.lastAudioSentAt.IsZero() {
			bd.UserToPlay = ms.lastAudioSentAt.Sub(ue).Milliseconds()
		}
	}

	if !ms.ttsStartTime.IsZero() && !ms.ttsEndTime.IsZero() {
		bd.TTSTotal = ms.ttsEndTime.Sub(ms.ttsStartTime).Milliseconds()
	}

	bd.NoSpeechProb = ms.lastNoSpeechProb
	return bd
}

func (ms *ManagedStream) GetLatency() int64 {
	if ms.userSpeechEnd.IsZero() || ms.botSpeakStart.IsZero() {
		return 0
	}
	if ms.botSpeakStart.Before(ms.userSpeechEnd) {
		return 0
	}
	return ms.botSpeakStart.Sub(ms.userSpeechEnd).Milliseconds()
}

func (ms *ManagedStream) GetEndToEndLatency() int64 {
	if ms.userSpeechEnd.IsZero() || ms.lastAudioSentAt.IsZero() {
		return 0
	}
	if ms.lastAudioSentAt.Before(ms.userSpeechEnd) {
		return 0
	}
	return ms.lastAudioSentAt.Sub(ms.userSpeechEnd).Milliseconds()
}

func (ms *ManagedStream) emit(eventType EventType, data interface{}) {
	ms.mu.Lock()
	gen := ms.payloadGen
	ms.mu.Unlock()
	ms.emitWithGen(eventType, data, gen)
}

func (ms *ManagedStream) emitWithGen(eventType EventType, data interface{}, gen int) {
	defer func() {
		if r := recover(); r != nil {
		}
	}()

	select {
	case <-ms.ctx.Done():
		return
	default:
	}

	if ms.isClosed.Load() {
		return
	}

	ms.mu.Lock()
	speaking := ms.state == StateSpeaking
	if eventType == BotSpeaking {
		if gen <= ms.lastBotSpeakGen {
			ms.mu.Unlock()
			return
		}
		ms.lastBotSpeakGen = gen
	}
	// Decide (and rate-limit) the dropped-audio warning while still holding the
	// lock — lastDropLogGen and state are both guarded by it, and the audio
	// path runs concurrently with the turn pipeline that mutates state.
	logDrop := false
	dropState := ms.state
	held := false
	if eventType == AudioChunk && !speaking {
		// A tentative barge-in is the one case where "not speaking" is provisional:
		// nothing has been confirmed, and the gate may reopen a moment from now. Hold
		// the frame so it can still be delivered if it does. Every other reason to be
		// off StateSpeaking (a confirmed interrupt, idle, a superseded generation) is
		// final, and those frames are dropped exactly as before.
		if chunk, ok := data.([]byte); ok && ms.pendingBargeIn && ms.pendingBargeGen == gen {
			if ms.heldAudioGen != gen {
				ms.heldAudio = nil
				ms.heldAudioBytes = 0
				ms.heldAudioGen = gen
			}
			// Past the cap, stop holding. A barge-in this long is almost certainly
			// real, and resuming several seconds late would be worse than not
			// resuming at all — the caller has moved on.
			if ms.heldAudioBytes+len(chunk) <= ms.maxHeldAudioBytesLocked() {
				c := make([]byte, len(chunk))
				copy(c, chunk)
				ms.heldAudio = append(ms.heldAudio, c)
				ms.heldAudioBytes += len(c)
				held = true
			}
		}
		if !held && ms.lastDropLogGen != gen {
			ms.lastDropLogGen = gen
			logDrop = true
		}
	}
	if eventType == AudioChunk && speaking {
		// This chunk is going to the transport, which plays it in real time: it goes on the
		// caller's playout clock (spoken_truth.go).
		if chunk, ok := data.([]byte); ok {
			ms.scheduleAudioLocked(gen, len(chunk), time.Now())
			if ms.playout.gen == gen && ms.playbackRate > 0 && ms.echoReferenceNeededLocked() {
				dur := time.Duration(len(chunk)) * time.Second / time.Duration(int64(ms.playbackRate)*2)
				far := chunk
				if ms.playbackRate != 16000 {
					far = resampleTo16k(chunk, ms.playbackRate)
				}
				ms.noteFarEndEchoScheduled(gen, far, ms.playout.end.Add(-dur))
			}
		}
	}
	ms.mu.Unlock()

	if held {
		return
	}

	if eventType == AudioChunk && !speaking {
		// Every audio frame of a response can be dropped here — the stream is
		// not in StateSpeaking, so the caller gets silence — and this used to
		// happen without a single line anywhere. Logged once per generation
		// rather than per frame: the interesting fact is that a response was
		// silenced, not how many frames it had.
		if logDrop {
			ms.logger.Info("Dropping bot audio: stream is not in speaking state",
				"gen", gen, "state", dropState)
		}
		return
	}

	event := OrchestratorEvent{
		Type:       eventType,
		Data:       data,
		Generation: gen,
	}

	// eventsMu (not the general-purpose ms.mu above) serializes this send
	// against Close()'s close(ms.events) — see the eventsMu field comment.
	// Re-checking isClosed here (not just the cheap check above) closes the
	// actual race: without a shared lock across "check" and "send", a
	// goroutine can observe isClosed=false, get pre-empted, and send after
	// Close() has since closed the channel.
	ms.eventsMu.Lock()
	defer ms.eventsMu.Unlock()
	if ms.isClosed.Load() {
		return
	}

	select {
	case ms.events <- event:
		return
	default:
	}

	// The channel is full. This used to fall straight through to `default:` and
	// discard the event without a word, which for an AudioChunk means the caller
	// loses that slice of the reply — or, if it is the first chunk, the whole
	// reply — with nothing anywhere to say so. The old backchannel sender
	// always logged this case; the audio path never did, so the one that
	// matters was the one that was invisible.
	//
	// A dropped chunk is also unrecoverable in a way a dropped status is not, so
	// audio gets a short blocking retry first. 1024 events is ample for a reply
	// (~60 chunks); a full channel means the consumer is stalled, almost always
	// the websocket write applying backpressure from a slow reader. Waiting
	// briefly lets a transient stall drain instead of punching a hole in the
	// audio. The wait is deliberately short — past it the caller is better served
	// by the stream moving on than by a chunk arriving far too late.
	if eventType == AudioChunk {
		t := time.NewTimer(250 * time.Millisecond)
		defer t.Stop()
		select {
		case ms.events <- event:
			return
		case <-t.C:
		case <-ms.ctx.Done():
			return
		}
	}

	// Rate-limited to one line per generation: the interesting fact is that a
	// response lost audio, not how many chunks it lost.
	if ms.lastFullLogGen != gen {
		ms.lastFullLogGen = gen
		ms.logger.Warn("event channel full — DROPPING events",
			"type", eventType, "gen", gen, "cap", cap(ms.events),
			"note", "consumer stalled; an AudioChunk lost here is silence the caller hears")
	}
}

func (ms *ManagedStream) updateActivity() {
	ms.lastActivityAt = time.Now()
}

func (ms *ManagedStream) monitorInactivity() {
	ms.mu.Lock()
	timeout := 10 * time.Second
	if ms.orch != nil {
		timeout = ms.orch.conf().SilenceTimeout
	}
	ms.mu.Unlock()

	if timeout <= 0 {
		return
	}

	every := 2 * time.Second
	if timeout < 6*time.Second { // a check-in asked for after a few seconds is not two seconds late
		every = max(timeout/4, 50*time.Millisecond)
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	checkIns := 1
	var onSilence func()
	if ms.orch != nil {
		checkIns, onSilence = max(1, ms.orch.conf().SilenceCheckIns), ms.orch.conf().OnSilence
	}

	for {
		select {
		case <-ms.ctx.Done():
			return
		case <-ticker.C:
			ms.mu.Lock()
			thinking := ms.state == StateProcessing
			speaking := ms.state == StateSpeaking
			userSpeaking := ms.vadSpeaking
			lastActivity := ms.lastActivityAt
			wait := ms.silenceWaitLocked(timeout)
			// What the caller is still hearing. A reply is synthesised faster than it plays, so the state is Idle
			// long before the caller has heard its end, and lastActivityAt alone does not keep the check-in away
			// until then: speakText dates it at the estimated end of playback, but every frame of speech from the
			// caller resets it to that instant (updateActivity), also speech that takes no turn (a "sí?" or a cough
			// over the agent). The check-in was then spoken a silence timeout after that sound, over the agent's
			// own sentence or straight after its question. The playout timeline is cut when the floor is really
			// taken and shifted when playback pauses, so it says when the caller has heard the reply.
			var playingUntil time.Time
			if ms.playout.gen == ms.payloadGen {
				playingUntil = ms.playout.end
			}
			ms.mu.Unlock()

			if ms.isClosed.Load() {
				return
			}
			if ms.held.Load() { // on hold: nobody is expected to speak, and the hold's end restarts the clock
				continue
			}
			if ms.closing() { // the goodbye has been said, or is being said: nobody is asked whether they are still there
				continue
			}

			if playingUntil.After(time.Now()) {
				continue // the agent is still being heard: nobody is silent yet
			}
			if playingUntil.After(lastActivity) {
				lastActivity = playingUntil // the silence starts when the caller has heard the reply
			}

			if !thinking && !speaking && !userSpeaking {
				if idle := time.Since(lastActivity); idle > wait {
					ms.mu.Lock()
					ms.updateActivity()
					ms.mu.Unlock()
					go func() {
						ms.mu.Lock()
						// Also recover from StateInterrupted: a stuck/wedged
						// interrupt should never leave the caller in permanent
						// silence — this is the last-resort net for that case.
						// StateListening is recoverable too. The outer check
						// already required that VAD reports no speech and that
						// nothing has happened for the whole timeout, so a
						// stream still sitting in Listening under those
						// conditions is not waiting for anyone — it is stuck,
						// and the caller is hearing silence. This was the gap
						// that let a dropped or discarded utterance strand a
						// call indefinitely.
						recoverable := ms.state == StateIdle ||
							ms.state == StateInterrupted ||
							ms.state == StateListening
						// At most one nudge per idle stretch — cleared by
						// onVADStart the next time the user actually speaks.
						// Without this, every subsequent 2s tick still finds
						// lastActivity stale (nothing here ever refreshes it
						// once the user has gone silent) and fires again,
						// producing an unbounded loop of freshly-reworded
						// "are you there" nudges instead of one prompt
						// followed by real silence.
						if recoverable && !ms.vadSpeaking && ms.silenceNudgeSent && ms.silenceCheckIns < checkIns {
							ms.silenceNudgeSent = false // asked to check in more than once
						}
						if ms.callClosing { // the host began to end the call between the tick and here
							ms.mu.Unlock()
							return
						}
						if !recoverable || ms.vadSpeaking || ms.silenceNudgeSent {
							ended := recoverable && !ms.vadSpeaking && onSilence != nil && !ms.silenceEnded
							if ended {
								ms.silenceEnded = true
							}
							ms.mu.Unlock()
							if ended {
								ms.logger.Info("Silence: the last check-in went unanswered", "check_ins", checkIns, "idle_ms", idle.Milliseconds())
								onSilence()
							}
							return
						}
						ms.silenceNudgeSent = true
						ms.silenceCheckIns++
						state := ms.state
						ms.mu.Unlock()
						// Said out loud, because nothing else in the log marks it: the nudge's reply
						// used to appear only as a "turn latency" line with no processUtterance before
						// it, which read as a caller's turn held 10-25 s in the gate and answered late.
						// caller_unanswered: their last turn has no reply in context, so this answers
						// it rather than checking in (llmMessages).
						ms.logger.Info("Silence timeout: bot speaking unprompted",
							"idle_ms", idle.Milliseconds(), "timeout_ms", timeout.Milliseconds(),
							"state", state,
							"caller_unanswered", callerAwaitingReply(ms.session.GetContextCopy()))
						ms.runLLMAndTTS(ms.ctx, silenceTimeoutTrigger)
					}()
				}
			}
		}
	}
}

// speakResponse says a whole LLM reply, one synthesis call per segment.
//
// The streaming path already does this: it flushes to TTS at sentence boundaries as tokens arrive,
// so no single call ever gets the whole reply. The paths that receive a COMPLETE response — a
// speculative hit, a non-streaming LLM, a cached answer — handed the lot to speakText in one call,
// and that is a different thing entirely.
//
// It matters because synthesis cost is superlinear in text length (no KV cache in the velocity
// field, so every block re-runs over the whole prefix). One long call climbs past real time and the
// caller hears the reply stop and restart — the gaps reported from live calls. The cap that
// prevents it lives in nextFlushPoint, which the streaming path goes through and these did not. So
// the common case, a speculative hit, was the one case still exposed to it.
//
// Splitting also arrives sooner: the first segment is shorter than the whole reply, so the first
// block of audio is ready earlier. Prosody is unaffected because the cut is at a sentence end,
// which is where a speaker pauses anyway — unlike cutting the opening chunk mid-sentence, which
// was tried, sounded like the agent stopping dead after five words, and is deliberately off.
func (ms *ManagedStream) speakResponse(ctx context.Context, text string, gen int) {
	segs := joinShortOpenerSegments(splitSentences(text))
	if wholeReply {
		segs = groupWholeReply(splitSentences(text), wholeReplyMaxChars) // whole_reply.go
		if ReplyID(ctx) == "" {
			// A reply of its own (the provider marks a turn's requests by their reply id).
			id := newReplyID()
			ctx = WithReply(ctx, id)
			if e, ok := ms.orch.tts.(ReplyEnder); ok {
				defer e.EndReply(id)
			}
		}
	}
	for _, seg := range segs {
		if ctx.Err() != nil {
			return // interrupted between sentences; speakText would refuse anyway
		}
		ms.speakText(ctx, seg, gen)
	}
}

// notHeardPrompt is what the agent says when the recogniser returned nothing for an utterance long
// enough to have been real speech AND the model, asked to say it in its own words (not_heard.go), gave
// nothing. Until 2026-12-22 it was said every time, which is how an agent came to repeat one sentence.
//
// Spoken in the caller's own language, because this fires precisely when recognition is struggling
// — and on a Spanish call the recogniser's own failure mode is to emit English, which is the last
// thing to mirror back. Deliberately short and free of apology: the caller needs to know they were
// not heard and should repeat, not to sit through a sentence about it.
func notHeardPrompt(lang Language) string {
	if latAmSpanish(lang) { // the conditional is the same with tú and vos
		return "Perdón, no te escuché bien. ¿Me lo podrías repetir?"
	}
	switch lang.Base() {
	case "es":
		return "Perdona, no te he oído bien. ¿Puedes repetirlo?"
	case "ca":
		return "Perdona, no t'he sentit bé. Ho pots repetir?"
	case "gl":
		return "Perdoa, non te oín ben. Podes repetilo?"
	case "eu":
		return "Barkatu, ez zaitut ondo entzun. Errepika dezakezu?"
	case "pt":
		return "Desculpa, não te ouvi bem. Podes repetir?"
	case "it":
		return "Scusa, non ho sentito bene. Puoi ripetere?"
	case "fr":
		return "Pardon, je n'ai pas bien entendu. Peux-tu répéter ?"
	case "de":
		return "Entschuldigung, das habe ich nicht verstanden. Nochmal?"
	default:
		return "Sorry, I didn't catch that. Could you say it again?"
	}
}
