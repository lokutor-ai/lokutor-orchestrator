package orchestrator

import (
	"strings"
	"time"
)

// The recording notice said inside the agent's own first words (Config.RecordingNoticeNatural).
//
// As a sentence of its own before everything else, the notice was the first thing anybody heard of a call: a canned
// line, synthesised alone, then a gap, then the greeting. Here it is part of the text of whatever the agent says first
// (its configured first message, the opening the model makes, its reply to whoever picked up, a filler), in the same
// synthesis as the words around it:
//
//   - after that text's first sentence: "Hola, soy Marta de Clínica Sol. Le aviso de que esta llamada se graba. ¿En
//     qué puedo ayudarle?";
//   - before it when the first sentence is a question: the other person answers a question, and would answer over a
//     notice that came after it.
//
// Nothing else changes (recording_notice.go): the platform writes it, never the model; it is due until it has been
// started, and a start cut before its last word was heard is followed by one more, inside the agent's next reply;
// every outcome is logged. Heard is read from the playout timeline as before, now within a segment that holds the
// agent's words too: the words up to the notice's last have played, and one more. The reply sent to transcripts
// carries the notice where it was said, and so does the model's context for a streamed reply and a first message.

// weaveNotice is text with notice inside it, and where it went: "after_first_sentence", "before_question",
// "already_there" when text holds it.
func weaveNotice(text, notice string) (woven, where string) {
	text, notice = strings.TrimSpace(text), strings.TrimSpace(notice)
	switch {
	case notice == "":
		return text, ""
	case text == "":
		return notice, "alone"
	case strings.Contains(text, notice):
		return text, "already_there"
	}
	first, rest := text, ""
	if end := nextFlushPoint(text, true, false, 0, 1); end > 0 && end < len(text) {
		first, rest = strings.TrimSpace(text[:end]), strings.TrimSpace(text[end:])
	}
	if strings.HasSuffix(strings.TrimRight(first, " \"'»)”"), "?") {
		return notice + " " + text, "before_question"
	}
	return strings.TrimSpace(first + " " + notice + " " + rest), "after_first_sentence"
}

// withoutWovenNotice is text without the notice inside it.
func withoutWovenNotice(text, notice string) string {
	i := strings.Index(text, notice)
	if notice == "" || i < 0 {
		return text
	}
	return strings.Join(strings.Fields(text[:i]+" "+text[i+len(notice):]), " ")
}

// wovenNoticeHeard reports whether the notice inside seg had been heard to its last word by at: on the proportional
// estimate spoken truth uses, the words up to the notice's last had played, and at least one after it. A notice that
// ends its segment is heard when the segment is (the caller checks that).
func wovenNoticeHeard(seg *spokenSegment, notice string, at time.Time) bool {
	i := strings.Index(seg.text, notice)
	if notice == "" || i < 0 {
		return false
	}
	through := len(strings.Fields(seg.text[:i+len(notice)]))
	return through < len(strings.Fields(seg.text)) && seg.heardWords(at) > through
}

// weaveRecordingNotice is text as speakText says it: with the notice inside when it is due for gen, or was begun for
// gen by the reply's record (replyWithNoticeLocked) and no segment holds it yet.
func (ms *ManagedStream) weaveRecordingNotice(gen int, text string) string {
	if !ms.orch.conf().RecordingNoticeNatural {
		return text
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	n := &ms.notice
	notice := ""
	if n.woven && !n.placed && n.pending && n.gen == gen {
		notice = n.text
	} else if notice = ms.recordingNoticeDueLocked(gen, time.Now()); notice == "" {
		return text
	}
	woven, where := weaveNotice(text, notice)
	n.woven, n.placed = true, true
	ms.logger.Info("Recording notice: said inside the agent's words", "gen", gen, "start", n.said, "where", where,
		"text", ContentForLog(woven))
	return woven
}

// replyWithNoticeLocked is a reply's text as it is said, for the transcript and the model's context: with the notice
// where speakText puts it, when gen's reply carries it or is about to (a reply recorded before it is spoken begins the
// notice here, and speakText places it). ms.mu held.
func (ms *ManagedStream) replyWithNoticeLocked(gen int, text string) string {
	if ms.orch == nil || !ms.orch.conf().RecordingNoticeNatural || strings.TrimSpace(text) == "" {
		return text
	}
	n := &ms.notice
	if n.woven && n.said > 0 && n.gen == gen {
		woven, _ := weaveNotice(text, n.text)
		return woven
	}
	notice := ms.recordingNoticeDueLocked(gen, time.Now())
	if notice == "" {
		return text
	}
	n.woven, n.placed = true, false
	woven, _ := weaveNotice(text, notice)
	return woven
}

// WeaveNotice is weaveNotice for a host that writes a reply's text itself.
func WeaveNotice(text, notice string) string {
	woven, _ := weaveNotice(text, notice)
	return woven
}

// Sentences is text cut at its sentence ends, as the stream cuts a reply (an abbreviation's or a number's full stop is
// not an end), without joining short ones.
func Sentences(text string) []string {
	done, rest := CompleteSentences(text)
	if rest != "" {
		done = append(done, rest)
	}
	return done
}

// CompleteSentences is the sentences of buf that are known to have ended, and what follows them: a text still being
// written may end in a sentence that goes on.
func CompleteSentences(buf string) (done []string, rest string) {
	rest = strings.TrimSpace(buf)
	for rest != "" {
		end := nextFlushPoint(rest, false, false, 0, 1)
		if end <= 0 || end >= len(rest) {
			break
		}
		if s := strings.TrimSpace(rest[:end]); s != "" {
			done = append(done, s)
		}
		rest = strings.TrimSpace(rest[end:])
	}
	return done, rest
}
