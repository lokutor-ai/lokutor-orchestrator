package orchestrator

import "time"

// A one-word reply the VAD never confirms (2026-12-24, Config.RecoverShortReplies).
//
// The VAD confirms speech after six frames in a row over its threshold, 192 ms. On a phone line that sends silence
// between words (the handset's or the carrier's own gate), a "sí" arrives as 120-150 ms of sound: the vowel alone. A
// caller answered "¿Me confirma que es ...?" with "sí" five times in fifteen seconds; the VAD scored each of them over
// its threshold for four or five frames, one reached six, and for the other four nothing was transcribed, nothing was
// logged (the evidence line of unconfirmed_speech.go starts at 300 ms) and the agent asked "¿Sigue ahí?". The
// recogniser, given the same sounds afterwards, read "Sí." for four of the five.
//
// With the switch on, such a sound is handed to the recogniser as an utterance, by what was measured and not by what
// was said:
//   - level: it is as loud as the caller's own voice (within unconfirmedBelowPeakDb of the loudest 20 ms of the speech
//     the VAD last confirmed), for shortReplyMinMs to shortReplyMaxMs. Nothing is recovered before the caller's first
//     confirmed speech: there is no voice to compare with;
//   - voice: the VAD scored at least one frame of it over its own threshold;
//   - timing: it started after the agent's audio had played out, the stream is idle (no turn being written or spoken,
//     no utterance in flight, no barge-in pending), and the line has been quiet since for as long as the VAD waits
//     before ending an utterance (shortReplyQuietMs).
//
// From there it is an utterance like any other: the recogniser's words, or their absence ("Utterance discarded as
// noise"), and every gate after it. A sound that fails the timing is logged and left alone.
//
// With the switch off nothing changes but the log: a sound that passes level and voice leaves one line, so a call
// where short replies vanish shows them.
const (
	// shortReplyMinMs of speech-level audio is a syllable (specLoudMsAfter: a short word is ~60 ms of loud frames).
	shortReplyMinMs = 80
	// shortReplyMaxMs: longer than this the VAD's own onset has had three chances to confirm it; what it still does
	// not confirm is logged by unconfirmed_speech.go and is not a one-word reply.
	shortReplyMaxMs = 600
	// shortReplyQuietMs of quiet ends the sound: the VAD's hangover in production (six frames).
	shortReplyQuietMs = 192
	// shortReplyLeadMs of audio before the sound goes to the recogniser with it, as an utterance's lead-in does.
	shortReplyLeadMs = 200
)

// shortReplyTracker is touched only from handleAudio (the audio goroutine).
type shortReplyTracker struct {
	audio   []byte // the caller's latest audio, at the stream's input rate: a sound, its lead-in and the quiet after it
	loudMs  int
	quietMs int
	spanMs  int // from the sound's first loud chunk to now
	peakDb  float64
	maxProb float64
}

// shortReplySound is one finished sound that the VAD did not confirm.
type shortReplySound struct {
	audio            []byte
	started          time.Time
	loudMs, spanMs   int
	levelDb, belowDb float64
	maxProb          float64
}

func (t *shortReplyTracker) reset() {
	t.loudMs, t.quietMs, t.spanMs, t.peakDb, t.maxProb = 0, 0, 0, 0, 0
}

