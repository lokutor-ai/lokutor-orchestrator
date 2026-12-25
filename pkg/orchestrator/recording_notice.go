package orchestrator

import (
	"context"
	"strings"
	"time"
)

// The recording notice (Config.RecordingNotice) is a disclosure, so the platform says it, never the model, and it
// keeps its own account of whether the other person heard it.
//
// It is the first thing the agent says, whatever that turns out to be: its configured first message, the opening the
// model makes up, or, for an agent that waits for whoever picked up to speak first (Config.OpeningWait), its reply to
// them. It is always a segment of its own at the head of that reply's generation:
//
//   - The opening used to be one text, notice and greeting, spoken at once even by an agent set to wait, over the
//     "hello?" of the person answering. They cut it, and the rest of the notice was never said.
//   - With a model-made opening the notice was generation 0 and the opening generation 1, made while the notice
//     played. Speech over a reply is only checked against the agent's own voice when that reply is the current
//     generation, so the notice coming back through a browser's microphone was answered as the caller's turn, and a
//     sound during it discarded the opening.
//
// What was heard of it is read from the playout timeline, as for any reply (spoken_truth.go). Cut before its end, it
// is said again, whole, at the head of the agent's next reply: once. It is never restarted a second time, and every
// outcome is logged.

// recordingNoticeAttempts is how many times a call starts its notice: the first, and one restart.
const recordingNoticeAttempts = 2

type recordingNotice struct {
	// armed: this call's agent speaks first, so it says a notice when one is configured. text is read when it is first
	// due (a host may set it after the stream exists).
	armed bool
	text  string
	// said is how many times it has been started; gen and segID are the latest start's generation and segment.
	said  int
	gen   int
	segID int
	// pending: the next segment begun for gen is the notice (beginSegmentLocked takes its id).
	pending bool
	// settled: the latest start's outcome is known. heard: they heard it to its end.
	settled bool
	heard   bool
	// woven: the latest start is inside the agent's own words (Config.RecordingNoticeNatural,
	// recording_notice_natural.go): its segment holds those words too. placed: a segment's text has it.
	woven  bool
	placed bool
}

// armRecordingNotice gives the stream its notice. Only an agent that speaks first says one, as before.
func (ms *ManagedStream) armRecordingNotice() {
	if ms.orch == nil || ms.orch.conf().FirstSpeaker != FirstSpeakerBot {
		return
	}
	ms.mu.Lock()
	ms.notice = recordingNotice{armed: true, gen: -1, segID: -1}
	ms.mu.Unlock()
}

// noticeSegmentLocked is the latest notice's segment on the playout timeline, nil when none of it reached the
// transport or the timeline has moved on (ms.mu held).
func (ms *ManagedStream) noticeSegmentLocked() *spokenSegment {
	n := &ms.notice
	if n.said == 0 || n.pending || ms.playout.gen != n.gen {
		return nil
	}
	for i := range ms.playout.segs {
		if ms.playout.segs[i].id == n.segID {
			return &ms.playout.segs[i]
		}
	}
	return nil
}

// isNoticeSegmentLocked reports whether seg of gen's timeline is the recording notice (ms.mu held).
func (ms *ManagedStream) isNoticeSegmentLocked(gen int, seg *spokenSegment) bool {
	n := &ms.notice
	return n.said > 0 && !n.woven && !n.pending && n.gen == gen && seg.id == n.segID // a woven notice's segment is the agent's words too
}

// withoutNoticeLocked is text without the notice gen's reply began with (ms.mu held).
func (ms *ManagedStream) withoutNoticeLocked(gen int, text string) string {
	n := &ms.notice
	if n.said == 0 || n.gen != gen || n.text == "" {
		return text
	}
	if n.woven {
		return withoutWovenNotice(text, n.text)
	}
	t := strings.TrimSpace(text)
	if rest, ok := strings.CutPrefix(t, n.text); ok {
		return strings.TrimSpace(rest)
	}
	return text
}

