package orchestrator

import (
	"math"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

// The background speech guard (2026-12-02, Config.BackgroundSpeechDb). A caller in a bar or with a TV on has other
// voices behind them, and the VAD hears those as speech: today they pause or cut the agent and are answered as the
// caller's turn ("it gets lost with parallel conversations"). The caller's own voice reaches their microphone far louder
// than anyone a metre or more away, so a level well under the caller's own is someone else's:
//
//   - the caller's level is the median of their last bgRefTurns (3) accepted turns (each turn's active speech level, below);
//     until the first turn is accepted nothing is gated
//   - speech more than BackgroundSpeechDb under it does not take the floor: no tentative barge-in, no pause or duck of
//     the agent, no "listening" status. It is watched while it goes on, and takes the floor the moment it is loud enough
//   - at its end, a segment still that far under is dropped: never transcribed or answered, the agent carries on as if
//     nothing had been said, and a line says so with the numbers (never its words)
//   - the safety valve: a caller who has become quieter for good (speakerphone, the phone on a shoulder) must never be
//     left in dead air. While the agent is silent, waiting for them, a segment that would be dropped is accepted as the
//     caller's turn when bgValveDrops (2) segments in a row have already been dropped with the agent silent, or when the
//     agent has waited more than bgValveWait (4 s) since it last spoke or a turn was accepted. The caller's level is
//     then re-measured: the reference becomes that segment's level alone. Over the agent's speech nothing changes.
//
// The level is measured on the audio the recogniser is sent (16 kHz, after the phone path's 8 -> 16 kHz upsample),
// skipping digital silence (the phone echo gate zeroes frames before they reach the stream). Level alone cannot tell a
// quiet caller from a loud neighbour: a speaker check (an embedding of the caller's voice) is the step after this one.

const (
	// bgFrameMs is the frame the level is measured on: the VAD's.
	bgFrameMs = 20
	// bgActiveBelowP95Db: frames within this of the segment's 95th-percentile frame are its speech; quieter ones are the
	// pauses, the VAD's lead-in and hangover. A soft syllable sits ~10 dB under the peak, a line's floor 30 dB or more.
	bgActiveBelowP95Db = 15.0
	// bgFloorDbfs: frames under this are never speech, whatever the segment's peak.
	bgFloorDbfs = -70.0
	// bgMinActiveMs: a segment with less active speech than this is not judged (not dropped, not referenced).
	bgMinActiveMs = 80
	// bgRefTurns: the caller's level is the median of this many of their last accepted turns. Three, not more: a caller's
	// level drifts during a call (one test call's went down 14.6 dB over five turns), and a longer memory lags it.
	bgRefTurns = 3
	// bgLogEvery: per call, every drop is logged up to bgLogFirst, then one in bgLogEvery (with the running count).
	bgLogFirst = 50
	bgLogEvery = 25
	// bgRecheckChunks: a watched segment is measured again every this many speaking chunks (60 ms at 20 ms chunks), so
	// a caller whose first sound was soft takes the floor at most that much later than they would have.
	bgRecheckChunks = 3
	// bgValveDrops: with the agent silent, once this many segments in a row have been dropped the next is accepted.
	// BACKGROUND_SPEECH_VALVE_DROPS overrides it.
	bgValveDrops = 2
	// bgValveWait: with the agent silent this long since it last spoke (or a turn was accepted), the next segment is
	// accepted. BACKGROUND_SPEECH_VALVE_WAIT_MS overrides it.
	bgValveWait = 4 * time.Second
)

// bgValveDropsLimit and bgValveWaitLimit are the valve's settings, from the environment when it sets them.
func bgValveDropsLimit() int {
	if v, err := strconv.Atoi(os.Getenv("BACKGROUND_SPEECH_VALVE_DROPS")); err == nil && v >= 0 {
		return v
	}
	return bgValveDrops
}

func bgValveWaitLimit() time.Duration {
	if v, err := strconv.Atoi(os.Getenv("BACKGROUND_SPEECH_VALVE_WAIT_MS")); err == nil && v > 0 {
		return time.Duration(v) * time.Millisecond
	}
	return bgValveWait
}

// speechLevel is pcm's active speech level in dBFS and how many milliseconds of it are active: the energy mean of the
// 20 ms frames within bgActiveBelowP95Db of the segment's 95th-percentile frame (P.56's idea, without its
// envelope), at 16 kHz. Frames of digital silence are skipped. -200, 0 when nothing is left.
func speechLevel(pcm []byte, rate int) (float64, int) {
	if rate > 0 && rate != 16000 {
		pcm = resampleTo16k(pcm, rate)
	}
	frame := 16000 * bgFrameMs / 1000 * 2
	energies := make([]float64, 0, len(pcm)/frame+1)
	for off := 0; off+frame <= len(pcm); off += frame {
		var sum float64
		for i := off; i < off+frame; i += 2 {
			v := float64(int16(uint16(pcm[i])|uint16(pcm[i+1])<<8)) / 32768
			sum += v * v
		}
		if sum == 0 {
			continue
		}
		energies = append(energies, sum/float64(frame/2))
	}
	if len(energies) == 0 {
		return -200, 0
	}
	sorted := append([]float64(nil), energies...)
	sort.Float64s(sorted)
	p95 := sorted[int(0.95*float64(len(sorted)-1))]
	thr := math.Max(p95*math.Pow(10, -bgActiveBelowP95Db/10), math.Pow(10, bgFloorDbfs/10))
	var sum float64
	n := 0
	for _, e := range energies {
		if e >= thr {
			sum += e
			n++
		}
	}
	if n == 0 {
		return -200, 0
	}
	return 10 * math.Log10(sum/float64(n)), n * bgFrameMs
}

// bgVerdict is what the guard makes of a segment's level.
type bgVerdict struct {
	level    float64 // the segment's active speech level, dBFS
	activeMs int
	ref      float64 // the caller's level, dBFS
	refTurns int     // how many accepted turns it is the median of
	judged   bool    // a reference exists and the segment has enough active speech to judge
	quiet    bool    // judged, and more than the threshold under the reference
}

// below is how far under the caller's level the segment is, in dB.
func (v bgVerdict) below() float64 { return v.ref - v.level }

// backgroundGuard is one stream's: the caller's level so far, and the segment in progress. Its own lock: turns are
// accepted on the utterance's goroutine, segments judged on the audio processor's.
type backgroundGuard struct {
	mu     sync.Mutex
	levels []float64 // the caller's accepted turns, oldest first, at most bgRefTurns

	// watching: the segment in progress has not taken the floor because it was heard as background. Only the audio
	// processor's goroutine reads or writes it.
	watching bool
	chunks   int // speaking chunks seen while watching: the segment is measured again every bgRecheckChunks

	dropped int // segments dropped in this call
	held    int // onsets held back in this call

	// The safety valve's: segments dropped in a row with the agent silent, and when a turn was last accepted as the
	// caller's (under mu: turns are accepted on the utterance's goroutine).
	silentDrops  int
	lastAccepted time.Time
}

// reference is the median of the caller's accepted levels and how many there are.
func (g *backgroundGuard) reference() (float64, int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := len(g.levels)
	if n == 0 {
		return 0, 0
	}
	s := append([]float64(nil), g.levels...)
	sort.Float64s(s)
	if n%2 == 1 {
		return s[n/2], n
	}
	return (s[n/2-1] + s[n/2]) / 2, n
}

// accept adds an accepted turn's level to the caller's. Any accepted turn ends a run of drops.
func (g *backgroundGuard) accept(level float64, activeMs int) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.silentDrops, g.lastAccepted = 0, time.Now()
	if activeMs < bgMinActiveMs {
		return false
	}
	g.levels = append(g.levels, level)
	if len(g.levels) > bgRefTurns {
		g.levels = g.levels[len(g.levels)-bgRefTurns:]
	}
	return true
}

