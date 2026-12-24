package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"
)

// onsetVAD confirms speech as the production VAD does: after onsetMs of chunks in a row over its threshold, and ends it
// after onsetMs under it. The test sets the probability of the chunks it feeds.
type onsetVAD struct {
	prob            float64
	overMs, underMs int
	speaking        bool
}

const onsetVADMs = 192

func (v *onsetVAD) Process(chunk []byte) (*VADEvent, error) {
	ms := len(chunk) / 32
	if v.prob > v.LastEffectiveThreshold() {
		v.overMs, v.underMs = v.overMs+ms, 0
		if !v.speaking && v.overMs >= onsetVADMs {
			v.speaking = true
			return &VADEvent{Type: VADSpeechStart}, nil
		}
		return nil, nil
	}
	v.overMs, v.underMs = 0, v.underMs+ms
	if v.speaking && v.underMs >= onsetVADMs {
		v.speaking = false
		return &VADEvent{Type: VADSpeechEnd}, nil
	}
	return nil, nil
}
func (v *onsetVAD) IsSpeaking() bool                { return v.speaking }
func (v *onsetVAD) Reset()                          {}
func (v *onsetVAD) Clone() VADProvider              { return v }
func (v *onsetVAD) Name() string                    { return "onset" }
func (v *onsetVAD) LastProbability() float64        { return v.prob }
func (v *onsetVAD) LastEffectiveThreshold() float64 { return 0.2 }

// The phone call of 2026-12-24: the agent read an e-mail address back and asked "¿Me confirma que es ...?". The caller
// said "sí" five times; on a line that sends silence between words each arrived as 120-150 ms of sound, which the VAD
// scored as a voice for four or five frames and never confirmed (it asks for six). Four were never transcribed and the
// agent asked "¿Sigue ahí?". Here: a first turn the VAD confirms, the agent's reply heard to its end, then 140 ms of
// sound at the caller's level.
func TestShortReplyTheVADDidNotConfirm(t *testing.T) {
	const sent, unsent = "INFO Short sound at the caller's speech level that the VAD did not confirm: sent to the recogniser",
		"INFO Short sound at the caller's speech level that the VAD did not confirm: not transcribed"
	for _, c := range []struct {
		name       string
		on         bool
		prob       float64       // the VAD's score of the short sound
		db         float64       // its level (the caller's first turn is at -20)
		ms         int           // its length
		agentPlays time.Duration // how much of the agent's reply is still to play when it starts
		wantTurn   bool
		wantLog    string
		wantReason string
	}{
		{"a yes after the agent's question", true, 0.9, -21, 140, 0, true, sent, ""},
		{"the same with the switch off: logged, not answered", false, 0.9, -21, 140, 0, false, unsent, "reasonoff"},
		{"over the agent's audio: a listener's yes, or its echo", true, 0.9, -21, 140, 3 * time.Second, false, unsent, "reasonover_agent_audio"},
		{"a knock: loud, never a voice to the VAD", true, 0.05, -21, 140, 0, false, "", ""},
		{"far under the caller's level: the room", true, 0.9, -50, 140, 0, false, "", ""},
		{"a click", true, 0.9, -21, 40, 0, false, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			log := &recordingLogger{}
			cfg := DefaultConfig()
			cfg.FirstSpeaker = FirstSpeakerUser
			cfg.SampleRate = 16000
			cfg.SilenceTimeout = 0
			cfg.SpeculativeLLM = false
			cfg.RecoverShortReplies = c.on
			vad := &onsetVAD{}
			orch := NewWithAllLayers(&MockSTTProvider{transcribeResult: "Sí."}, &sequencedLLM{responses: []string{"¿Me confirma que es ese?", "Estupendo."}},
				&recordingTTS{}, vad, cfg, log)
			ms := orch.NewManagedStream(context.Background(), NewConversationSession("short-sound"))
			t.Cleanup(ms.Close)
			go func() {
				for range ms.Events() {
				}
			}()
			feed := func(db float64, dur int, prob float64) {
				for i := 0; i < dur/20; i++ {
					chunk := make([]byte, 640)
					if db != 0 {
						chunk = toneAt(db, 20)
					}
					vad.prob = prob
					ms.handleAudio(chunk)
					time.Sleep(20 * time.Millisecond)
				}
			}
			turns := func() (n int) {
				for _, m := range ms.session.GetContextCopy() {
					if m.Role == "user" {
						n++
					}
				}
				return
			}
			// The caller's first turn, which the VAD confirms, and the agent's reply to it.
			feed(-20, 600, 0.95)
			feed(0, 300, 0.01)
			deadline := time.Now().Add(5 * time.Second)
			for {
				ms.mu.Lock()
				idle := ms.state == StateIdle && ms.inflightUtterances == 0 && strings.Contains(ms.lastResponseText, "confirma")
				ms.mu.Unlock()
				if idle {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the first turn was not answered: %d caller turns", turns())
				}
				feed(0, 20, 0.01)
			}
			ms.mu.Lock()
			ms.playout.end = time.Now().Add(c.agentPlays) // the reply has played out, or has this much left
			ms.mu.Unlock()
			feed(0, 400, 0.01)
			feed(c.db, c.ms, c.prob)
			feed(0, 600, 0.01)
			time.Sleep(600 * time.Millisecond)
			if got := turns() == 2; got != c.wantTurn {
				t.Fatalf("caller turns = %d, answered = %v, want %v", turns(), got, c.wantTurn)
			}
			if n := log.count(sent) + log.count(unsent); (c.wantLog == "") != (n == 0) {
				t.Fatalf("%d evidence lines, want log %q", n, c.wantLog)
			}
			if c.wantLog != "" {
				found := false
				log.mu.Lock()
				for _, l := range log.lines {
					if strings.HasPrefix(l, c.wantLog) && strings.Contains(l, c.wantReason) {
						found = true
					}
				}
				log.mu.Unlock()
				if !found {
					t.Fatalf("no line %q with %q", c.wantLog, c.wantReason)
				}
			}
		})
	}
}