// settleRecordingNoticeLocked decides whether the latest notice was heard to its end, from what had played of it by
// at (ms.mu held). why says what settled it, for the log.
func (ms *ManagedStream) settleRecordingNoticeLocked(at time.Time, why string) {
	n := &ms.notice
	if n.text == "" || n.said == 0 || n.settled || n.heard {
		return
	}
	n.settled = true
	var heardFor, sched time.Duration
	wovenHeard := false
	if seg := ms.noticeSegmentLocked(); seg != nil {
		heardFor, sched = seg.heardBefore(at), seg.sched
		wovenHeard = n.woven && wovenNoticeHeard(seg, n.text, at)
	}
	n.pending = false
	if sched <= 0 {
		n.woven, n.placed = false, false
		// None of it reached the transport (the caller was speaking, the turn was cancelled): that was not a start.
		n.said--
		ms.logger.Warn("Recording notice not said: none of it reached the caller",
			"gen", n.gen, "why", why, "starts_so_far", n.said)
		return
	}
	if heardFor >= sched-segmentTailGrace(sched) || wovenHeard {
		n.heard = true
		ms.logger.Info("Recording notice heard in full", "gen", n.gen, "start", n.said, "ms", sched.Milliseconds(),
			"inside_reply", n.woven, "heard_ms", heardFor.Milliseconds())
		return
	}
	if n.said >= recordingNoticeAttempts {
		ms.logger.Warn("Recording notice cut again before the caller heard all of it: not restarted a second time",
			"gen", n.gen, "why", why, "heard_ms", heardFor.Milliseconds(), "of_ms", sched.Milliseconds())
		return
	}
	ms.logger.Warn("Recording notice cut before the caller heard all of it: the agent's next reply begins with it",
		"gen", n.gen, "why", why, "heard_ms", heardFor.Milliseconds(), "of_ms", sched.Milliseconds())
}

// settleRecordingNoticeOnInterruptLocked settles a notice of the reply being interrupted now (ms.mu held).
func (ms *ManagedStream) settleRecordingNoticeOnInterruptLocked(gen int, now time.Time) {
	n := &ms.notice
	if n.said == 0 || n.settled || n.gen != gen {
		return
	}
	at := now
	if o := ms.onset; o.gen == gen && !o.at.IsZero() {
		switch {
		case ms.pausesOnBargeIn:
			at = o.at // the queue has been paused since they started speaking
		case ms.ducksOnBargeIn && o.stopped && !o.heldAt.IsZero():
			at = o.heldAt
		}
	}
	ms.settleRecordingNoticeLocked(at, "interrupted")
}

// recordingNoticeDueLocked returns the notice when gen's speech must begin with it: it has not been said, or its one
// earlier start was cut before its end (ms.mu held). The caller speaks it at once, as a segment of gen.
func (ms *ManagedStream) recordingNoticeDueLocked(gen int, now time.Time) string {
	n := &ms.notice
	if !n.armed || n.heard {
		return ""
	}
	if n.said == 0 {
		if n.text = strings.TrimSpace(ms.orch.conf().RecordingNotice); n.text == "" {
			n.armed = false // an unrecorded call
			return ""
		}
	}
	if n.said > 0 {
		if gen <= n.gen {
			return "" // this generation is the one saying it
		}
		ms.settleRecordingNoticeLocked(now, "next_reply")
		if n.heard || n.said >= recordingNoticeAttempts {
			return ""
		}
	}
	n.said++
	n.gen, n.segID, n.pending, n.settled = gen, -1, true, false
	n.woven, n.placed = false, false
	ms.logger.Info("Recording notice: saying it", "gen", gen, "start", n.said, "inside_reply", ms.orch.conf().RecordingNoticeNatural)
	return n.text
}

// speakRecordingNoticeIfDue says the notice at the head of gen when it is due. runLLMAndTTS calls it before asking the
// model, so the notice plays while the reply is made; speakText calls it for every other way a reply starts.
func (ms *ManagedStream) speakRecordingNoticeIfDue(ctx context.Context, gen int) {
	if ms.orch.conf().RecordingNoticeNatural {
		return // said inside the reply's first words (weaveRecordingNotice)
	}
	ms.mu.Lock()
	text := ""
	if ms.recordingNoticePlayingLocked(gen, time.Now()).IsZero() {
		text = ms.recordingNoticeDueLocked(gen, time.Now())
	} // else an earlier generation's notice is still playing, uncut: speakText waits for its end before deciding
	ms.mu.Unlock()
	if text != "" {
		ms.speakText(ctx, text, gen)
	}
}

// recordingNoticePlayingLocked is when the notice of a generation before gen stops playing, zero when none is playing:
// started, not interrupted, and its audio not yet out (ms.mu held).
func (ms *ManagedStream) recordingNoticePlayingLocked(gen int, now time.Time) time.Time {
	n := &ms.notice
	if n.woven {
		return time.Time{} // inside a reply: that reply's own rules hold, nothing waits behind it
	}
	if n.said == 0 || n.settled || n.heard || gen <= n.gen || ms.playout.gen <= ms.playoutStoppedGen {
		return time.Time{}
	}
	seg := ms.noticeSegmentLocked()
	if seg == nil || len(seg.intervals) == 0 {
		return time.Time{}
	}
	if end := seg.intervals[len(seg.intervals)-1].end; end.After(now) {
		return end
	}
	return time.Time{}
}

