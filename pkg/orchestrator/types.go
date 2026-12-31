package orchestrator

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type Logger interface {
	Debug(msg string, args ...interface{})

	Info(msg string, args ...interface{})

	Warn(msg string, args ...interface{})

	Error(msg string, args ...interface{})
}

type NoOpLogger struct{}

func (n *NoOpLogger) Debug(msg string, args ...interface{}) {}
func (n *NoOpLogger) Info(msg string, args ...interface{})  {}
func (n *NoOpLogger) Warn(msg string, args ...interface{})  {}
func (n *NoOpLogger) Error(msg string, args ...interface{}) {}

type TranscriptionResult struct {
	Text         string
	NoSpeechProb float64 // Probability that the audio contains no speech (0.0 to 1.0)
	// EndOfTurn is the recogniser's probability that the speaker has finished their turn at the end of this audio,
	// judged from what was said and how it ended (lokutor_tts's recogniser, "eou"); HasEndOfTurn is false when the
	// recogniser gave none. It is what EndOfTurnThreshold decides on.
	EndOfTurn    float64
	HasEndOfTurn bool
	// EndOfTurnAlt is a second end-of-turn probability the recogniser scores on the same audio ("eou_alt", another head
	// under evaluation); both are logged, EndOfTurnUseAlt picks the one that decides.
	EndOfTurnAlt    float64
	HasEndOfTurnAlt bool
	// EndOfTurnText is the recogniser's text completeness probability alone ("eou_text"): how finished the words read,
	// whatever the voice did. EndOfTurnOpenThreshold reads it (EndOfTurnAlt when it is absent).
	EndOfTurnText    float64
	HasEndOfTurnText bool
}

type STTProvider interface {
	Transcribe(ctx context.Context, audio []byte, lang Language) (TranscriptionResult, error)
	Name() string
}

type StreamingSTTProvider interface {
	STTProvider
	StreamTranscribe(ctx context.Context, lang Language, onTranscript func(transcript string, isFinal bool) error) (chan<- []byte, error)
}

type LLMProvider interface {
	Complete(ctx context.Context, messages []Message, tools []Tool) (string, error)
	Name() string
}

// RAGProvider is an optional interface for injecting knowledge-base context
// at turn time (LiveKit pattern: retrieve and inject before the LLM call,
// avoiding extra tool round-trips).
type RAGProvider interface {
	Retrieve(ctx context.Context, query string) (string, error)
}

type StreamingLLMProvider interface {
	LLMProvider
	StreamComplete(ctx context.Context, messages []Message, tools []Tool, onChunk func(string) error, onToolCall func(ToolCallEventData) error) (string, error)
}

type TTSProvider interface {
	Synthesize(ctx context.Context, text string, voice Voice, lang Language) ([]byte, error)
	StreamSynthesize(ctx context.Context, text string, voice Voice, lang Language, onChunk func([]byte) error) error
	Abort() error
	Name() string
}

// Viseme is one mouth shape of synthesised speech (the 15 Oculus / MPEG-4 visemes: 0 sil, 1 PP, 2 FF, 3 TH, 4 DD,
// 5 kk, 6 CH, 7 SS, 8 nn, 9 RR, 10 aa, 11 E, 12 ih, 13 oh, 14 ou). Start and End are seconds: from the synthesis'
// first sample when a VisemeTTSProvider hands it over, from the reply's first sample in a Visemes event.
type Viseme struct {
	ID    int     `json:"id"`
	Name  string  `json:"name"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
}

// VisemeTTSProvider is a TTSProvider that can also time the mouth shapes of what it says (optional). onVisemes is
// called as they are decided, from the synthesis goroutine, possibly before the audio they belong to.
type VisemeTTSProvider interface {
	StreamSynthesizeVisemes(ctx context.Context, text string, voice Voice, lang Language, onChunk func([]byte) error,
		onVisemes func([]Viseme)) error
}

type VADProvider interface {
	Process(chunk []byte) (*VADEvent, error)
	IsSpeaking() bool
	Reset()
	Clone() VADProvider
	Name() string
}

type VADEventType string

const (
	VADSpeechStart     VADEventType = "SPEECH_START"
	VADSpeechPotential VADEventType = "SPEECH_POTENTIAL"
	VADSpeechEnd       VADEventType = "SPEECH_END"
	VADSilence         VADEventType = "SILENCE"
)

type VADEvent struct {
	Type      VADEventType
	Timestamp int64
}

type EventType string

const (
	UserSpeaking      EventType = "USER_SPEAKING"
	UserStopped       EventType = "USER_STOPPED"
	TranscriptPartial EventType = "TRANSCRIPT_PARTIAL"
	TranscriptFinal   EventType = "TRANSCRIPT_FINAL"
	BotThinking       EventType = "BOT_THINKING"
	BotResponse       EventType = "BOT_RESPONSE"
	BotSpeaking       EventType = "BOT_SPEAKING"
	Interrupted       EventType = "INTERRUPTED"
	// BotResumed corrects a status the client was already told ("listening",
	// from the tentative barge-in's own onVADStart) once that barge-in
	// resolves as a false alarm. Data is a string: "speaking" or "thinking" --
	// whichever status the client should show now.
	BotResumed EventType = "BOT_RESUMED"
	// BotResponseTruncated: the caller cut the agent off. Data is a TruncatedResponse — what they
	// actually heard. A reply is committed (and sent as a BotResponse) once it is synthesized, which
	// is long before it has played, so without this every transcript records the whole reply.
	BotResponseTruncated EventType = "BOT_RESPONSE_TRUNCATED"
	// TranscriptRevised: the caller's previous turn and what they said next were one utterance,
	// transcribed together. Data is a RevisedTranscript. Emitted instead of a TranscriptFinal.
	TranscriptRevised EventType = "TRANSCRIPT_REVISED"
	// StopPlayback: for a transport that plays through tentative barge-ins
	// (SetTransportPlaysThroughBargeIn), the caller has kept talking over the agent long enough —
	// stop playback now and discard what is queued. Interrupted may still follow if the barge-in is
	// confirmed; transports that pause or stop at the onset can ignore it.
	StopPlayback EventType = "STOP_PLAYBACK"
	// HoldPlayback: for a transport that ducks under tentative barge-ins (SetTransportDucksOnBargeIn), the caller has
	// kept talking over the agent long enough: stop playing now and KEEP what is queued. BotResumed plays it on from
	// there (at full level), Interrupted discards it.
	HoldPlayback EventType = "HOLD_PLAYBACK"
	AudioChunk   EventType = "AUDIO_CHUNK"
	// Visemes: []Viseme for the reply's audio, timed from its first sample (SetVisemes; only with a
	// VisemeTTSProvider). Emitted in order with the AudioChunk events of the same generation.
	Visemes    EventType = "VISEMES"
	ToolCall   EventType = "TOOL_CALL"
	ToolResult EventType = "TOOL_RESULT"
	ErrorEvent EventType = "ERROR"
)

type ToolCallEventData struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	CallID    string `json:"call_id"`
}

type OrchestratorEvent struct {
	Type       EventType   `json:"type"`
	SessionID  string      `json:"session_id"`
	Data       interface{} `json:"data,omitempty"`
	Generation int         `json:"generation,omitempty"`
	// Listener marks an AudioChunk that is a listener's sound (a backchannel while the caller talks, or the dead-air
	// guard's sound while a reply is late), not part of a reply: a host that holds the agent's audio while the caller
	// speaks (the phone pacer) can still play it (2026-12-02).
	Listener bool `json:"listener,omitempty"`
}

type Voice string

const (
	VoiceF1 Voice = "F1"
	VoiceF2 Voice = "F2"
	VoiceF3 Voice = "F3"
	VoiceF4 Voice = "F4"
	VoiceF5 Voice = "F5"
	VoiceM1 Voice = "M1"
	VoiceM2 Voice = "M2"
	VoiceM3 Voice = "M3"
	VoiceM4 Voice = "M4"
	VoiceM5 Voice = "M5"
)

type Language string

const (
	LanguageEn Language = "en"
	LanguageEs Language = "es"
	// Catalan, Galician and Basque: three of the nine languages Lokutor actually ships (see
	// pkg/api/languages.go), and the three that were missing here. Their absence was not inert —
	// languageCodeToName falls back to the raw code, so a Catalan agent instructed the model with
	// "Always respond in ca", which is not a language name and reads as noise next to a transcript
	// that looks Spanish. The model did the reasonable thing with an unreadable instruction and
	// answered in Spanish.
	LanguageCa Language = "ca"
	LanguageGl Language = "gl"
	LanguageEu Language = "eu"
	LanguageFr Language = "fr"
	LanguageDe Language = "de"
	LanguageIt Language = "it"
	LanguagePt Language = "pt"
	LanguageJa Language = "ja"
	LanguageKo Language = "ko"
	LanguageZh Language = "zh"
	LanguageAr Language = "ar"
	LanguageBg Language = "bg"
	LanguageHr Language = "hr"
	LanguageCs Language = "cs"
	LanguageDa Language = "da"
	LanguageNl Language = "nl"
	LanguageEt Language = "et"
	LanguageFi Language = "fi"
	LanguageEl Language = "el"
	LanguageHi Language = "hi"
	LanguageHu Language = "hu"
	LanguageId Language = "id"
	LanguageLv Language = "lv"
	LanguageLt Language = "lt"
	LanguagePl Language = "pl"
	LanguageRo Language = "ro"
	LanguageRu Language = "ru"
	LanguageSk Language = "sk"
	LanguageSl Language = "sl"
	LanguageSv Language = "sv"
	LanguageTr Language = "tr"
	LanguageUk Language = "uk"
	LanguageVi Language = "vi"
)

type Message struct {
	Role       string      `json:"role"`
	Content    string      `json:"content"`
	Name       string      `json:"name,omitempty"`
	ToolCallID string      `json:"tool_call_id,omitempty"`
	ToolCalls  interface{} `json:"tool_calls,omitempty"`
}

type Tool struct {
	Type     string      `json:"type"` // e.g. "function"
	Function interface{} `json:"function"`
}

// OpeningTrigger is the minimal nudge that makes the model take the first
// turn. It deliberately prescribes NO content.
//
// The orchestrator has no business deciding what an agent opens with. It used
// to inject "give a brief greeting and ask how you can help", which — because
// it goes in as a USER-role message, outranking the agent's system prompt for
// that turn — made every agent behave like an inbound receptionist. An
// outbound sales agent configured to pitch opened by asking the person it had
// just cold-called how it could help them.
//
// Anything about WHAT to say belongs in the agent's own prompt (or in
// OpeningMessage). This constant only says "your turn".
const OpeningTrigger = "The conversation has just started and you are speaking first. Open it now, in the configured language, following your own instructions."

// IsOpeningTrigger reports whether a user message is the default opening trigger, as written or with the call's language
// named in it (openingInstructionFor). Code that skips the trigger in a history must use this, not compare to
// OpeningTrigger.
func IsOpeningTrigger(content string) bool {
	if content == OpeningTrigger {
		return true
	}
	const head, tail = "The conversation has just started and you are speaking first. Open it now, in ", ", following your own instructions."
	return strings.HasPrefix(content, head) && strings.HasSuffix(content, tail)
}

// openingInstructionFor names the call's language in the default opening trigger ("Open it now, in French, ..."): "the
// configured language" alone left the model to infer it from the prompt, and a French or Polish call whose prompt or
// examples leaned Spanish sometimes opened in Spanish (2026-11-30). An agent's own opening instruction is left as written.
func openingInstructionFor(instr string, lang Language) string {
	if instr != OpeningTrigger || !languageIsPinned(lang) {
		return instr
	}
	return strings.Replace(instr, "in the configured language", "in "+languageCodeToName(lang), 1)
}

// resolveOpening decides how the bot's first turn is produced. Exactly one of
// the two results is non-empty: a verbatim message to speak (no LLM call), or
// the instruction to hand the LLM.
//
// Extracted so it can be tested directly. The "outbound agent opens by asking
// how it can help" bug shipped twice because the real decision lived inline in
// a goroutine where nothing could assert on it.
func resolveOpening(cfg Config) (verbatim string, instruction string) {
	// A recording notice is a legal disclosure, so it is never left to the
	// model: it is spoken verbatim, before anything else, whatever the agent's
	// prompt says. It is not part of this text: the stream says it as a segment
	// of its own at the head of whatever the agent says first, and keeps its own
	// account of whether it was heard (recording_notice.go).
	if msg := strings.TrimSpace(cfg.OpeningMessage); msg != "" {
		return msg, ""
	}
	instr := strings.TrimSpace(cfg.OpeningInstruction)
	if instr == "" {
		instr = OpeningTrigger
	}
	return "", instr
}

type FirstSpeaker string

const (
	FirstSpeakerUser FirstSpeaker = "user"
	FirstSpeakerBot  FirstSpeaker = "bot"
)

type Config struct {
	SampleRate         int
	Channels           int
	BytesPerSamp       int
	MaxContextMessages int
	// MaxContextTokens caps conversation context by size. Zero takes DefaultMaxContextTokens; set
	// it negative to disable the cap entirely. See context_budget.go for the measured reason this
	// exists — prompt size is both ~84ms of first-token latency per 1,000 tokens and about 76% of
	// variable cost per call-minute.
	MaxContextTokens         int
	VoiceStyle               Voice
	MinWordsToInterrupt      int
	Language                 Language
	STTTimeout               uint
	LLMTimeout               uint
	TTSTimeout               uint
	BargeInVADThreshold      float64
	BargeInVADTrailWindow    time.Duration
	EchoSuppressionThreshold float64
	// DisableEchoVeto turns off the orchestrator's own echo handling for a session: the acoustic and text echo
	// checks on a barge-in, and with them the echo veto's resume/rejoin/re-say (settleEchoVeto) and the echo-loop
	// replay protection that builds on it. For transports where the caller's device cancels its own echo (2026-11-19:
	// phone calls, the owner's call: they worked with the handset's own echo cancellation before ours was added).
	DisableEchoVeto bool
	FirstSpeaker    FirstSpeaker
	SilenceTimeout  time.Duration
	// SilenceCheckIns is how many times in a row the agent checks in on a caller who says nothing, SilenceTimeout apart
	// (0: once). OnSilence, when set, is called once when the last of them has gone unanswered for another SilenceTimeout.
	SilenceCheckIns int
	OnSilence       func()
	// OpeningWait, with FirstSpeakerBot: how long the agent waits for the other person to speak before its opening, on a
	// call it placed. Their first words are then the first turn and no opening is said (opening_wait.go). 0: it opens at once.
	OpeningWait time.Duration

	// TurnoEarlyEndThreshold, when > 0, lets Turno's horizon head cut the VAD
	// hangover short. The hangover (~448ms) exists to be certain a pause is
	// really the end of a turn using energy alone; a turn-detection model
	// removes exactly that uncertainty, so sitting out the full wait when the
	// model is confident is latency spent for nothing.
	//
	// Off by default. It is the one signal here that can make the agent
	// interrupt: everything downstream (the lexical gate, the confirmation
	// window) still runs, so a false positive costs a slightly early answer
	// rather than talking over someone — but it is still the riskiest of the
	// Turno hooks, so it ships dark and is enabled deliberately.
	TurnoEarlyEndThreshold float32

	// TurnoEarlyEndMs is the silence required once the horizon head is
	// confident. Floored at TurnoEarlyEndMinMs so this can never become a
	// hair-trigger.
	TurnoEarlyEndMs int

	// RecordingNotice, when non-empty, is spoken verbatim at the very start of
	// the call, before any substantive conversation. It exists to satisfy
	// call-recording consent law, which is why it must not be left to the
	// model to remember: an agent that forgets to say it turns a recorded call
	// into an unlawful one.
	RecordingNotice string

	// RecordingNoticeNatural says the notice inside the agent's own first words instead of as a sentence of its own
	// before them (recording_notice_natural.go): after the first sentence of whatever the agent says first, in the same
	// synthesis, or before it when that sentence is a question the other person would answer over the notice. The
	// account of whether it was heard, the one restart and the log lines are the same. Off by default.
	RecordingNoticeNatural bool

	// OpeningMessage, when non-empty, is spoken verbatim as the bot's first
	// turn and no LLM call is made at all. This is opt-in: a customer who
	// wants a scripted first line gets exactly that line every time, and the
	// call skips an LLM round-trip. Leave it empty and the agent improvises
	// its own opening from its prompt, which is the default.
	//
	// Takes precedence over OpeningInstruction.
	OpeningMessage string

	// TurnoHoldThreshold guards the opposite failure from the horizon assist:
	// the speaker finishes a sentence, pauses, and carries on — but the
	// transcript already reads as complete, so the lexical gate applies no
	// confirmation wait at all and the agent talks over the continuation.
	//
	// Turno's TurnState head sees prosody rather than punctuation, so it can
	// tell "finished a sentence" from "finished speaking". When
	// p_incomplete + p_wait reaches this value the turn is held briefly even
	// though the text looks complete.
	//
	// A false positive here costs a short delay; a false negative talks over
	// the user. Those are not symmetric, which is why this errs toward
	// holding. Zero disables the hold.
	TurnoHoldThreshold float32

	// EndOfTurnThreshold: when the recogniser reports an end-of-turn probability (TranscriptionResult.EndOfTurn),
	// a turn below this value is treated as unfinished and waits EndOfTurnWaitMs for the caller to go on, and a turn
	// at or above it is answered at once, whatever its punctuation says. The lexical gate decides when there is no
	// probability. It replaces the lexical verdict because the recogniser ends every transcript with a full stop,
	// so "I'd like to book an appointment for." read as finished and was answered after the VAD hangover alone.
	// Zero keeps the lexical gate and only logs the probability beside it (shadow).
	EndOfTurnThreshold float64

	// EndOfTurnWaitMs is how long a turn the recogniser calls unfinished waits for more speech; zero uses
	// SilenceConfirmationMs.
	EndOfTurnWaitMs int

	// KeepShortBargeIns: a word or two the caller says over the agent that is not taken as an interruption (below
	// MinWordsToInterrupt, the agent carries on) is kept and put before the caller's next turn as what they also said
	// while the agent spoke, so the next reply knows of the "sí" or "vale" (short_asides.go). Off: such words are
	// dropped as before.
	KeepShortBargeIns bool

	// AnswerShortReplies answers a word or two said where a reply comes: over a silence check-in, over the call's
	// opening, or in the last second of a reply (short_replies.go). Needs KeepShortBargeIns for the last two. Off:
	// those words wait for the caller's next turn, which may never come.
	AnswerShortReplies bool

	// RecoverShortReplies hands the recogniser a one-word reply too short for the VAD's onset: a sound at the caller's
	// own speech level that the VAD scored as a voice but did not confirm, heard while the caller has the floor
	// (short_reply_recovery.go). Off: such a sound is logged and never transcribed.
	RecoverShortReplies bool

	// JoinRespelled lets the two halves of a turn heard together stand for them when they come back in fewer words but as
	// many letters: a name or a code spelled with pauses (acceptRespelled).
	JoinRespelled bool

	// ReplyOverBackground speaks the reply to the caller while a voice held back as background (BackgroundSpeechDb) is
	// still going: such a voice is not the caller speaking for anything that asks (callerSpeakingLocked,
	// background_speech.go). Off: any voice the VAD hears as a reply is about to play discards it, the held one too,
	// though nobody then answers the caller.
	ReplyOverBackground bool

	// SpeakingRulesV2 gives the call's system prompt the second "# How you speak" (speaking_v2.go): short sentences
	// joined the way people join them out loud, a comma only where a person would breathe, a question only when an
	// answer is needed, the everyday word over the written one. Off: the section as before, byte for byte.
	SpeakingRulesV2 bool

	// DictatedFigures adds one exception to the section's "Numbers, dates and times as words, never digits": a number
	// said digit by digit (a phone, a reference, a code) is written in figures, one at a time, and said back whole
	// (spoken_figures.go), so the tool argument is a copy of what the caller heard. Off: the section byte for byte.
	DictatedFigures bool

	// SpeakingRulesV3 gives Spanish calls the third "# How you speak" (speaking_v3.go): spoken runs instead of short written
	// sentences (no words cut and restarted since 2026-12-22). It wins over SpeakingRulesV2; other languages get the second section.
	SpeakingRulesV3 bool

	// SpeakingRulesV4 gives every call the fourth "# How you speak" (speaking_v4.go): a turn of one breath, one flowing
	// sentence instead of several short written ones, the answer first with no stock opener. It wins over the second and third.
	SpeakingRulesV4 bool

	// PinnedLanguageNote puts a short note after the caller's words in every reply request of a call whose language is
	// pinned: "(Reply in English, with only the words the caller hears.)" (language_note.go). Off: requests as before.
	PinnedLanguageNote bool

	// EndOfTurnUseAlt makes EndOfTurnAlt (the recogniser's second head) the probability EndOfTurnThreshold decides on,
	// instead of EndOfTurn.
	EndOfTurnUseAlt bool

	// EndOfTurnOpenThreshold: a turn held as unfinished that is clearly unfinished, by its words (EndOfTurnText, or
	// EndOfTurnAlt without it) or by the deciding probability itself, either below this ("...una cita para el",
	// "...and like"), waits EndOfTurnOpenWaitMs instead of EndOfTurnWaitMs. A caller who stops there is almost always
	// going on, often after a longer pause than a short wait allows. Zero disables it.
	EndOfTurnOpenThreshold float64
	EndOfTurnOpenWaitMs    int
	// Adaptive patience (2026-11-04): each time the caller resumes within eouResumeWindow of a decision in this call, every wait of the call grows by
	// EndOfTurnAdaptStepMs, up to EndOfTurnAdaptMaxMs; with EndOfTurnAdaptAnswerNow even a turn the heads call finished waits that long. 0 step = off.
	EndOfTurnAdaptStepMs    int
	EndOfTurnAdaptMaxMs     int
	EndOfTurnAdaptAnswerNow bool

	// EOUTextSink, when set, receives the words of each end-of-turn decision (what the caller said, the agent's last
	// reply, the language). The orchestrator never logs them; the embedder decides where they go and for how long. Nil = nothing leaves.
	EOUTextSink func(EOUText)

	// TurnoHoldMs is how long a Turno-flagged turn is held. Deliberately much
	// shorter than SilenceConfirmationMs: the text does look complete, so this
	// is a grace window, not a full mid-thought wait.
	TurnoHoldMs int

	// TurnoHorizonAssistThreshold: when Turno's horizon head predicts the
	// speaker is finishing (p_end_within_200ms at or above this value), the
	// mid-thought confirmation wait is shortened by
	// TurnoHorizonAssistFactor rather than run in full.
	//
	// This is deliberately placed AFTER VAD end-of-turn, which is what makes
	// a low-precision signal safe to use here: by this point the user has
	// already stopped speaking, so a false positive cannot cut anyone off —
	// it can only make the agent answer a half-finished sentence slightly
	// sooner, which is the exact risk the lexical gate beside it already
	// manages. Used to shorten, never to skip: the gate still runs and the
	// user can still reclaim the turn.
	//
	// Default 0.35, not 0.5: the v6 horizon head's scores peak around 0.48 on
	// real speech, so a conventional cutoff would never fire at all.
	// Zero disables the assist.
	TurnoHorizonAssistThreshold float32

	// TurnoHorizonAssistFactor scales the confirmation wait when the horizon
	// head corroborates. Floored by TurnoHorizonAssistMinMs so the gate keeps
	// a real window for the user to resume.
	TurnoHorizonAssistFactor float64

	// TurnoHorizonAssistMinMs is the floor on a shortened wait.
	TurnoHorizonAssistMinMs int

	// RecordExperiment, when set, receives champion/challenger observations
	// (see the turn-completion shadow in turno_bargein.go). A hook rather than
	// a direct dependency: this module has no business knowing where
	// observations are stored, and the host already owns that.
	//
	// Implementations MUST NOT block — this is called from the audio path.
	// Nil means no recording.
	RecordExperiment func(experiment, variant, unitID string, metrics, label map[string]interface{})

	// OpeningInstruction overrides the nudge that triggers the bot's first
	// turn. Injected as a USER-role message, so it outranks the agent's system
	// prompt for that turn — which is exactly why the default (OpeningTrigger)
	// prescribes no content at all. Set this only to change the *mechanism*,
	// never to put words in an agent's mouth; that belongs in its prompt.
	//
	// Empty means OpeningTrigger.
	OpeningInstruction string

	// PostInterruptBackoff: after a confirmed barge-in, wait this long from
	// the interrupt (not from when the response is ready) before the bot's
	// next reply starts speaking — avoids immediately talking back over a
	// user who paused mid-thought (Vapi backoffSeconds pattern). By the time
	// a reply is ready to speak, STT+LLM processing has usually already
	// eaten a few hundred ms of this window, so it rarely adds its full
	// value on top — but keep it short: it's dead air on every single
	// barge-in, not just edge cases.
	PostInterruptBackoff time.Duration

	// SilenceConfirmationMs: after VAD detects speech end, wait this many ms
	// for the user to resume speaking before triggering the LLM pipeline.
	// Prevents phantom interruptions from brief pauses between sentences.
	SilenceConfirmationMs int

	// Client-side VAD: server accepts vad_speech_start/end control frames
	ClientVAD bool

	// Token-level TTS: send text to TTS on smaller boundaries (N words or after comma)
	TokenLevelTTS bool

	// Number of words between TTS flushes when TokenLevelTTS is enabled (0 = disabled)
	TTSMinTokenInterval int

	// Speculative LLM: start LLM during speech based on partial audio
	SpeculativeLLM bool

	// SpeculativePrerender: also render the opening segment's AUDIO during the VAD hangover, not
	// just the reply text. Speculation already takes stt_ms and llm_ms to zero on a hit; this takes
	// tts_first_chunk_ms too, which measurement showed was the entire remaining budget besides the
	// hangover itself (e2e 353ms = hangover 245 + tts_first 107). Requires SpeculativeLLM.
	//
	// OFF BY DEFAULT, and the reason is the whole trade. It needs a SPARE synthesiser slot. The
	// production node carries exactly one concurrent stream, so the pre-render and the real
	// synthesis are mutually exclusive: turned on there, the render held the only slot for ~1s,
	// the confirmed path got "503 busy", and turns went from 353ms to 14.4 SECONDS. The feature
	// is sound and the node is too small for it.
	//
	// Enable with SPECULATIVE_PRERENDER=1 only where the synthesiser has more than one stream —
	// a c7a voice node carries four, so one spent on a guess still leaves three. Check the
	// sidecar's calibration line ("now serving N concurrent stream(s)") before turning it on.
	SpeculativePrerender bool

	// Interval (in milliseconds) between speculative STT calls during speech
	SpeculativeIntervalMs int

	// Adaptive pacing: adjust silence timeout based on user speaking rate
	AdaptivePacing bool

	// Backchannels: while the caller is held mid-thought (the open end-of-turn hold), the agent may make the
	// listener's sound that fits what they are saying ("mhm", "vaya", "¿en serio?"), picked by a small request to
	// its own model and spoken in its voice; the hold's timing is unchanged (backchannel.go). Off by default: an
	// agent opts in. Replaces the pitch-triggered clips that were switched off on 2026-09-25.
	Backchannels bool

	// BackchannelInHolds times the sound the way a listener does (2026-11-27, the owner's local test: 2 sounds in 28
	// pauses, none in his mid-thought pauses). A listener says "mhm" when they judge the speaker is not done, so the sound
	// plays only in a pause the end-of-turn gate HOLDS (waited, open_wait) and never in one it answers at once, where the
	// agent takes the turn instead. A barge-in still pending blocks it only while a false alarm would put the agent's
	// reply back in the caller's ears (a reply the caller already stopped, or one never heard, leaves them the floor).
	// The caller needs backchannelHoldMinSpeech of speech (one phrase) rather than backchannelMinSpeech, and sounds are
	// at least backchannelHoldMinInterval apart. Off: the rule as before (backchannel.go).
	BackchannelInHolds bool

	// BackchannelRefresh makes each listener sound again after it plays (2026-11-30, the owner: one recording per sound
	// "keeps sounding the same"). The played clip's carrier phrase is synthesised once more in the background, as a
	// background request (up to 3 takes, until one passes the bank's checks), and replaces it for this call and the
	// process cache, so the next play of that sound is another recording. It applies to the dead-air sound too. Off:
	// each call's sounds are the ones made at its start.
	BackchannelRefresh bool

	// DeadAirGuardMs: when the reply's first audio is not out this long after the end-of-turn gate committed the turn,
	// the agent makes one short sound from the call's own backchannel bank, in its voice ("ah", "mm"; the sound the
	// agent's model last picked when it fits a speaker about to answer, else "ah"), as a person does while they find the
	// words, and the reply follows it (dead_air.go). Never words: nothing is added to the reply or the conversation. 0: off.
	DeadAirGuardMs int

	// BackgroundSpeechDb: speech this many dB quieter than the caller's own (the median level of their last accepted
	// turns) is someone else near them, a TV or a neighbour: it does not take the floor from the agent and is not
	// answered as the caller's turn (background_speech.go). Server VAD only. 0: off, and nothing is measured.
	BackgroundSpeechDb float64

	// BackchannelPredictorPath: the learned backchannel-opportunity model (ONNX), run in SHADOW on calls with
	// Backchannels on: it logs where it would fire beside the current rule and plays nothing (backchannel_shadow.go).
	// Empty: not run. BackchannelPredictorThreshold: its lexical-head probability that counts as a fire (0.5 if unset).
	BackchannelPredictorPath      string
	BackchannelPredictorThreshold float64

	// TTS connection pool size
	TTSConnectionPoolSize int

	// Context summarization: summarize old turns instead of dropping them
	ContextSummarization bool

	// Summarization prompt for context when MaxContextMessages is exceeded
	SummarizationPrompt string

	// STT/LLM/TTS region overrides for co-location
	STTRegion string
	LLMRegion string
	TTSRegion string

	// Turno: ONNX model path for the dual-channel (near+far) model. Runs
	// alongside VAD, continuously, for two purposes (see
	// turno_bargein.go): a log-only VAD shadow comparison against ms.vad,
	// and a barge-in assist that relaxes (never bypasses)
	// MinWordsToInterrupt. It does not replace turn-state detection (its own
	// benchmark shows that head loses to a naive baseline). On by default
	// (see DefaultConfig); set to "" to disable.
	TurnoModelPath string

	// TurnoTurnModelPath: a SECOND Turno instance, loaded only to record the
	// TurnState and Horizon heads for the turn-completion shadow (see
	// managed_stream.go's mid-thought guard). Its VAD and bargein outputs are
	// discarded — TurnoModelPath above remains the only model that gates
	// anything.
	//
	// This exists because the gating model (v3_aec) has a dead horizon head:
	// 0.000/0.000/0.060 recall at 200/500/800ms, and measured on real speech
	// its p_end_200ms never exceeds 0.062, so it cannot cross any usable
	// threshold. Shadow-logging horizon off it would yield a confident-looking
	// dataset that means nothing. checkpoints_v6 has the fix and is
	// signature-identical, so it loads into the same runtime unchanged.
	//
	// Set to "" to disable the turn-completion shadow. Failure to load is
	// non-fatal and leaves every gating path untouched.
	TurnoTurnModelPath string

	// TurnoBargeinAssistThreshold: while a tentative barge-in is open, if
	// Turno's bargein score peaks at or above this value, processUtterance
	// relaxes MinWordsToInterrupt by TurnoBargeinAssistWordsRelief for
	// that utterance instead of requiring the full word count. This
	// corroborates the STT gate; it cannot skip it.
	//
	// History: this field used to be a fast-confirm bypass threshold (a
	// score at/above it committed the interrupt immediately, no STT
	// involved) — tuned against real production traffic from 0.85 -> 0.6 ->
	// 0.8 after the original model (trained only on OpenYAP/oto, with no
	// acoustic echo path between channels) proved to have little real
	// signal on this pipeline's actual audio: 0.6 confirmed a real "mhh"
	// backchannel as a genuine interrupt on a real test call. The bypass was
	// retired entirely (not just re-tuned) after root-causing that failure
	// to a real gap — zero training exposure to device echo — and retraining
	// against Microsoft's AEC Challenge real-device recordings
	// (turn-taking/checkpoints_v3_aec). That retrain cut the false-confirm
	// rate on held-out real echo from 93.0% to 11.4%, but true-confirm speed
	// on real interruptions also dropped (median 140ms -> 3.46s, recall
	// 100% -> 84.8%) and a threshold/debounce sweep confirmed there's no
	// operating point that recovers both — a hard tradeoff in the model's
	// score distribution, not a tuning gap. A "fast" path slower than just
	// waiting for STT isn't a bypass worth having, so Turno's bargein
	// score is now only ever an assist on top of STT, which doesn't need to
	// be fast. 0.8 carries over as a starting point from the old bypass
	// tuning — re-tune against the "Turno frame" bargein logs from real
	// calls with the new model, the same way the old threshold was tuned.
	//
	// Turno originally also had a symmetric ResolveThreshold: a low
	// score would resolvePendingBargeIn() (declare "just a backchannel,
	// keep talking"). Removed entirely after production showed genuine
	// interruption attempts commonly scoring in the same ~0.37-0.5 band as
	// backchannels on this pipeline's real audio — the resolve path was
	// actively vetoing real barge-ins, making the bot impossible to
	// interrupt, which is strictly worse than a wrong assist (that just
	// costs one utterance needing one fewer word than usual). The decision
	// to stand down stays entirely with the existing STT-based checks
	// (MinWordsToInterrupt/isLikelyNoise/isLikelyEcho), which worked
	// correctly on their own before Turno existed.
	TurnoBargeinAssistThreshold float32

	// TurnoBargeinAssistWordsRelief: how many fewer words
	// MinWordsToInterrupt requires for an utterance where
	// TurnoBargeinAssistThreshold was met. Floored at 0 words (never
	// fewer) — this narrows the gate, it does not remove it.
	TurnoBargeinAssistWordsRelief int

	// VoiceUXInstructions are appended to the system prompt to instruct the LLM
	// how to format speech for a real-time voice interface. Override for custom behavior.
	VoiceUXInstructions string
}

func DefaultConfig() Config {
	return Config{
		SampleRate:               44100,
		Channels:                 1,
		BytesPerSamp:             2,
		MaxContextMessages:       100,
		MaxContextTokens:         DefaultMaxContextTokens,
		VoiceStyle:               VoiceF1,
		MinWordsToInterrupt:      2,
		Language:                 LanguageEn,
		STTTimeout:               30,
		LLMTimeout:               60,
		TTSTimeout:               30,
		BargeInVADThreshold:      0.007,
		BargeInVADTrailWindow:    1500 * time.Millisecond,
		EchoSuppressionThreshold: 0.35,
		FirstSpeaker:             FirstSpeakerBot,
		// Last-resort recovery net: if the session sits idle (or stuck after an
		// interrupt) this long with no user input, monitorInactivity prompts the
		// user again instead of leaving the call silent indefinitely. Previously
		// left at 0 (disabled) except where Telnyx explicitly overrode it.
		SilenceTimeout: 10 * time.Second,
		// Was a hardcoded, unconditional 1s sleep before every post-interrupt
		// reply — reduced to 100ms since echo suppressor now handles false
		// interrupts at the Telnyx inbound layer.
		PostInterruptBackoff: 100 * time.Millisecond,

		// SilenceConfirmationMs: after VAD detects speech end, wait this long
		// for the user to resume speaking before triggering the LLM pipeline.
		// Prevents "phantom interrupts" where a brief pause (exceeding the
		// VAD silence limit) triggers the bot while the user continues speaking.
		SilenceConfirmationMs: 800,

		ClientVAD:             false,
		TokenLevelTTS:         true,
		TTSMinTokenInterval:   4,
		SpeculativeLLM:        true,
		SpeculativePrerender:  speculativePrerenderEnabled(),
		SpeculativeIntervalMs: 300,
		AdaptivePacing:        true,
		TTSConnectionPoolSize: 3,
		ContextSummarization:  true,
		SummarizationPrompt:   "Summarize the following conversation turns in 1-2 sentences, keeping key facts and context:",
		STTRegion:             "",
		LLMRegion:             "",
		TTSRegion:             "",

		// On by default — see TurnoModelPath's doc comment. Set to "" to
		// disable (e.g. if the model asset genuinely isn't present).
		TurnoModelPath:     "assets/onnx/turno/model.onnx",
		TurnoTurnModelPath: "assets/onnx/turno/turn_v6.onnx",
		// 0 = off. Was 0.45, which fired on essentially every turn: the
		// hold triggers on p_incomplete + p_wait, and the v6 head reports
		// p_incomplete of 0.67-0.72 even on plainly finished sentences, so
		// the threshold was met constantly. Measured in production on
		// 2026-09-15: all three turns of a live call logged "Turno hold" and
		// paid the full 350ms, on transcripts like "Hello, how are you?" —
		// a flat 350ms added to every turn by a head that is miscalibrated
		// in one direction. The shadow logging beside it stays on, and this
		// goes back above zero when it says the head has been fixed.
		TurnoHoldThreshold:            0,
		TurnoHoldMs:                   350,
		TurnoHorizonAssistThreshold:   0.35,
		TurnoHorizonAssistFactor:      0.25,
		TurnoHorizonAssistMinMs:       120,
		TurnoBargeinAssistThreshold:   0.8,
		TurnoBargeinAssistWordsRelief: 1,
		VoiceUXInstructions:           "",
	}
}

type ConversationSession struct {
	mu              sync.RWMutex
	ID              string
	Context         []Message
	LastUser        string
	LastAssistant   string
	MaxMessages     int
	CurrentVoice    Voice
	CurrentLanguage Language
	Tools           []Tool
	toolCallCounts  map[string]int // Track how many times each tool has been called
	// UserMemory is rendered into the system prompt under "# User Information" when the host sets it
	// before SetSystemPrompt. Nothing in the orchestrator writes it: Close used to fill it with an LLM
	// call over the transcript, on a session discarded as the call ended, so no call ever read it.
	UserMemory string
	// CallerRecord is what the customer's CRM knows about the person on the call (name, company,
	// open deals, recent notes), looked up when the call starts. It is rendered into the system prompt
	// under its own heading, so it survives the prompt being rebuilt for a language change.
	CallerRecord string

	// MaxContextTokens budgets the CONVERSATION by size (the system prompt, call summary and
	// knowledge passage are pinned outside it); MaxMessages by count. Past either, the oldest turns
	// are folded into the call summary, never simply dropped — see context_budget.go. Zero disables
	// the token budget and leaves the count alone.
	MaxContextTokens int
	// trimmedMessages counts conversation dropped WITHOUT being summarised: only past
	// hardHistoryCeilingTokens, which a call reaches only if every fold has failed for an hour and
	// more. It is in the turn log (context_trimmed_msgs) and must read 0.
	trimmedMessages int
	// foldedMessages counts conversation folded into the call summary (context_folded_msgs).
	foldedMessages int
	// summarizer writes the call summary; without one nothing folds and nothing is dropped.
	summarizer HistorySummarizer
	foldLogger Logger
	// tokenMeter bills the folds' model calls to the conversation (they run on a context of their own).
	tokenMeter      *SessionMeter
	folding         bool
	nextFoldAttempt time.Time
	// unpairedLogged is how many unpaired tool messages GetContextCopy last reported, so an orphan
	// that stays in the history is logged once rather than on every model call.
	unpairedLogged atomic.Int64

	// basePrompt is the agent's own prompt, before buildSystemPrompt wraps it in the guidelines
	// and the language section. Kept so that a language change can REBUILD the system prompt
	// rather than patch it.
	//
	// Patching is what it used to do, and it produced a prompt that argued with itself. The
	// language section names the language nine times; the patch was a regex for the one sentence
	// "Always respond in X." So the usual startup order — SetSystemPrompt (session still on its
	// LanguageEn default) then SetLanguage(agent's language) — left one line saying Spanish and
	// eight still saying English, including the emphatic ones: "still reply in English", "every
	// word you produce must be in English", "answer it in English". Faced with 8-to-1 the model
	// drifted to English mid-call, on Spanish calls, which is exactly what callers reported.
	basePrompt string
	// speaking is Config.SpeakingRulesV2/V3/V4 when the session was made (NewSessionWithDefaults): which "# How you speak"
	// every rendering of this session's system prompt uses.
	speaking speakingRules
	// languageNote is Config.PinnedLanguageNote when the session was made (NewSessionWithDefaults): ReplyNotes.
	languageNote bool
	// languagesSection replaces the open language block of a session with no pinned language (SetCallerLanguages).
	languagesSection string
	// callerLanguages names them, and heardLanguage is the one the caller was last heard in (nil or "": not known).
	callerLanguages []string
	heardLanguage   func() Language
	// stepPrompt is the step message's content (SetStepPrompt), "" for none.
	stepPrompt string
}

func NewConversationSession(userID string) *ConversationSession {
	return &ConversationSession{
		ID:               userID,
		Context:          []Message{},
		MaxMessages:      20,
		MaxContextTokens: DefaultMaxContextTokens,
		CurrentVoice:     VoiceF1,
		CurrentLanguage:  LanguageEn,
		toolCallCounts:   make(map[string]int),
	}
}

func (s *ConversationSession) AddMessage(role, content string) {
	s.AddMessageRaw(Message{Role: role, Content: content})
}

// AddMessageRaw appends a message and never removes one. Past MaxMessages or MaxContextTokens it
// starts a fold of the oldest turns into the call summary, beside the call; the turns leave the
// context only once the summary holding them exists. See context_budget.go.
//
// It used to delete. The count cap sliced off the oldest messages (and, before that was fixed, the
// system prompt with them), and the token budget deleted oldest-first against a total that
// included the system prompt, so an agent with long instructions kept almost none of its call. On
// 2026-09-24 a caller said "soy Dani" and was asked for their name three more times in 65 seconds.
func (s *ConversationSession) AddMessageRaw(msg Message) {
	s.AddMessagesRaw(msg)
}

// AddMessagesRaw appends msgs together, as AddMessageRaw appends one: nothing can land between them.
func (s *ConversationSession) AddMessagesRaw(msgs ...Message) {
	s.mu.Lock()
	s.Context = append(s.Context, msgs...)
	dropped := s.enforceHardCeilingLocked()
	fold := s.maybeStartFoldLocked()
	logger := s.foldLogger
	for _, msg := range msgs {
		if msg.Role == "user" {
			s.LastUser = msg.Content
		} else if msg.Role == "assistant" && msg.Content != "" {
			s.LastAssistant = msg.Content
		}
	}
	s.mu.Unlock()
	if dropped > 0 && logger != nil {
		logger.Error("Conversation dropped WITHOUT a summary: the call outgrew the model's context and no fold succeeded — the caller's earlier turns are lost to the model",
			"messages_dropped", dropped, "ceiling_tokens", hardHistoryCeilingTokens)
	}
	if fold != nil {
		go fold()
	}
}

// knowledgeContextPrefix opens the knowledge-base message injectRagContext adds.
const knowledgeContextPrefix = "[Knowledge base context for this question."

// SetKnowledgeContext makes content the conversation's one knowledge-base message, replacing the
// previous retrieval rather than adding to it.
//
// Every turn's retrieval used to be appended and kept. A retrieval answers the question it was made
// for and nothing after it, but each one stayed at full size — 160 to 330 tokens on a real call —
// and the token budget trims oldest-first, so the budget spent itself on stale passages and dropped
// the conversation instead. On 2026-09-23 a hotel agent was told the caller's name on turn two and
// asked for it again on turn seven, while the model's prompt sat at the 2,500-token cap from the
// first turn.
func (s *ConversationSession) SetKnowledgeContext(content string) {
	s.mu.Lock()
	kept := make([]Message, 0, len(s.Context)+1)
	for i, m := range s.Context {
		if i > 0 && m.Role == "system" && strings.HasPrefix(m.Content, knowledgeContextPrefix) {
			continue
		}
		kept = append(kept, m)
	}
	s.Context = kept
	s.mu.Unlock()
	s.AddMessageRaw(Message{Role: "system", Content: content})
}

// SetStepPrompt makes content the conversation's step message, replacing the one there was ("" removes it): a system
// message of its own right after the system prompt, for the part of an agent's instructions that changes during a call
// (a workflow's current step, the details kept in it). Pinned like the system prompt, never trimmed.
//
// It was the end of the system prompt until 2026-11-26. A prompt cache matches whole prefixes, so every step change
// rewrote the whole request into the cache: the platform's rules and the agent's prompt, unchanged, and the
// conversation after them. Replayed from a production worker pod against Claude Haiku 5.5 (lokutor_tts
// finance/measurements/flow_latency_2026-11-26/, 28 pairs), the request that answers a step change read 0 of 6,600
// prompt tokens from the cache that way and 4,900 this way, at a third of the price; its first token came no sooner to
// speak of (paired median -1 ms, mean -22): at that size a cache write costs the model little time. On its own after the
// system prompt, the instructions stay where the model has always read them, before the conversation; after it, as the
// caller's latest turn's neighbour, the model used tú with an usted agent more often (22 against 12 of 80 replies).
func (s *ConversationSession) SetStepPrompt(content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := -1
	if s.stepPrompt != "" {
		for i, m := range s.Context {
			if i > 0 && m.Role == "system" && m.Content == s.stepPrompt {
				at = i
				break
			}
		}
	}
	s.stepPrompt = content
	switch {
	case at >= 0 && content == "":
		s.Context = append(s.Context[:at:at], s.Context[at+1:]...)
	case at >= 0:
		s.Context[at].Content = content
	case content != "":
		pos := 0
		if len(s.Context) > 0 && s.Context[0].Role == "system" {
			pos = 1
		}
		out := make([]Message, 0, len(s.Context)+1)
		out = append(out, s.Context[:pos]...)
		out = append(out, Message{Role: "system", Content: content})
		s.Context = append(out, s.Context[pos:]...)
	}
}

// StepPrompt is the step message's content (SetStepPrompt), "" for none.
func (s *ConversationSession) StepPrompt() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.stepPrompt
}

// asAfter is history (a copy of this session's context) as it would read had SetSystemPrompt been given system and
// SetStepPrompt step: what a turn director's decision would make the next request be (TurnPreview).
func (s *ConversationSession) asAfter(history []Message, system, step string) []Message {
	s.mu.RLock()
	rendered := composeSystemPromptRules(system, s.CurrentLanguage, s.UserMemory, s.CallerRecord, s.speaking)
	was := s.stepPrompt
	s.mu.RUnlock()
	out := append([]Message(nil), history...)
	if len(out) > 0 && out[0].Role == "system" && !strings.HasPrefix(out[0].Content, callSummaryPrefix) &&
		!strings.HasPrefix(out[0].Content, knowledgeContextPrefix) && (was == "" || out[0].Content != was) {
		out[0].Content = rendered
	} else {
		out = append([]Message{{Role: "system", Content: rendered}}, out...)
	}
	at := -1
	if was != "" {
		for i, m := range out {
			if i > 0 && m.Role == "system" && m.Content == was {
				at = i
				break
			}
		}
	}
	switch {
	case at >= 0 && step == "":
		out = append(out[:at:at], out[at+1:]...)
	case at >= 0:
		out[at].Content = step
	case step != "":
		out = append(out[:1:1], append([]Message{{Role: "system", Content: step}}, out[1:]...)...)
	}
	return out
}

// AsAfter is history as a turn director's preview would leave it (TurnPreview): what a guess asked from there is sent.
func (s *ConversationSession) AsAfter(history []Message, p *TurnPreview) []Message {
	return s.asAfter(history, p.SystemPrompt, p.StepPrompt)
}

// promptIs reports whether the session's prompt is what SetSystemPrompt was last given as system and SetStepPrompt as
// step.
func (s *ConversationSession) promptIs(system, step string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.basePrompt == system && s.stepPrompt == step
}

// TrimmedMessages is how many conversation messages the token budget has dropped this call.
func (s *ConversationSession) TrimmedMessages() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.trimmedMessages
}

func (s *ConversationSession) UpdateLastUserMessage(content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.Context) - 1; i >= 0; i-- {
		if s.Context[i].Role == "user" {
			s.Context[i].Content = content
			s.LastUser = content
			return
		}
	}
	// Fallback if no user message found
	s.Context = append(s.Context, Message{Role: "user", Content: content})
	s.LastUser = content
}

func (s *ConversationSession) SetTools(tools []Tool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Tools = tools
}

func (s *ConversationSession) GetTools() []Tool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.Tools
}

func (s *ConversationSession) ClearContext() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Context = []Message{}
	s.stepPrompt = ""
	s.LastUser = ""
	s.LastAssistant = ""
}

// NeedsSummarization reports whether the conversation is past its budget, i.e. a fold is due.
func (s *ConversationSession) NeedsSummarization() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.overBudgetLocked(s.conversationLocked())
}

// GetContextCopy is the history as a model is shown it, without any tool exchange a provider would
// reject (pairedToolMessages). Dropping one is a bug upstream, so it is logged.
func (s *ConversationSession) GetContextCopy() []Message {
	s.mu.RLock()
	contextCopy, dropped := pairedToolMessages(s.Context)
	logger := s.foldLogger
	s.mu.RUnlock()
	if dropped > 0 && logger != nil && s.unpairedLogged.Swap(int64(dropped)) != int64(dropped) {
		logger.Error("Unpaired tool messages left out of the model's context — a provider rejects the whole request over one, so something recorded a tool call or result on its own",
			"messages_dropped", dropped)
	}
	return contextCopy
}

func (s *ConversationSession) GetCurrentVoice() Voice {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.CurrentVoice
}

func (s *ConversationSession) GetCurrentLanguage() Language {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.CurrentLanguage == "na" || s.CurrentLanguage == "auto" {
		return ""
	}
	return s.CurrentLanguage
}

// RecordToolCall increments the call count for a tool and returns true if within limits,
// false if the tool has been called too many times (likely infinite loop).
func (s *ConversationSession) RecordToolCall(toolName string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolCallCounts[toolName]++
	// Limit tool calls to 3 per tool per session to prevent infinite loops
	return s.toolCallCounts[toolName] <= 3
}

// ResetToolCallCounts clears the tool call history (useful after user input or long pauses).
func (s *ConversationSession) ResetToolCallCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toolCallCounts = make(map[string]int)
}

// EOUText is the words behind one end-of-turn decision (Config.EOUTextSink); TurnSeq is the same number the eou_decision
// and eou_outcome log lines carry.
type EOUText struct {
	TurnSeq   int
	Text      string // the caller's transcript at decision time
	PrevAgent string // the agent's last reply, "" when it has not spoken yet
	Language  string
}
