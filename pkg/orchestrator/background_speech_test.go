package orchestrator

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// bgTone is rate-Hz PCM of a 440 Hz tone at amp (fraction of full scale), ms long: its level is 20*log10(amp/sqrt(2)).
func bgTone(amp float64, ms, rate int) []byte {
	n := rate * ms / 1000
	out := make([]byte, 0, 2*n)
	for i := 0; i < n; i++ {
		v := int16(amp * 32767 * math.Sin(2*math.Pi*440*float64(i)/float64(rate)))
		out = append(out, byte(v), byte(uint16(v)>>8))
	}
	return out
}

func bgToneDb(amp float64) float64 { return 20 * math.Log10(amp/math.Sqrt2) }

func TestSpeechLevelIsTheActiveSpeech(t *testing.T) {
	want := bgToneDb(0.1) // -23.0 dBFS
	speech := bgTone(0.1, 500, 16000)
	if l, a := speechLevel(speech, 16000); math.Abs(l-want) > 0.3 || a != 500 {
		t.Fatalf("tone alone: %.2f dBFS over %d ms, want %.2f over 500", l, a, want)
	}
	// The VAD's lead-in (a quiet line) and hangover, and the phone echo gate's zeroed frames, are not the speech.
	seg := append(append(bgTone(0.0005, 300, 16000), speech...), make([]byte, 16000*2*480/1000)...)
	if l, a := speechLevel(seg, 16000); math.Abs(l-want) > 0.3 || a != 500 {
		t.Fatalf("with lead-in and hangover: %.2f dBFS over %d ms, want %.2f over 500", l, a, want)
	}
	// Phone audio is measured as the recogniser hears it, upsampled to 16 kHz: the same level.
	if l, a := speechLevel(bgTone(0.1, 500, 8000), 8000); math.Abs(l-want) > 0.5 || a < 480 || a > 520 {
		t.Fatalf("8 kHz: %.2f dBFS over %d ms, want %.2f over ~500", l, a, want)
	}
	if l, a := speechLevel(make([]byte, 3200), 16000); a != 0 || l != -200 {
		t.Fatalf("digital silence: %.1f over %d ms, want nothing", l, a)
	}
}

func TestBackgroundGuardReferenceIsTheMedianOfTheLastTurns(t *testing.T) {
	var g backgroundGuard
	if v := g.judge(bgTone(0.001, 500, 16000), 16000, 15); v.judged || v.quiet {
		t.Fatalf("judged with no reference: %+v", v)
	}
	if g.accept(-10, bgMinActiveMs-20) {
		t.Fatal("a turn with too little speech set the caller's level")
	}
	for _, l := range []float64{-20, -30, -22} {
		g.accept(l, 500)
	}
	if ref, n := g.reference(); ref != -22 || n != 3 {
		t.Fatalf("reference %.1f of %d turns, want -22 of 3", ref, n)
	}
	g.accept(-12, 500) // the oldest (-20) leaves: -30, -22, -12
	if ref, n := g.reference(); ref != -22 || n != 3 {
		t.Fatalf("reference %.1f of %d turns, want -22 of 3", ref, n)
	}
	g.accept(-13, 500) // -22, -12, -13: one loud turn does not move it, two do
	if ref, _ := g.reference(); ref != -13 {
		t.Fatalf("reference %.1f, want -13", ref)
	}
}

func TestBackgroundGuardJudgesAgainstTheThreshold(t *testing.T) {
	var g backgroundGuard
	g.accept(bgToneDb(0.1), 500) // the caller: -23 dBFS
	for _, c := range []struct {
		amp           float64
		ms            int
		judged, quiet bool
	}{
		{0.1, 500, true, false},   // the caller
		{0.03, 500, true, false},  // 10.5 dB under: kept
		{0.015, 500, true, true},  // 16.5 dB under: someone else
		{0.01, 500, true, true},   // 20 dB under
		{0.01, 60, false, false},  // too little to judge
		{0.001, 2000, true, true}, // a far voice, long
	} {
		v := g.judge(bgTone(c.amp, c.ms, 16000), 16000, 15)
		if v.judged != c.judged || v.quiet != c.quiet {
			t.Errorf("amp %.3f, %d ms: judged %v quiet %v (%.1f dB under), want %v %v", c.amp, c.ms, v.judged, v.quiet, v.below(), c.judged, c.quiet)
		}
	}
}

// bgScriptVAD reports what the test says: speaking or not, and an event on the next chunk.
type bgScriptVAD struct {
	speaking bool
	next     *VADEvent
}

func (v *bgScriptVAD) Process([]byte) (*VADEvent, error) { e := v.next; v.next = nil; return e, nil }
func (v *bgScriptVAD) IsSpeaking() bool                  { return v.speaking }
func (v *bgScriptVAD) Reset()                            {}
func (v *bgScriptVAD) Clone() VADProvider                { return v }
func (v *bgScriptVAD) Name() string                      { return "bg-script" }

type bgCountingSTT struct{ calls atomic.Int32 }

func (s *bgCountingSTT) Transcribe(context.Context, []byte, Language) (TranscriptionResult, error) {
	s.calls.Add(1)
	return TranscriptionResult{Text: "Perdona, una pregunta sobre la reserva."}, nil
}
func (s *bgCountingSTT) Name() string { return "bg-counting" }

// bgEvents collects the stream's events in order.
type bgEvents struct {
	mu   sync.Mutex
	got  []EventType
	logs *capLogger
}

// line is the first log line with this message, nil if there is none.
func (e *bgEvents) line(msg string) map[string]interface{} {
	e.logs.mu.Lock()
	defer e.logs.mu.Unlock()
	for _, m := range e.logs.lines {
		if m["msg"] == msg {
			return m
		}
	}
	return nil
}

func (e *bgEvents) msgs() (out []interface{}) {
	e.logs.mu.Lock()
	defer e.logs.mu.Unlock()
	for _, m := range e.logs.lines {
		out = append(out, m["msg"])
	}
	return
}

func (e *bgEvents) run(stream *ManagedStream) {
	go func() {
		for ev := range stream.Events() {
			e.mu.Lock()
			e.got = append(e.got, ev.Type)
			e.mu.Unlock()
		}
	}()
}

func (e *bgEvents) types() []EventType {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]EventType(nil), e.got...)
}

func (e *bgEvents) has(t EventType) bool {
	for _, x := range e.types() {
		if x == t {
			return true
		}
	}
	return false
}

// bgStream is a phone-like stream (server VAD, the pacer pauses on a barge-in) with the agent speaking, whose caller
// has had one turn accepted at -23 dBFS. db is Config.BackgroundSpeechDb.
func bgStream(t *testing.T, db float64) (*ManagedStream, *bgScriptVAD, *bgCountingSTT, *bgEvents) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.SilenceTimeout = 0
	cfg.SampleRate = 16000
	cfg.SpeculativeLLM = false
	cfg.AdaptivePacing = false // its words-per-second guess would read the test's tone as a slow talker
	cfg.BackgroundSpeechDb = db
	vad := &bgScriptVAD{}
	stt := &bgCountingSTT{}
	logs := &capLogger{}
	orch := NewWithAllLayers(stt, &MockLLMProvider{completeResult: "Claro."}, fixedAudioTTS{}, vad, cfg, logs)
	stream := orch.NewManagedStream(context.Background(), NewConversationSession("bg"))
	t.Cleanup(stream.Close)
	stream.SetPlaybackRate(16000)
	stream.SetTransportPausesOnBargeIn(true)
	stream.noteCallerLevel(bgTone(0.1, 600, 16000))
	stream.mu.Lock()
	stream.state = StateSpeaking
	stream.payloadGen = 1
	stream.mu.Unlock()
	ev := &bgEvents{logs: logs}
	ev.run(stream)
	return stream, vad, stt, ev
}

// bgFeed sends pcm in 20 ms chunks, the VAD reporting speaking, with event on the first chunk.
func bgFeed(stream *ManagedStream, vad *bgScriptVAD, pcm []byte, speaking bool, event VADEventType) {
	for off := 0; off < len(pcm); off += 640 {
		end := min(off+640, len(pcm))
		vad.speaking = speaking
		if off == 0 && event != "" {
			vad.next = &VADEvent{Type: event}
		}
		stream.handleAudio(pcm[off:end])
	}
}

func bgPending(stream *ManagedStream) bool {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.pendingBargeIn
}

func bgState(stream *ManagedStream) StreamState {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.state
}

// A voice 20 dB under the caller's, over the agent: the agent keeps the floor (no barge-in, no pause, no status), and at
// its end the segment is dropped without being transcribed.
func TestBackgroundSpeechNeitherBargesInNorIsAnswered(t *testing.T) {
	stream, vad, stt, ev := bgStream(t, 15)
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "") // the line before it
	bgFeed(stream, vad, bgTone(0.01, 400, 16000), true, VADSpeechStart)
	if bgPending(stream) || bgState(stream) != StateSpeaking {
		t.Fatalf("background speech opened a barge-in (pending %v, state %v)", bgPending(stream), bgState(stream))
	}
	time.Sleep(150 * time.Millisecond) // past onVADEnd's shortest utterance
	bgFeed(stream, vad, bgTone(0.0005, 20, 16000), false, VADSpeechEnd)
	time.Sleep(150 * time.Millisecond)
	if n := stt.calls.Load(); n != 0 {
		t.Fatalf("background speech was transcribed (%d calls)", n)
	}
	if bgPending(stream) || bgState(stream) != StateSpeaking {
		t.Fatalf("after the drop: pending %v, state %v, want the agent still speaking", bgPending(stream), bgState(stream))
	}
	for _, bad := range []EventType{UserSpeaking, HoldPlayback, StopPlayback, Interrupted, TranscriptFinal} {
		if ev.has(bad) {
			t.Fatalf("background speech emitted %v (events %v)", bad, ev.types())
		}
	}
	if stream.bg.dropped != 1 || stream.bg.held != 1 {
		t.Fatalf("dropped %d held %d, want 1 and 1 (each leaves a log line); logs %v", stream.bg.dropped, stream.bg.held, ev.msgs())
	}
	if _, n := stream.bg.reference(); n != 1 {
		t.Fatalf("the dropped segment changed the caller's level (%d turns)", n)
	}
	// Rule 6: the drop leaves a line with its numbers, and never the words.
	line := ev.line("Background speech dropped: far quieter than the caller, not answered")
	if line == nil {
		t.Fatalf("no drop line (logs %v)", ev.msgs())
	}
	for _, k := range []string{"level_dbfs", "reference_dbfs", "below_db", "threshold_db", "active_ms", "duration_ms", "over_agent"} {
		if _, ok := line[k]; !ok {
			t.Errorf("the drop line has no %s: %v", k, line)
		}
	}
	if b, _ := line["below_db"].(float64); b < 15 || b > 25 {
		t.Errorf("below_db %v, want ~20", line["below_db"])
	}
	if _, ok := line["transcript"]; ok {
		t.Error("the drop line carries a transcript")
	}
	if ev.line("Background speech: held back at its onset, the agent keeps the floor") == nil {
		t.Errorf("the held-back barge-in left no line (logs %v)", ev.msgs())
	}
}

// The caller at their own level still barges in at the onset, as without the guard.
func TestBackgroundGuardLetsTheCallerBargeIn(t *testing.T) {
	stream, vad, stt, ev := bgStream(t, 15)
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(0.08, 20, 16000), true, VADSpeechStart)
	if !bgPending(stream) || bgState(stream) != StateListening {
		t.Fatalf("the caller's own speech did not open a barge-in (pending %v, state %v)", bgPending(stream), bgState(stream))
	}
	bgFeed(stream, vad, bgTone(0.08, 400, 16000), true, "")
	time.Sleep(150 * time.Millisecond)
	bgFeed(stream, vad, bgTone(0.0005, 20, 16000), false, VADSpeechEnd)
	deadline := time.Now().Add(2 * time.Second)
	for stt.calls.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if stt.calls.Load() == 0 {
		t.Fatalf("the caller's turn was not transcribed; logs %v", ev.msgs())
	}
	time.Sleep(100 * time.Millisecond)
	if !ev.has(UserSpeaking) {
		t.Fatalf("no UserSpeaking (events %v)", ev.types())
	}
}

// A caller whose first sound is soft is held back only until it is loud enough: then it barges in.
func TestBackgroundGuardSoftOnsetTakesTheFloorOnceLoud(t *testing.T) {
	stream, vad, _, ev := bgStream(t, 15)
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(0.005, 100, 16000), true, VADSpeechStart)
	if bgPending(stream) {
		t.Fatal("a soft onset opened a barge-in at once")
	}
	bgFeed(stream, vad, bgTone(0.08, 200, 16000), true, "")
	if !bgPending(stream) || bgState(stream) != StateListening {
		t.Fatalf("loud speech after a soft onset did not take the floor (pending %v, state %v)", bgPending(stream), bgState(stream))
	}
	time.Sleep(50 * time.Millisecond)
	if !ev.has(UserSpeaking) {
		t.Fatalf("no UserSpeaking once loud (events %v)", ev.types())
	}
}

// Off (the flag's default): nothing is measured, and quiet speech over the agent does exactly what it does without the
// guard: the barge-in opens at its onset, the client is told, and the segment is transcribed. The events are the same,
// in the same order, as for the caller's own voice.
func TestBackgroundGuardOffIsTodaysBehaviour(t *testing.T) {
	run := func(amp float64) ([]EventType, bool, int32, *ManagedStream) {
		stream, vad, stt, ev := bgStream(t, 0)
		bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
		bgFeed(stream, vad, bgTone(amp, 20, 16000), true, VADSpeechStart)
		pendingAtOnset := bgPending(stream)
		bgFeed(stream, vad, bgTone(amp, 400, 16000), true, "")
		time.Sleep(150 * time.Millisecond)
		bgFeed(stream, vad, bgTone(0.0005, 20, 16000), false, VADSpeechEnd)
		deadline := time.Now().Add(2 * time.Second)
		for stt.calls.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(300 * time.Millisecond)
		return ev.types(), pendingAtOnset, stt.calls.Load(), stream
	}
	quiet, quietPending, quietSTT, qs := run(0.01)
	loud, loudPending, loudSTT, _ := run(0.08)
	if !quietPending || !loudPending {
		t.Fatalf("barge-in at the onset: quiet %v loud %v, want both", quietPending, loudPending)
	}
	if quietSTT != 1 || loudSTT != 1 {
		t.Fatalf("transcriptions: quiet %d loud %d, want 1 each", quietSTT, loudSTT)
	}
	if len(quiet) != len(loud) {
		t.Fatalf("events differ:\nquiet %v\nloud  %v", quiet, loud)
	}
	for i := range quiet {
		if quiet[i] != loud[i] {
			t.Fatalf("events differ at %d:\nquiet %v\nloud  %v", i, quiet, loud)
		}
	}
	if _, n := qs.bg.reference(); n != 0 || qs.bg.held != 0 || qs.bg.dropped != 0 {
		t.Fatalf("the guard measured with the flag off: %d reference turns, %d held, %d dropped", n, qs.bg.held, qs.bg.dropped)
	}
}

// A turn waiting to see if the caller goes on (the end-of-turn wait) keeps waiting through someone else's speech, and
// the caller's own voice still ends the wait.
func TestBackgroundSpeechDoesNotEndTheEndOfTurnWait(t *testing.T) {
	stream, vad, _, _ := bgStream(t, 15)
	stream.mu.Lock()
	stream.state = StateProcessing
	gate := make(chan struct{})
	stream.confirmationGate = gate
	stream.mu.Unlock()
	closed := func() bool {
		select {
		case <-gate:
			return true
		default:
			return false
		}
	}
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(0.01, 300, 16000), true, VADSpeechStart)
	if closed() {
		t.Fatal("background speech ended the end-of-turn wait")
	}
	bgFeed(stream, vad, bgTone(0.08, 200, 16000), true, "")
	if !closed() {
		t.Fatal("the caller's own voice did not end the wait")
	}
}

func TestBackgroundValveRules(t *testing.T) {
	var g backgroundGuard
	now := time.Now()
	g.accept(-20, 500) // a turn accepted just now
	for i, want := range []string{"", "", "dropped_in_a_row"} {
		if rule, inARow, _ := g.valve(now, time.Time{}, 2, 4*time.Second); rule != want || inARow != i {
			t.Fatalf("segment %d: rule %q after %d in a row, want %q after %d", i+1, rule, inARow, want, i)
		}
	}
	g.rebaseline(-38)
	if ref, n := g.reference(); ref != -38 || n != 1 {
		t.Fatalf("after the valve the reference is %.1f of %d turns, want -38 of 1", ref, n)
	}
	if rule, inARow, _ := g.valve(now.Add(time.Second), time.Time{}, 2, 4*time.Second); rule != "" || inARow != 0 {
		t.Fatalf("the valve did not start a new run: %q after %d", rule, inARow)
	}
	g.accept(-37, 500)
	agentEnd := now.Add(10 * time.Second) // the agent spoke after the last accepted turn
	if rule, _, waited := g.valve(agentEnd.Add(3*time.Second), agentEnd, 2, 4*time.Second); rule != "" || waited != 3*time.Second {
		t.Fatalf("3 s after the agent: rule %q, waited %v", rule, waited)
	}
	if rule, _, waited := g.valve(agentEnd.Add(5*time.Second), agentEnd, 2, 4*time.Second); rule != "waited" || waited != 5*time.Second {
		t.Fatalf("5 s after the agent: rule %q, waited %v, want waited after 5 s", rule, waited)
	}
}

// bgSegment is one VAD segment of a 440 Hz tone at amp, ms long, after a quiet line: onset, speech, end.
func bgSegment(stream *ManagedStream, vad *bgScriptVAD, amp float64, ms int) {
	bgFeed(stream, vad, bgTone(0.0005, 300, 16000), false, "")
	bgFeed(stream, vad, bgTone(amp, ms, 16000), true, VADSpeechStart)
	time.Sleep(150 * time.Millisecond) // past onVADEnd's shortest utterance
	bgFeed(stream, vad, bgTone(0.0005, 20, 16000), false, VADSpeechEnd)
}

func bgWaitSTT(stt *bgCountingSTT, n int32) bool {
	deadline := time.Now().Add(2 * time.Second)
	for stt.calls.Load() < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return stt.calls.Load() >= n
}

// A caller who becomes 18 dB quieter mid-call (speakerphone, the phone on a shoulder) is never left in dead air: with
// the agent waiting for them, two segments are dropped, the third is answered, and from then on their new level is
// theirs.
func TestBackgroundValveHearsACallerWhoGotQuieter(t *testing.T) {
	stream, vad, stt, ev := bgStream(t, 15)
	stream.mu.Lock()
	stream.state = StateIdle // the agent has finished and waits for the caller
	stream.mu.Unlock()
	quiet := 0.1 * math.Pow(10, -18.0/20)
	bgSegment(stream, vad, quiet, 400)
	bgSegment(stream, vad, quiet, 400)
	time.Sleep(50 * time.Millisecond)
	if n := stt.calls.Load(); n != 0 || stream.bg.dropped != 2 {
		t.Fatalf("first two quieter segments: %d transcribed, %d dropped, want 0 and 2", n, stream.bg.dropped)
	}
	bgSegment(stream, vad, quiet, 400)
	if !bgWaitSTT(stt, 1) {
		t.Fatalf("the third segment was not answered: the caller is stuck (logs %v)", ev.msgs())
	}
	line := ev.line("Background speech: accepted after repeated drops, caller level re-measured")
	if line == nil {
		t.Fatalf("no valve line (logs %v)", ev.msgs())
	}
	if line["rule"] != "dropped_in_a_row" || line["dropped_in_a_row"] != 2 {
		t.Fatalf("valve line %v, want rule dropped_in_a_row after 2", line)
	}
	for _, k := range []string{"level_dbfs", "reference_dbfs", "below_db", "threshold_db", "active_ms", "duration_ms", "waited_ms"} {
		if _, ok := line[k]; !ok {
			t.Errorf("the valve line has no %s: %v", k, line)
		}
	}
	if ref, _ := stream.bg.reference(); math.Abs(ref-bgToneDb(quiet)) > 0.5 {
		t.Fatalf("reference %.1f dBFS after the valve, want the caller's new level %.1f", ref, bgToneDb(quiet))
	}
	// The caller's next turn at the new level passes on its own.
	time.Sleep(200 * time.Millisecond)
	stream.mu.Lock()
	stream.state = StateIdle
	stream.mu.Unlock()
	held, dropped := stream.bg.held, stream.bg.dropped
	bgSegment(stream, vad, quiet, 400)
	if !bgWaitSTT(stt, 2) {
		t.Fatal("the caller's next turn at the new level was not answered")
	}
	if stream.bg.held != held || stream.bg.dropped != dropped {
		t.Fatalf("the next turn at the new level was held (%d -> %d) or dropped (%d -> %d)", held, stream.bg.held, dropped, stream.bg.dropped)
	}
}

// The same caller after a long wait: with the agent silent longer than the valve's wait, the first quieter segment is
// answered.
func TestBackgroundValveAfterTheWait(t *testing.T) {
	t.Setenv("BACKGROUND_SPEECH_VALVE_WAIT_MS", "300")
	stream, vad, stt, ev := bgStream(t, 15)
	stream.mu.Lock()
	stream.state = StateIdle
	stream.mu.Unlock()
	time.Sleep(400 * time.Millisecond)
	bgSegment(stream, vad, 0.1*math.Pow(10, -18.0/20), 400)
	if !bgWaitSTT(stt, 1) {
		t.Fatalf("a quieter caller after the wait was not answered (logs %v)", ev.msgs())
	}
	if line := ev.line("Background speech: accepted after repeated drops, caller level re-measured"); line == nil || line["rule"] != "waited" {
		t.Fatalf("valve line %v, want rule waited", line)
	}
}

// Over the agent's speech the valve never acts: a TV keeps being held back and dropped, however often it talks.
func TestBackgroundValveNeverOverTheAgent(t *testing.T) {
	t.Setenv("BACKGROUND_SPEECH_VALVE_WAIT_MS", "100")
	stream, vad, stt, ev := bgStream(t, 15) // the agent speaking
	for i := 0; i < 4; i++ {
		bgSegment(stream, vad, 0.01, 400)
		if bgPending(stream) || bgState(stream) != StateSpeaking {
			t.Fatalf("segment %d over the agent took the floor (pending %v, state %v)", i+1, bgPending(stream), bgState(stream))
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := stt.calls.Load(); n != 0 || stream.bg.dropped != 4 {
		t.Fatalf("over the agent: %d transcribed, %d dropped, want 0 and 4", n, stream.bg.dropped)
	}
	if ev.line("Background speech: accepted after repeated drops, caller level re-measured") != nil {
		t.Fatal("the valve acted over the agent's speech")
	}
	if ev.has(UserSpeaking) {
		t.Fatal("background speech over the agent emitted UserSpeaking")
	}
}