// waitForRecordingNotice holds gen's speech until a notice said in an earlier generation, and still playing uncut, has
// played out: an opening made again after a sound cancelled it (remakeLostOpening) starts when the notice ends, not
// over it, and the notice is not taken for cut because a new generation began. It returns at once when there is none.
func (ms *ManagedStream) waitForRecordingNotice(ctx context.Context, gen int) {
	began := time.Now()
	waited := false
	for ctx.Err() == nil {
		ms.mu.Lock()
		end := ms.recordingNoticePlayingLocked(gen, time.Now())
		ms.mu.Unlock()
		if end.IsZero() {
			break
		}
		waited = true
		d := time.Until(end)
		if d > 20*time.Millisecond {
			d = 20 * time.Millisecond // read again: a barge-in cuts or shifts the timeline
		}
		select {
		case <-time.After(d):
		case <-ctx.Done():
		}
	}
	if waited {
		ms.logger.Info("Reply held until the recording notice has played out", "gen", gen,
			"held_ms", time.Since(began).Milliseconds(), "cancelled", ctx.Err() != nil)
	}
}

// openingRemakes is how many times a recorded call's opening is made again after a sound that was not the caller
// cancelled it.
const openingRemakes = 2

// openingLostToNothing reports whether the opening the model was asked for was never said and nothing took its place:
// the end of any utterance cancels the reply in flight (onVADEnd), before anyone knows whether it was the caller, a
// noise or the agent's own echo, and for those last two nobody asks for the opening again. It waits for whatever
// sound there is to be judged first.
func (ms *ManagedStream) openingLostToNothing() bool {
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline) && ms.ctx.Err() == nil; time.Sleep(20 * time.Millisecond) {
		ms.mu.Lock()
		busy := ms.vadSpeaking || ms.inflightUtterances > 0 || ms.pendingBargeIn
		ms.mu.Unlock()
		if !busy {
			break
		}
	}
	if ms.ctx.Err() != nil {
		return false
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.vadSpeaking || ms.inflightUtterances > 0 || ms.lastUtt != nil || ms.carry != nil ||
		ms.state == StateSpeaking || ms.state == StateProcessing {
		return false // they have a turn, or something is being said
	}
	if ms.playout.gen == ms.payloadGen {
		for i := range ms.playout.segs {
			if !ms.isNoticeSegmentLocked(ms.playout.gen, &ms.playout.segs[i]) {
				return false // words of the opening reached them
			}
		}
	}
	return true
}

// logRecordingNoticeAtClose leaves the notice's last word in the log when the call ends.
func (ms *ManagedStream) logRecordingNoticeAtClose() {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	n := &ms.notice
	switch {
	case !n.armed || n.heard:
	case n.said == 0 && strings.TrimSpace(ms.orch.conf().RecordingNotice) == "":
	case n.said == 0:
		ms.logger.Warn("Recording notice never said: the call ended before the agent spoke")
	default:
		ms.settleRecordingNoticeLocked(time.Now(), "call_ended")
	}
}

// holdBehindRecordingNotice holds a sentence of gen's reply while that reply's notice is still playing and there is
// sound on the line, and reports whether it held. The sentence cannot be heard before the notice ends, so sound during
// the notice says nothing yet about whether the caller will be speaking when its turn comes: speakText's check for a
// caller who started again used to discard the opening on a sound that ended long before the notice did (2026-12-18:
// 874 ms of noise, and the call's opening was never said). It returns when the sound stops, the notice ends, or ctx
// does (they really did interrupt).
func (ms *ManagedStream) holdBehindRecordingNotice(ctx context.Context, gen int) (held bool) {
	began := time.Now()
	for ctx.Err() == nil {
		ms.mu.Lock()
		playing := false
		if seg := ms.noticeSegmentLocked(); seg != nil && !ms.notice.woven && ms.notice.gen == gen && len(seg.intervals) > 0 {
			playing = seg.intervals[len(seg.intervals)-1].end.After(time.Now())
		}
		talking := ms.callerSpeakingLocked()
		ms.mu.Unlock()
		if !playing || !talking {
			break
		}
		held = true
		time.Sleep(20 * time.Millisecond)
	}
	if held {
		// The end of an utterance cancels the reply in flight a moment after the sound stops (onVADEnd): let it, so
		// this sentence is not begun and cut at its first frame.
		select {
		case <-ctx.Done():
		case <-time.After(40 * time.Millisecond):
		}
		ms.logger.Info("Reply held behind the recording notice while there was sound on the line",
			"gen", gen, "held_ms", time.Since(began).Milliseconds())
	}
	return held
}