// valve says whether a segment about to be dropped while the agent is silent is accepted instead: "dropped_in_a_row"
// when enough segments in a row have been dropped with the agent silent, "waited" when the agent has been waiting longer
// than the limit since it last spoke or a turn was accepted, "" otherwise (and the drop is counted). waited is that
// wait, -1 when neither has happened yet.
func (g *backgroundGuard) valve(now, agentEnd time.Time, drops int, wait time.Duration) (rule string, inARow int, waited time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	since := agentEnd
	if g.lastAccepted.After(since) {
		since = g.lastAccepted
	}
	waited = -1
	if !since.IsZero() {
		waited = now.Sub(since)
	}
	inARow = g.silentDrops
	switch {
	case g.silentDrops >= drops:
		rule = "dropped_in_a_row"
	case waited > wait:
		rule = "waited"
	default:
		g.silentDrops++
	}
	return rule, inARow, waited
}

// rebaseline makes level the caller's whole reference: the valve accepted a segment far under the old one.
func (g *backgroundGuard) rebaseline(level float64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.levels = []float64{level}
	g.silentDrops, g.lastAccepted = 0, time.Now()
}

// judge measures pcm against the caller's level: quiet when it is more than belowDb under it.
func (g *backgroundGuard) judge(pcm []byte, rate int, belowDb float64) bgVerdict {
	ref, n := g.reference()
	if n == 0 {
		return bgVerdict{}
	}
	level, active := speechLevel(pcm, rate)
	v := bgVerdict{level: level, activeMs: active, ref: ref, refTurns: n}
	if active < bgMinActiveMs {
		return v
	}
	v.judged = true
	v.quiet = v.below() > belowDb
	return v
}

