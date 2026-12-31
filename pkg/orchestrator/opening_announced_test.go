package orchestrator

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type failingTTS struct{ recordingTTSProvider }

func (f *failingTTS) StreamSynthesize(context.Context, string, Voice, Language, func([]byte) error) error {
	return errors.New("no voice")
}

// openingLines runs a call with a fixed opening and nobody talking, and returns its transcript events in order.
func openingLines(t *testing.T, tts TTSProvider, set func(*Config)) (said []string, cut []TruncatedResponse, inContext []string) {
	t.Helper()
	cfg := DefaultConfig()
	cfg.SilenceTimeout, cfg.SpeculativeLLM, cfg.SampleRate = 0, false, 16000
	cfg.FirstSpeaker, cfg.OpeningMessage = FirstSpeakerBot, naturalOpening
	set(&cfg)
	orch := NewWithAllLayers(&MockSTTProvider{transcribeResult: "hi"}, &chunkedLLM{}, tts, nil, cfg, &NoOpLogger{})
	stream := orch.NewManagedStream(context.Background(), NewConversationSession("opening"))
	defer stream.Close()
	stream.SetPlaybackRate(16000)
	stream.NotifyTransportReady()
	quiet := time.After(1200 * time.Millisecond)
	for {
		select {
		case ev := <-stream.Events():
			switch ev.Type {
			case BotResponse:
				said = append(said, ev.Data.(string))
			case BotResponseTruncated:
				cut = append(cut, ev.Data.(TruncatedResponse))
			}
		case <-quiet:
			return said, cut, assistantLines(stream)
		}
	}
}

// A fixed opening said whole is announced once, word for word as it is remembered. It never was: a
// transcript began with the caller unless the caller had cut the opening.
func TestFixedOpeningIsAnnounced(t *testing.T) {
	for _, c := range []struct {
		name, want string
		set        func(*Config)
	}{
		{"plain", naturalOpening, func(*Config) {}},
		{"notice inside it", naturalOpeningN, func(c *Config) { c.RecordingNotice, c.RecordingNoticeNatural = naturalNotice, true }},
		{"notice before it", testNotice + " " + naturalOpening, func(c *Config) { c.RecordingNotice = testNotice }},
	} {
		t.Run(c.name, func(t *testing.T) {
			said, cut, inContext := openingLines(t, &saidTTS{audioMs: 200}, c.set)
			if len(said) != 1 || said[0] != c.want {
				t.Errorf("announced %q, want once %q", said, c.want)
			}
			if len(cut) != 0 {
				t.Errorf("taken back though it was said: %+v", cut)
			}
			if strings.Join(inContext, "|") != c.want {
				t.Errorf("remembered %q, want %q", inContext, c.want)
			}
		})
	}
}

// One that made no sound leaves neither the transcript nor the model's memory saying it was said.
func TestFixedOpeningNeverSaidIsTakenBack(t *testing.T) {
	said, cut, inContext := openingLines(t, &failingTTS{}, func(*Config) {})
	if len(said) != 1 || len(cut) != 1 || cut[0].Full != said[0] || cut[0].Spoken != "" || !cut[0].Emitted {
		t.Errorf("announced %q, taken back %+v", said, cut)
	}
	if len(inContext) != 0 {
		t.Errorf("still remembered: %q", inContext)
	}
}