func TestShortReplyTrackerKeepsTheSoundAndItsLeadIn(t *testing.T) {
	var tr shortReplyTracker
	now := time.Now()
	var got shortReplySound
	var ok bool
	feed := func(db float64, ms int, speaking bool, prob float64) {
		for i := 0; i < ms/20; i++ {
			chunk := make([]byte, 640)
			if db != 0 {
				chunk = toneAt(db, 20)
			}
			now = now.Add(20 * time.Millisecond)
			if s, o := tr.note(chunk, chunk, 16000, speaking, prob, -20, now); o {
				got, ok = s, true
			}
		}
	}
	feed(0, 1000, false, 0.01)
	feed(-22, 140, false, 0.9)
	feed(0, 180, false, 0.3)
	if ok {
		t.Fatal("reported before the line had been quiet for the VAD's hangover")
	}
	feed(0, 20, false, 0.01)
	if !ok {
		t.Fatal("no sound reported")
	}
	if got.loudMs != 140 || got.spanMs != 340 || got.maxProb != 0.9 || got.belowDb < 1.5 || got.belowDb > 2.5 {
		t.Fatalf("sound = %+v, want 140 ms loud in a span of 340 ms, probability 0.9, ~2 dB under the speech peak", got)
	}
	if want := (shortReplyLeadMs + 340) * 32; len(got.audio) != want {
		t.Fatalf("%d bytes kept, want %d: the lead-in, the sound and the quiet after it", len(got.audio), want)
	}
	if lead := rmsDbfs(got.audio[:shortReplyLeadMs*32]); lead > -100 {
		t.Fatalf("lead-in at %.0f dBFS, want the silence before the sound", lead)
	}
	if snd := rmsDbfs(got.audio[shortReplyLeadMs*32 : (shortReplyLeadMs+140)*32]); snd < -23 || snd > -21 {
		t.Fatalf("sound at %.0f dBFS, want -22", snd)
	}
}