// bgGuardDb is the stream's threshold, 0 when the guard is off (or the client marks speech itself).
func (ms *ManagedStream) bgGuardDb() float64 {
	if ms.orch == nil || ms.clientVAD {
		return 0
	}
	return ms.orch.conf().BackgroundSpeechDb
}

// backgroundHold runs on every chunk handleAudio gets, before anything reacts to the caller speaking, and reports
// whether the segment in progress is being held back as background. At the VAD's onset it judges what has been heard
// (the pre-speech buffer, which ends with this chunk): when there is a reference and the onset is not loud enough to
// be the caller, the segment is watched. While watched, every speaking chunk measures the segment so far; once it is
// within the threshold it stops being watched and takeFloor is due (returned as upgrade, run by handleAudio after the
// VAD event, from the state the stream is in by then). Off: false, false, and nothing is measured.
func (ms *ManagedStream) backgroundHold(event *VADEvent, isSpeaking bool, state StreamState) (held, upgrade bool) {
	db := ms.bgGuardDb()
	if db <= 0 {
		return false, false
	}
	if event != nil && event.Type == VADSpeechStart {
		ms.mu.Lock()
		onset := append([]byte(nil), ms.preSpeechBuf.Bytes()...)
		ms.mu.Unlock()
		v := ms.bg.judge(onset, int(ms.inputSampleRate), db)
		// Not loud enough to be the caller, or too little of it to tell yet: held until it is.
		ms.bg.watching = v.refTurns > 0 && (v.quiet || !v.judged)
		ms.bg.chunks = 0
		if ms.bg.watching {
			ms.bg.held++
			if ms.bg.held <= bgLogFirst || ms.bg.held%bgLogEvery == 0 {
				ms.logger.Info("Background speech: held back at its onset, the agent keeps the floor",
					"level_dbfs", round1(v.level), "reference_dbfs", round1(v.ref), "below_db", round1(v.below()),
					"threshold_db", db, "active_ms", v.activeMs, "judged", v.judged, "reference_turns", v.refTurns,
					"state", state, "held_total", ms.bg.held)
			}
		}
		return ms.bg.watching, false
	}
	// The chunk that ends the segment leaves the verdict to onVADEnd (dropBackground), which runs on it.
	if !ms.bg.watching || !isSpeaking || (event != nil && event.Type == VADSpeechEnd) {
		return ms.bg.watching, false
	}
	ms.bg.chunks++
	if ms.bg.chunks%bgRecheckChunks != 0 {
		return true, false
	}
	// userAudio holds the lead-in and every speaking chunk before this one (it is read only on this goroutine).
	v := ms.bg.judge(ms.userAudio, int(ms.inputSampleRate), db)
	if v.judged && !v.quiet {
		ms.bg.watching = false
		ms.logger.Info("Background speech: loud enough to be the caller after all, taking the floor",
			"level_dbfs", round1(v.level), "reference_dbfs", round1(v.ref), "below_db", round1(v.below()),
			"threshold_db", db, "active_ms", v.activeMs, "reference_turns", v.refTurns, "state", state)
		return false, true
	}
	return true, false
}

