package orchestrator

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

const (
	testNotice  = "This call is recorded."
	testOpening = "Hi, this is Nova from Acme."
)

// saidTTS records what it is asked to say, in order, and gives each text audioMs of audio at once.
type saidTTS struct {
	mu      sync.Mutex
	texts   []string
	audioMs int
}

func (s *saidTTS) Synthesize(ctx context.Context, text string, voice Voice, lang Language) ([]byte, error) {
	return make([]byte, s.audioMs*32), nil
}
func (s *saidTTS) StreamSynthesize(ctx context.Context, text string, voice Voice, lang Language, onChunk func([]byte) error) error {
	s.mu.Lock()
	s.texts = append(s.texts, text)
	s.mu.Unlock()
	for sent := 0; sent < s.audioMs*32; sent += 3200 {
		if err := onChunk(make([]byte, 3200)); err != nil {
			return err
		}
	}
	return nil
}
func (s *saidTTS) Abort() error { return nil }
func (s *saidTTS) Name() string { return "saidTTS" }
func (s *saidTTS) said() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.texts...)
}

// audioGens collects the generation of every audio frame a stream sends.
type audioGens struct {
	mu   sync.Mutex
	gens map[int]int
}

func (a *audioGens) seen() map[int]int {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := map[int]int{}
	for g, n := range a.gens {
		out[g] = n
	}
	return out
}

// recordedCall is a call whose agent speaks first and says a recording notice, at 16 kHz.
func recordedCall(t *testing.T, log Logger, llm LLMProvider, tts TTSProvider, vad VADProvider, set func(*Config)) (*ManagedStream, *audioGens) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.SilenceTimeout, cfg.SpeculativeLLM, cfg.SampleRate = 0, false, 16000
	cfg.FirstSpeaker, cfg.RecordingNotice = FirstSpeakerBot, testNotice
	if set != nil {
		set(&cfg)
	}
	orch := NewWithAllLayers(&MockSTTProvider{transcribeResult: "hi"}, llm, tts, vad, cfg, log)
	stream := orch.NewManagedStream(context.Background(), NewConversationSession("recorded"))
	t.Cleanup(stream.Close)
	stream.SetPlaybackRate(16000)
	gens := &audioGens{gens: map[int]int{}}
	go func() {
		for ev := range stream.Events() {
			if ev.Type == AudioChunk {
				gens.mu.Lock()
				gens.gens[ev.Generation]++
				gens.mu.Unlock()
			}
		}
	}()
	return stream, gens
}

func callerSays(stream *ManagedStream, words string) {
	stream.session.AddMessage("user", words)
	stream.runLLMAndTTS(context.Background(), words)
}

// An agent that waits for whoever picked up to speak first waits on a recorded call too. It used to say notice and
// greeting at once, over their "hello?", which cut the notice. Their words are the first turn, and the agent's reply
// to them begins with the notice; when they say nothing, the opening does.
func TestRecordedCallWaitsForThemToSpeak(t *testing.T) {
	t.Run("they speak first", func(t *testing.T) {
		tts := &saidTTS{audioMs: 200}
		llm := &chunkedLLM{script: [][]string{{"Good morning, I am calling about your order."}}}
		stream, _ := recordedCall(t, &NoOpLogger{}, llm, tts, nil, func(c *Config) {
			c.OpeningWait, c.OpeningMessage = 700*time.Millisecond, testOpening
		})
		stream.NotifyTransportReady()
		time.Sleep(200 * time.Millisecond)
		if said := tts.said(); len(said) != 0 {
			t.Fatalf("the agent spoke while it was waiting for them: %q", said)
		}
		callerSays(stream, "Hello?")
		time.Sleep(700 * time.Millisecond) // past the wait: the opening must not follow
		want := []string{testNotice, "Good morning, I am calling about your order."}
		if said := tts.said(); !reflect.DeepEqual(said, want) {
			t.Fatalf("said %q, want %q", said, want)
		}
	})
	t.Run("nobody speaks", func(t *testing.T) {
		tts := &saidTTS{audioMs: 200}
		stream, _ := recordedCall(t, &NoOpLogger{}, &chunkedLLM{}, tts, nil, func(c *Config) {
			c.OpeningWait, c.OpeningMessage = 400*time.Millisecond, testOpening
		})
		stream.NotifyTransportReady()
		time.Sleep(200 * time.Millisecond)
		if said := tts.said(); len(said) != 0 {
			t.Fatalf("the agent spoke before the wait was over: %q", said)
		}
		waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 2 })
		if said, want := tts.said(), []string{testNotice, testOpening}; !reflect.DeepEqual(said, want) {
			t.Fatalf("said %q, want %q", said, want)
		}
	})
}

func count(texts []string, want string) int {
	n := 0
	for _, s := range texts {
		if s == want {
			n++
		}
	}
	return n
}

// A notice cut before its end is said again, whole, at the head of the agent's next reply: once. Heard to its end
// that second time, no later reply carries it. On a transport that flushes at a barge-in and on one that pauses and
// is then interrupted (a phone).
func TestRecordingNoticeCutIsSaidAgainOnce(t *testing.T) {
	for _, pauses := range []bool{false, true} {
		name := "flushing transport"
		if pauses {
			name = "pausing transport"
		}
		t.Run(name, func(t *testing.T) {
			log := &recordingLogger{}
			tts := &saidTTS{audioMs: 600}
			llm := &chunkedLLM{script: [][]string{{"I am calling about your order."}, {"It left the warehouse today."}}}
			stream, _ := recordedCall(t, log, llm, tts, nil, func(c *Config) { c.OpeningMessage = testOpening })
			stream.SetTransportPausesOnBargeIn(pauses)
			stream.NotifyTransportReady()
			waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 2 })
			if said, want := tts.said(), []string{testNotice, testOpening}; !reflect.DeepEqual(said, want) {
				t.Fatalf("the opening was said as %q, want the notice as a text of its own: %q", said, want)
			}

			time.Sleep(250 * time.Millisecond) // 250 of the notice's 600 ms have played
			stream.takeFloor(StateIdle)
			stream.confirmBargeInIfPending()
			callerSays(stream, "Who is this?")
			want := []string{testNotice, testOpening, testNotice, "I am calling about your order."}
			if said := tts.said(); !reflect.DeepEqual(said, want) {
				t.Fatalf("after a notice cut 250 ms in, said %q, want %q\n%s", said, want, log.dump())
			}
			if !log.has("WARN Recording notice cut before the caller heard all of it", "") {
				t.Fatalf("the cut notice left no evidence:\n%s", log.dump())
			}

			time.Sleep(1400 * time.Millisecond) // the notice and the reply play out
			callerSays(stream, "When does it arrive?")
			want = append(want, "It left the warehouse today.")
			if said := tts.said(); !reflect.DeepEqual(said, want) {
				t.Fatalf("after the notice was heard, said %q, want %q\n%s", said, want, log.dump())
			}
			if !log.has("INFO Recording notice heard in full", "") {
				t.Fatalf("the heard notice left no evidence:\n%s", log.dump())
			}
		})
	}
}

// Cut both times, it is not started a third time, and the log says so.
func TestRecordingNoticeIsNeverRestartedTwice(t *testing.T) {
	log := &recordingLogger{}
	tts := &saidTTS{audioMs: 600}
	llm := &chunkedLLM{script: [][]string{{"I am calling about your order."}, {"It left the warehouse today."}, {"Tomorrow morning."}}}
	stream, _ := recordedCall(t, log, llm, tts, nil, func(c *Config) { c.OpeningMessage = testOpening })
	stream.NotifyTransportReady()
	waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 2 })
	for _, words := range []string{"Who is this?", "Sorry, who?", "And when?"} {
		time.Sleep(200 * time.Millisecond)
		stream.takeFloor(StateIdle) // they speak over whatever is playing, 200 ms into it
		stream.confirmBargeInIfPending()
		callerSays(stream, words)
	}
	said := tts.said()
	if n := count(said, testNotice); n != recordingNoticeAttempts {
		t.Fatalf("the notice was started %d times, want %d: %q\n%s", n, recordingNoticeAttempts, said, log.dump())
	}
	if len(said) < 2 || said[len(said)-1] != "Tomorrow morning." || said[len(said)-2] != "It left the warehouse today." {
		t.Fatalf("the replies after the second cut: %q", said)
	}
	if log.count("WARN Recording notice cut again before the caller heard all of it: not restarted a second time") != 1 {
		t.Fatalf("giving up on the notice left no evidence:\n%s", log.dump())
	}
}

// The notice and the opening the model makes are one generation. The notice used to be generation 0 and the opening
// generation 1, current while the notice was still playing: speech over the notice was then checked against nothing.
func TestRecordingNoticeSharesTheOpeningsGeneration(t *testing.T) {
	tts := &saidTTS{audioMs: 300}
	llm := &chunkedLLM{script: [][]string{{"Hello, how can I help you today?"}}}
	stream, gens := recordedCall(t, &NoOpLogger{}, llm, tts, nil, nil)
	stream.NotifyTransportReady()
	waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 2 })
	if said, want := tts.said(), []string{testNotice, "Hello, how can I help you today?"}; !reflect.DeepEqual(said, want) {
		t.Fatalf("said %q, want %q", said, want)
	}
	waitUntil(t, "the audio", 2*time.Second, func() bool {
		n := 0
		for _, c := range gens.seen() {
			n += c
		}
		return n >= 6
	})
	if seen := gens.seen(); len(seen) != 1 {
		t.Fatalf("the notice and the opening went out as %d generations (frames by generation: %v)", len(seen), seen)
	}
}

// heldOpeningLLM gives its reply when the gate opens.
type heldOpeningLLM struct {
	gate  chan struct{}
	reply string
	mu    sync.Mutex
	asked int
}

func (g *heldOpeningLLM) Name() string { return "heldOpeningLLM" }
func (g *heldOpeningLLM) Complete(ctx context.Context, messages []Message, tools []Tool) (string, error) {
	return g.reply, nil
}
func (g *heldOpeningLLM) StreamComplete(ctx context.Context, messages []Message, tools []Tool, onChunk func(string) error, onToolCall func(ToolCallEventData) error) (string, error) {
	g.mu.Lock()
	g.asked++
	g.mu.Unlock()
	select {
	case <-g.gate:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return g.reply, onChunk(g.reply)
}
func (g *heldOpeningLLM) requests() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.asked
}

