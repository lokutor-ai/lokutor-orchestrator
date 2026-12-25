package orchestrator

import (
	"context"
	"sync"
	"testing"
	"time"
)

// bgGatedLLM answers when the test lets it, so what the line sounds like at that moment is the test's choice.
type bgGatedLLM struct {
	asked chan struct{}
	once  sync.Once
	open  chan struct{}
}

func (l *bgGatedLLM) Complete(ctx context.Context, _ []Message, _ []Tool) (string, error) {
	l.once.Do(func() { close(l.asked) })
	select {
	case <-l.open:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return "Claro, se lo miro.", nil
}
func (l *bgGatedLLM) Name() string { return "gated" }

const (
	discardedLine = "Discarding generated response: caller started speaking again before playback began"
	droppedLine   = "Background speech dropped: far quieter than the caller, not answered"
)

// bgReplyStream is bgStream with the agent waiting and a model that answers on demand; the caller has just asked
// something (their own level, -23 dBFS) and the model has been asked for the reply.
func bgReplyStream(t *testing.T, db float64, on bool) (*ManagedStream, *bgScriptVAD, *bgGatedLLM, *bgEvents) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 0
	cfg.SampleRate = 16000
	cfg.SpeculativeLLM = false
	cfg.AdaptivePacing = false
	cfg.FirstSpeaker = FirstSpeakerUser
	cfg.BackgroundSpeechDb, cfg.ReplyOverBackground = db, on
	vad, logs := &bgScriptVAD{}, &capLogger{}
	llm := &bgGatedLLM{asked: make(chan struct{}), open: make(chan struct{})}
	orch := NewWithAllLayers(&bgCountingSTT{}, llm, fixedAudioTTS{}, vad, cfg, logs)
	stream := orch.NewManagedStream(context.Background(), NewConversationSession("bg-reply"))
	t.Cleanup(stream.Close)
	stream.SetPlaybackRate(16000)
	stream.SetTransportPausesOnBargeIn(true)
	stream.noteCallerLevel(bgTone(0.1, 600, 16000))
	ev := &bgEvents{logs: logs}
	ev.run(stream)
	bgSegment(stream, vad, 0.1, 400)
	select {
	case <-llm.asked:
	case <-time.After(3 * time.Second):
		t.Fatalf("the caller's turn never reached the model (logs %v)", ev.msgs())
	}
	return stream, vad, llm, ev
}

func bgWait(what func() bool) bool {
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if what() {
			return true
		}
	}
	return what()
}

// The caller's turn ends, a voice 20 dB under theirs starts while the reply is being made and
// is still going when it is ready. The reply is spoken; the voice is dropped at its end and changes nothing.
func TestReplyIsSpokenOverAHeldBackgroundVoice(t *testing.T) {
	stream, vad, llm, ev := bgReplyStream(t, 15, true)
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(0.01, 200, 16000), true, VADSpeechStart)
	close(llm.open)
	if !bgWait(func() bool { return ev.has(AudioChunk) }) {
		t.Fatalf("the caller hears nothing: no audio (discarded %v, logs %v)", ev.line(discardedLine) != nil, ev.msgs())
	}
	bgFeed(stream, vad, bgTone(0.01, 200, 16000), true, "")
	time.Sleep(150 * time.Millisecond)
	bgFeed(stream, vad, bgTone(0.0005, 20, 16000), false, VADSpeechEnd)
	if ev.line(discardedLine) != nil {
		t.Fatal("the reply was discarded for a background voice")
	}
	if ev.line(droppedLine) == nil {
		t.Fatalf("the background voice was not dropped (logs %v)", ev.msgs())
	}
	if bgPending(stream) || ev.has(Interrupted) {
		t.Fatalf("the background voice interrupted the reply (pending %v, events %v)", bgPending(stream), ev.types())
	}
}

// A held voice that gets as loud as the caller while the reply plays is the caller: the normal barge-in.
func TestHeldVoiceThatTurnsOutToBeTheCallerBargesIn(t *testing.T) {
	stream, vad, llm, ev := bgReplyStream(t, 15, true)
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(0.005, 100, 16000), true, VADSpeechStart)
	close(llm.open)
	if !bgWait(func() bool { return ev.has(AudioChunk) }) {
		t.Fatalf("no audio over the held voice (logs %v)", ev.msgs())
	}
	bgFeed(stream, vad, bgTone(0.08, 200, 16000), true, "")
	if !bgPending(stream) || bgState(stream) != StateListening {
		t.Fatalf("the caller did not take the floor (pending %v, state %v, logs %v)", bgPending(stream), bgState(stream), ev.msgs())
	}
	time.Sleep(150 * time.Millisecond)
	bgFeed(stream, vad, bgTone(0.0005, 20, 16000), false, VADSpeechEnd)
	if !bgWait(func() bool { return ev.has(Interrupted) }) {
		t.Fatalf("the barge-in was not confirmed (events %v)", ev.types())
	}
}

// Loud enough before the reply is ready: the caller has gone on, and the reply to their earlier words is discarded.
func TestHeldVoiceUpgradedBeforeTheReplyStillDiscardsIt(t *testing.T) {
	stream, vad, llm, ev := bgReplyStream(t, 15, true)
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(0.005, 100, 16000), true, VADSpeechStart)
	bgFeed(stream, vad, bgTone(0.08, 200, 16000), true, "")
	close(llm.open)
	if !bgWait(func() bool { return ev.line(discardedLine) != nil }) || ev.has(AudioChunk) {
		t.Fatalf("the reply was spoken over the caller (events %v)", ev.types())
	}
}

// The caller resuming at their own level discards the reply. With the guard off so does any voice, the quiet one
// included; with ReplyOverBackground off so does a voice the guard holds: as before.
func TestReplyIsDiscardedWhenTheCallerResumes(t *testing.T) {
	for _, c := range []struct {
		name    string
		db, amp float64
		on      bool
	}{
		{"on, the caller", 15, 0.08, true},
		{"on, guard off, the caller", 0, 0.08, true},
		{"on, guard off, a quiet voice", 0, 0.01, true},
		{"off, the caller", 15, 0.08, false},
		{"off, a held voice", 15, 0.01, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			stream, vad, llm, ev := bgReplyStream(t, c.db, c.on)
			bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
			bgFeed(stream, vad, bgTone(c.amp, 200, 16000), true, VADSpeechStart)
			close(llm.open)
			if !bgWait(func() bool { return ev.line(discardedLine) != nil }) {
				t.Fatalf("the reply was not discarded (logs %v)", ev.msgs())
			}
			if ev.has(AudioChunk) {
				t.Fatal("the agent spoke over the voice")
			}
		})
	}
}

// bgVoicedVAD says how long it has been quiet, as the listener's sounds ask: never, while it hears speech.
type bgVoicedVAD struct{ *bgScriptVAD }

func (bgVoicedVAD) SilenceFrames() int { return 0 }

// Every gate asks callerSpeakingLocked, and the listener's sounds count speech, from what handleAudio wrote: a held voice
// is the caller speaking with ReplyOverBackground off, and is not with it on.
func TestHeldVoiceCountsAsTheCallerUnlessOn(t *testing.T) {
	for _, on := range []bool{false, true} {
		stream, vad, llm, _ := bgReplyStream(t, 15, on)
		cfg := stream.orch.GetConfig()
		cfg.Backchannels = true
		stream.orch.UpdateConfig(cfg)
		stream.vad = bgVoicedVAD{vad}
		bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
		speech := func() time.Duration { stream.bc.mu.Lock(); defer stream.bc.mu.Unlock(); return stream.bc.speech }
		before := speech()
		bgFeed(stream, vad, bgTone(0.01, 200, 16000), true, VADSpeechStart)
		stream.mu.Lock()
		heard, caller := stream.vadSpeaking, stream.callerSpeakingLocked()
		stream.mu.Unlock()
		if !stream.bg.watching || !heard {
			t.Fatalf("on=%v: the voice is not held (watching %v, heard %v)", on, stream.bg.watching, heard)
		}
		if caller == on {
			t.Errorf("on=%v: the held voice counts as the caller speaking: %v", on, caller)
		}
		if counted := speech() > before; counted == on {
			t.Errorf("on=%v: the held voice counts towards a listener's sound: %v", on, counted)
		}
		close(llm.open)
	}
}