// note takes one chunk: raw at the input rate (rate), pcm16k for its level. speechPeakDb is the caller's own speech
// level (0: none confirmed yet). It returns a sound when one has just ended.
func (t *shortReplyTracker) note(raw, pcm16k []byte, rate int, speaking bool, prob, speechPeakDb float64, now time.Time) (shortReplySound, bool) {
	if rate <= 0 || len(raw) < 2 || len(pcm16k) < 2 {
		return shortReplySound{}, false
	}
	bytesPerMs := rate * 2 / 1000
	keep := (shortReplyLeadMs + shortReplyMaxMs + 2*shortReplyQuietMs) * bytesPerMs
	t.audio = append(t.audio, raw...)
	if len(t.audio) > 2*keep {
		t.audio = append(t.audio[:0], t.audio[len(t.audio)-keep:]...)
	}
	if speaking || speechPeakDb == 0 {
		// Confirmed speech carries its own start (the utterance's lead-in); before any, there is no level to go by.
		t.reset()
		return shortReplySound{}, false
	}
	ms := len(pcm16k) / 32
	level := rmsDbfs(pcm16k)
	if level >= speechPeakDb-unconfirmedBelowPeakDb {
		if t.loudMs == 0 {
			t.spanMs = 0
		}
		t.loudMs += ms
		t.spanMs += ms
		t.quietMs = 0
		if t.peakDb == 0 || level > t.peakDb {
			t.peakDb = level
		}
		if prob > t.maxProb {
			t.maxProb = prob
		}
		return shortReplySound{}, false
	}
	if t.loudMs == 0 {
		return shortReplySound{}, false
	}
	// The VAD's score trails the sound by a frame or two: it still counts.
	if prob > t.maxProb {
		t.maxProb = prob
	}
	t.quietMs += ms
	t.spanMs += ms
	if t.quietMs < shortReplyQuietMs {
		return shortReplySound{}, false
	}
	// By the audio's own length, not the clock: kept audio replayed after a listener's sound arrives in a burst.
	s := shortReplySound{started: now.Add(-time.Duration(t.spanMs) * time.Millisecond), loudMs: t.loudMs, spanMs: t.spanMs, levelDb: t.peakDb,
		belowDb: speechPeakDb - t.peakDb, maxProb: t.maxProb}
	n := (shortReplyLeadMs + t.spanMs) * bytesPerMs
	if n > len(t.audio) {
		n = len(t.audio)
	}
	n -= n % 2
	s.audio = append([]byte(nil), t.audio[len(t.audio)-n:]...)
	t.reset()
	return s, true
}

// noteShortReply feeds the tracker from handleAudio and, for a sound that is a voice at the caller's level, either
// hands it to the recogniser as an utterance (RecoverShortReplies, when the caller has the floor) or logs it.
func (ms *ManagedStream) noteShortReply(raw, pcm16k []byte, speaking bool, state StreamState, now time.Time) {
	prob, thr := -1.0, -1.0
	if p, ok := ms.vad.(interface{ LastProbability() float64 }); ok {
		prob = p.LastProbability()
	}
	s, ok := ms.shortReply.note(raw, pcm16k, int(ms.inputSampleRate), speaking, prob, ms.unconfirmed.peakDb, now)
	if !ok || s.loudMs < shortReplyMinMs || s.loudMs > shortReplyMaxMs {
		return
	}
	if p, ok := ms.vad.(interface{ LastEffectiveThreshold() float64 }); ok {
		thr = p.LastEffectiveThreshold()
	}
	if thr < 0 || s.maxProb <= thr {
		return // level alone is a knock or a door: the VAD never took any of it for a voice
	}
	ms.mu.Lock()
	playing := ms.playout.end.After(s.started) && ms.playout.gen > ms.playoutStoppedGen
	inflight, pending := ms.inflightUtterances, ms.pendingBargeIn
	ms.mu.Unlock()
	why := ""
	switch {
	case ms.orch == nil || !ms.orch.conf().RecoverShortReplies:
		why = "off"
	case playing:
		why = "over_agent_audio"
	case state != StateIdle:
		why = "agent_busy"
	case inflight > 0:
		why = "utterance_in_flight"
	case pending:
		why = "barge_in_pending"
	case !ms.userSpeechEnd.IsZero() && now.Sub(ms.userSpeechEnd) < 200*time.Millisecond:
		why = "just_after_speech"
	}
	fields := []interface{}{"loud_ms", s.loudMs, "span_ms", s.spanMs, "level_dbfs", s.levelDb,
		"below_speech_peak_db", s.belowDb, "max_probability", s.maxProb, "threshold", thr, "state", state}
	if why != "" {
		ms.logger.Info("Short sound at the caller's speech level that the VAD did not confirm: not transcribed",
			append(fields, "reason", why)...)
		return
	}
	ms.logger.Info("Short sound at the caller's speech level that the VAD did not confirm: sent to the recogniser", fields...)
	// As the VAD's own start and end would have run it, with the sound and its lead-in as the utterance.
	ms.specSTT.invalidate()
	ms.userAudio, ms.speechAudioBuf = nil, ms.speechAudioBuf[:0]
	ms.onVADStart(state)
	ms.userAudio = s.audio
	ms.speechAudioBuf = append(ms.speechAudioBuf, s.audio...)
	ms.userSpeakingSince = s.started
	ms.onVADEnd(StateListening)
}