// A browser call on 2026-12-18, as the stream saw it: the notice plays; a sound in the room while the model is still
// writing the opening; then the notice itself, back through the microphone, transcribed word for word. The opening was
// discarded on the sound and never said, and the echo was answered as the caller's turn with no echo check: the
// opening's generation was current, the notice's audio was not of it. Now the opening waits behind the notice and is
// said, and the echo is checked against the notice and dropped.
func TestRecordingNoticeEchoIsNotACallerTurn(t *testing.T) {
	log := &recordingLogger{}
	notice := voiced(syllables(150, 0.9), 0.37) // 3 s
	tts := &scriptedTTS{first: notice, later: [][]byte{voiced(syllables(50, 2.0), 0.37)}}
	llm := &heldOpeningLLM{gate: make(chan struct{}), reply: "Hello, how can I help you today?"}
	stt := &lengthSTT{byLen: map[int]string{}}
	cfg := DefaultConfig()
	cfg.SilenceTimeout, cfg.SpeculativeLLM, cfg.SampleRate = 0, false, 16000
	cfg.FirstSpeaker, cfg.RecordingNotice = FirstSpeakerBot, testNotice
	orch := NewWithAllLayers(stt, llm, tts, webVAD(), cfg, log)
	session := NewConversationSession("notice-echo")
	session.CurrentLanguage = LanguageEn
	stream := orch.NewManagedStream(context.Background(), session)
	t.Cleanup(stream.Close)
	stream.SetPlaybackRate(16000)
	stream.SetTransportPlaysThroughBargeIn(true)
	go func() {
		for range stream.Events() {
		}
	}()
	stream.NotifyTransportReady()

	var start time.Time
	waitUntil(t, "the notice", 2*time.Second, func() bool {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		if len(stream.playout.segs) > 0 && len(stream.playout.segs[0].intervals) > 0 {
			start = stream.playout.segs[0].intervals[0].start
		}
		return !start.IsZero()
	})
	ttsCalls := func() int {
		tts.mu.Lock()
		defer tts.mu.Unlock()
		return tts.calls
	}
	utterance := func(audio []byte) {
		stream.userSpeakingSince = time.Now().Add(-time.Duration(len(audio)/32) * time.Millisecond)
		stream.mu.Lock()
		stream.vadSpeaking = false
		stream.userAudio = audio
		state := stream.state
		stream.mu.Unlock()
		stream.onVADEnd(state)
	}
	onset := func() {
		stream.mu.Lock()
		stream.vadSpeaking = true
		state := stream.state
		stream.mu.Unlock()
		stream.onVADStart(state)
	}

	// A sound in the room, 400 to 900 ms into the notice; the model's opening arrives in the middle of it.
	time.Sleep(time.Until(start.Add(400 * time.Millisecond)))
	onset()
	close(llm.gate)
	time.Sleep(time.Until(start.Add(900 * time.Millisecond)))
	utterance(make([]byte, 500*32)) // the recogniser makes nothing of it

	// The notice's last 600 ms before 1.9 s, back through the microphone 160 ms late, heard as its own words.
	const heardMs = 1900
	time.Sleep(time.Until(start.Add((heardMs - 450) * time.Millisecond)))
	onset()
	far := append(make([]byte, 16000*2), notice[:heardMs*32]...)
	far = append(far, make([]byte, 300*32)...)
	lagBytes, nearBytes := 8*echoFrameBytes, 30*echoFrameBytes
	near := attenuate(far[len(far)-lagBytes-nearBytes:len(far)-lagBytes], 0.3)
	stt.mu.Lock()
	stt.byLen[len(near)] = testNotice
	stt.mu.Unlock()
	stream.mu.Lock()
	gen := stream.payloadGen
	stream.mu.Unlock()
	stream.echoMu.Lock()
	stream.echoFarEndBuf, stream.echoNearEndBuf, stream.echoNearEndGen = far, near, gen
	stream.echoMu.Unlock()
	time.Sleep(time.Until(start.Add(heardMs * time.Millisecond)))
	utterance(near)

	waitUntil(t, "the echo check", 3*time.Second, func() bool {
		return log.has("INFO Barge-in looks like an echo of the bot's own speech", "")
	})
	// The opening is said, once, when the notice has played out: not over it, and not lost to either sound.
	for deadline := time.Now().Add(4 * time.Second); ttsCalls() != 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the opening was not said after the notice\n%s", log.dump())
		}
	}
	// The synthesis call is counted before its first audio is written to the playout, so wait for that (on a busy
	// machine the read came first and found no interval: a failure of the test, not of the stream).
	var openingAt time.Time
	for deadline := time.Now().Add(2 * time.Second); openingAt.IsZero() && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		stream.mu.Lock()
		for i := range stream.playout.segs {
			if seg := &stream.playout.segs[i]; !stream.isNoticeSegmentLocked(stream.playout.gen, seg) && len(seg.intervals) > 0 {
				openingAt = seg.intervals[0].start
			}
		}
		stream.mu.Unlock()
	}
	if openingAt.IsZero() || openingAt.Before(start.Add(3*time.Second-30*time.Millisecond)) {
		t.Fatalf("the opening plays from %v after the notice began, which lasts 3 s\n%s", openingAt.Sub(start), log.dump())
	}
	time.Sleep(400 * time.Millisecond)
	if n := ttsCalls(); n != 2 {
		t.Fatalf("%d texts were said, want the notice and the opening\n%s", n, log.dump())
	}
	if !log.has("INFO Recording notice heard in full", "") {
		t.Fatalf("the notice, never cut, was not recorded as heard\n%s", log.dump())
	}
	for _, m := range stream.session.GetContextCopy() {
		if m.Role == "user" && m.Content == testNotice {
			t.Fatalf("the notice's echo is in the conversation as the caller's words\n%s", log.dump())
		}
	}
}

// Speech that begins while an older generation's audio is still playing, the current one having sent none, is held to
// the barge-in checks like speech over the current reply. Audio an interruption stopped is not playing.
func TestSpeechOverAnEarlierReplyStillPlayingIsABargeIn(t *testing.T) {
	for _, stopped := range []bool{false, true} {
		stream := playThroughStream(t)
		now := time.Now()
		stream.mu.Lock()
		stream.playout.schedule(0, 1, testNotice, now, 3*time.Second)
		stream.payloadGen = 1 // a reply made and discarded: nothing of it was sent
		if stopped {
			stream.playoutStoppedGen = 0
		}
		stream.state = StateIdle
		stream.mu.Unlock()
		stream.takeFloor(StateIdle)
		stream.mu.Lock()
		pending := stream.pendingBargeIn && stream.pendingBargeGen == 1
		stream.mu.Unlock()
		if pending == stopped {
			t.Fatalf("audio stopped by an interruption: %v; speech over it opened a barge-in: %v", stopped, pending)
		}
	}
}
