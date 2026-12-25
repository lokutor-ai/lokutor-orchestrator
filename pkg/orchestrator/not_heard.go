package orchestrator

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Not hearing the caller (2026-12-22).
//
// Two things made an agent recover from words it did not get with one sentence, the same one every time:
//
//   - When the recogniser returned nothing for real speech (an empty transcript for a second or more, or its English
//     filler on a call in another language) the platform spoke a fixed line of its own, one per language
//     (notHeardPrompt): the same words at every failure of a call, whatever had just been asked.
//   - When the transcript arrived broken and the model chose to ask, the first speaking rules carried that very
//     sentence as their example of asking like a person, in every call's prompt, and the model said it back.
//
// Now the model writes the line both times. For the first it is asked with a note of what happened (notHeardTrigger):
// that the caller spoke and nothing of it arrived, how many times it has already had to ask in this call and with
// which words, and, the third time in a row, to stop asking for a repeat and change tactic. For the second the
// speaking rules of every language end with unclearSpeechRule and no longer show a sentence to copy. Nothing here
// names a language or holds words to say.

// notHeardTrigger is the pseudo-transcript processUtterance hands runLLMAndTTS when the caller spoke and the recogniser
// gave no words for it. Like silenceTimeoutTrigger it is never a caller's words and never reaches the history.
const notHeardTrigger = "[CALLER_NOT_HEARD]"

// notHeardSaidKept is how many of its own earlier requests the model is shown, and notHeardSaidMax how much of each.
const (
	notHeardSaidKept = 3
	notHeardSaidMax  = 160
)

// unclearSpeechRule closes every "# How you speak" (renderSystemPrompt): what to do with a caller's turn that arrives
// broken. It describes the behaviour and quotes no sentence: a quoted one is the one the model says.
const unclearSpeechRule = `- When their words reach you broken (nonsense, cut off, another language), don't apologise and don't say you didn't hear or understand: carry on from the piece you did get, saying it back as a short question or asking only for what is missing. Never ask in words you already used in this call. If your last reply was already a second try at the same thing, stop asking for it: ask something they can answer with yes, no or one word, or offer another way (slower, spelled out, digit by digit).`

// notHeardInstruction is the note of a turn the recogniser gave no words for. heard is how long the caller spoke; said
// holds what the agent said the earlier times in this call, oldest first; inRow counts the times before this one with
// no turn of the caller's understood in between.
func notHeardInstruction(heard time.Duration, said []string, inRow int) string {
	secs := int(heard.Round(time.Second) / time.Second)
	if secs < 1 {
		secs = 1
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Note from the system, not words the caller said: the caller has just spoken for about %d second", secs)
	if secs != 1 {
		b.WriteString("s")
	}
	b.WriteString(" and the line carried none of it to you: you have no words of theirs for this turn. Do not answer as if " +
		"they had said something, and do not repeat or add to your last reply.")
	if len(said) == 0 {
		b.WriteString(" Do not apologise and do not say that you did not hear, catch or understand: a person on a bad " +
			"line just asks again. In one short sentence, ask again for what your last reply was asking for, in other " +
			"words than that reply used; if it asked for nothing, ask them in a few words what they were saying.]")
		return b.String()
	}
	times := "once"
	if n := len(said); n == 2 {
		times = "twice"
	} else if n > 2 {
		times = fmt.Sprintf("%d times", n)
	}
	fmt.Fprintf(&b, " This has happened %s before in this call", times)
	if inRow >= 2 {
		b.WriteString(", the last two in a row")
	}
	b.WriteString(", and you said:")
	shown := said
	if len(shown) > notHeardSaidKept {
		shown = shown[len(shown)-notHeardSaidKept:]
	}
	for _, s := range shown {
		fmt.Fprintf(&b, " %q", s)
	}
	b.WriteString(". Do not use those words, or a sentence built like those, again.")
	if inRow >= 2 {
		b.WriteString(" Asking them to repeat a third time will not work, so change tactic: in one short sentence, ask one " +
			"thing they can answer with yes, no or a single word, or offer another way of getting it across (slower, " +
			"spelled out, one digit at a time, or whatever else your brief allows).]")
	} else {
		b.WriteString(" In one short sentence, built differently: you may say in a few words that the line is bad, if you " +
			"have not said so yet, and ask again for what you were waiting to hear, by its name.]")
	}
	return b.String()
}

// notHeardNote is the note for the request being made now (ms.mu not held).
func (ms *ManagedStream) notHeardNote() string {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	return notHeardInstruction(ms.notHeardFor, ms.notHeardSaid, ms.notHeardInRow)
}

// askToSayAgain has the model ask the caller to say again what the recogniser gave no words for (heard: how long they
// spoke). why names the case in the logs. If the model gives nothing, the caller is not left in silence: the fixed line
// of the call's language is said, as it was every time until 2026-12-22, and logged.
func (ms *ManagedStream) askToSayAgain(ctx context.Context, heard time.Duration, why string) {
	ms.mu.Lock()
	ms.notHeardFor = heard
	asked, inRow := len(ms.notHeardSaid), ms.notHeardInRow
	ms.mu.Unlock()
	ms.logger.Info("Caller not heard: the agent asks in its own words",
		"why", why, "asked_before", asked, "in_a_row_before", inRow, "audio_duration_ms", heard.Milliseconds())

	ms.runLLMAndTTS(ctx, notHeardTrigger)

	ms.mu.Lock()
	gen := ms.payloadGen
	said := ms.withoutNoticeLocked(gen, ms.synthesizedTextLocked(gen)) // its own words, not a recording notice before them
	superseded := ms.responseTrigger != responseTriggerFor(notHeardTrigger) || ms.callerSpeakingLocked()
	if said != "" {
		if r := []rune(said); len(r) > notHeardSaidMax {
			said = strings.TrimSpace(string(r[:notHeardSaidMax]))
		}
		ms.notHeardSaid = append(ms.notHeardSaid, said)
		ms.notHeardInRow++
	}
	ms.mu.Unlock()
	if said != "" || superseded || ctx.Err() != nil {
		return
	}
	ms.logger.Warn("Caller not heard: the model gave no line, saying the fixed one", "why", why, "gen", gen)
	ms.speakResponse(ctx, notHeardPrompt(ms.session.GetCurrentLanguage()), gen)
}

// NotHeardNote is what the model is told when the caller spoke for heard and no words of it arrived, having already
// said each of said at earlier such times, inRow of them in a row (for hosts that play a call in text).
func NotHeardNote(heard time.Duration, said []string, inRow int) string {
	return notHeardInstruction(heard, said, inRow)
}