// callerSpeakingLocked reports whether the caller is speaking now, as the reply's side asks it (ms.mu held): the VAD
// hears a voice and it is not held back as background. ms.bg.watching is the audio goroutine's own; speechHeld is its
// copy for everybody else. With Config.ReplyOverBackground or the guard off, or with the client marking speech itself:
// vadSpeaking. The silence check-in (monitorInactivity) reads vadSpeaking on purpose: with the agent waiting, the safety
// valve may be about to take the held voice as the caller's, and a check-in would talk over it. So do the opening's
// waits: nothing is held before the caller's first accepted turn.
func (ms *ManagedStream) callerSpeakingLocked() bool { return ms.vadSpeaking && !ms.speechHeld }

// dropBackground decides, at the VAD's end, whether the segment that just ended is someone else's: still watched,
// judged, and quiet. A dropped segment is logged with its numbers (never its words) and never reaches the recogniser,
// unless the safety valve takes it as the caller's (the agent silent and waiting, after repeated drops or a long wait).
// A watched segment that is not dropped (too little speech to judge, it ended loud, or the valve took it) takes the
// floor now, as it would have at its onset. Off: false, and nothing is measured.
func (ms *ManagedStream) dropBackground(audio []byte, duration time.Duration, prevState StreamState) bool {
	db := ms.bgGuardDb()
	if db <= 0 {
		return false
	}
	watching := ms.bg.watching
	ms.bg.watching = false
	if !watching {
		return false
	}
	v := ms.bg.judge(audio, int(ms.inputSampleRate), db)
	if v.judged && v.quiet {
		now := time.Now()
		ms.mu.Lock()
		overAgent := ms.state == StateSpeaking || ms.state == StateProcessing ||
			(ms.playout.gen == ms.payloadGen && ms.playout.end.After(now))
		agentEnd := ms.playout.end
		ms.mu.Unlock()
		// Waiting for the caller: the safety valve may take this segment as theirs (never over the agent's speech).
		rule, inARow, waited := "", 0, time.Duration(-1)
		if !overAgent {
			rule, inARow, waited = ms.bg.valve(now, agentEnd, bgValveDropsLimit(), bgValveWaitLimit())
		}
		if rule == "" {
			ms.bg.dropped++
			if ms.bg.dropped <= bgLogFirst || ms.bg.dropped%bgLogEvery == 0 {
				ms.logger.Info("Background speech dropped: far quieter than the caller, not answered",
					"level_dbfs", round1(v.level), "reference_dbfs", round1(v.ref), "below_db", round1(v.below()),
					"threshold_db", db, "active_ms", v.activeMs, "duration_ms", duration.Milliseconds(),
					"audio_bytes", len(audio), "reference_turns", v.refTurns, "over_agent", overAgent,
					"state", prevState, "dropped_total", ms.bg.dropped)
			}
			return true
		}
		ms.bg.rebaseline(v.level)
		ms.logger.Info("Background speech: accepted after repeated drops, caller level re-measured",
			"level_dbfs", round1(v.level), "reference_dbfs", round1(v.ref), "below_db", round1(v.below()),
			"threshold_db", db, "active_ms", v.activeMs, "duration_ms", duration.Milliseconds(),
			"audio_bytes", len(audio), "reference_turns", v.refTurns, "rule", rule,
			"dropped_in_a_row", inARow, "waited_ms", waited.Milliseconds(), "state", prevState)
	} else {
		ms.logger.Info("Background speech: not dropped at its end, taking the floor now",
			"level_dbfs", round1(v.level), "reference_dbfs", round1(v.ref), "below_db", round1(v.below()),
			"threshold_db", db, "active_ms", v.activeMs, "judged", v.judged, "duration_ms", duration.Milliseconds())
	}
	ms.mu.Lock()
	state := ms.state
	ms.mu.Unlock()
	ms.closeConfirmationGateIfOpen()
	ms.takeFloor(state)
	return false
}

// noteCallerLevel adds a turn accepted as the caller's to their level. Off: nothing is measured.
func (ms *ManagedStream) noteCallerLevel(audio []byte) {
	if ms.bgGuardDb() <= 0 || len(audio) == 0 {
		return
	}
	level, active := speechLevel(audio, int(ms.inputSampleRate))
	if ms.bg.accept(level, active) {
		ref, n := ms.bg.reference()
		ms.logger.Info("Caller speech level",
			"level_dbfs", round1(level), "active_ms", active, "reference_dbfs", round1(ref), "reference_turns", n)
	}
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }
