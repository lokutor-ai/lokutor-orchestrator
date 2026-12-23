package orchestrator

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

const (
	naturalNotice   = "Just so you know, this call is being recorded."
	naturalOpening  = "Hi, this is Nova from Acme. How can I help you today?"
	naturalOpeningN = "Hi, this is Nova from Acme. " + naturalNotice + " How can I help you today?"
)

func TestWeaveNotice(t *testing.T) {
	n := "Le aviso de que esta llamada se graba."
	for _, c := range []struct{ text, want, where string }{
		{"Hola, soy Marta de Clínica Sol. ¿En qué puedo ayudarle?", "Hola, soy Marta de Clínica Sol. " + n + " ¿En qué puedo ayudarle?", "after_first_sentence"},
		{"¡Hola! Soy Marta de Clínica Sol, ¿en qué puedo ayudarle?", "¡Hola! " + n + " Soy Marta de Clínica Sol, ¿en qué puedo ayudarle?", "after_first_sentence"},
		{"Hola, soy Marta, ¿en qué puedo ayudarle?", n + " Hola, soy Marta, ¿en qué puedo ayudarle?", "before_question"},
		{"¿Hablo con Juan? Le llamo de Clínica Sol.", n + " ¿Hablo con Juan? Le llamo de Clínica Sol.", "before_question"},
		{"Buenos días, le llamo por su pedido.", "Buenos días, le llamo por su pedido. " + n, "after_first_sentence"},
		{"Le atiende el Sr. López a las 4 p.m. de hoy. ¿Le va bien?", "Le atiende el Sr. López a las 4 p.m. de hoy. " + n + " ¿Le va bien?", "after_first_sentence"},
		{"Hola. " + n + " Dígame.", "Hola. " + n + " Dígame.", "already_there"},
		{"", n, "alone"},
	} {
		got, where := weaveNotice(c.text, n)
		if got != c.want || where != c.where {
			t.Errorf("weaveNotice(%q) = %q (%s), want %q (%s)", c.text, got, where, c.want, c.where)
		}
		if !strings.Contains(got, n) {
			t.Errorf("weaveNotice(%q) lost the notice: %q", c.text, got)
		}
		if back := withoutWovenNotice(got, n); c.where != "already_there" && back != strings.Join(strings.Fields(c.text), " ") {
			t.Errorf("withoutWovenNotice(%q) = %q, want %q", got, back, c.text)
		}
	}
}

func naturalCall(t *testing.T, log Logger, llm LLMProvider, tts TTSProvider, set func(*Config)) *ManagedStream {
	t.Helper()
	stream, _ := recordedCall(t, log, llm, tts, nil, func(c *Config) {
		c.RecordingNotice, c.RecordingNoticeNatural = naturalNotice, true
		if set != nil {
			set(c)
		}
	})
	return stream
}

func assistantLines(stream *ManagedStream) []string {
	var out []string
	for _, m := range stream.session.GetContextCopy() {
		if m.Role == "assistant" {
			out = append(out, m.Content)
		}
	}
	return out
}

// A configured first message carries the notice after its first sentence, in one synthesis: nothing is said before the
// greeting, and no text is the notice alone.
func TestNaturalNoticeInsideAFirstMessage(t *testing.T) {
	log := &recordingLogger{}
	tts := &saidTTS{audioMs: 300}
	stream := naturalCall(t, log, &chunkedLLM{}, tts, func(c *Config) { c.OpeningMessage = naturalOpening })
	stream.NotifyTransportReady()
	waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 1 })
	time.Sleep(100 * time.Millisecond)
	if said, want := tts.said(), []string{naturalOpeningN}; !reflect.DeepEqual(said, want) {
		t.Fatalf("said %q, want %q", said, want)
	}
	if lines := assistantLines(stream); len(lines) != 1 || lines[0] != naturalOpeningN {
		t.Fatalf("the model's context holds %q, want the opening as it was said", lines)
	}
	if !log.has("INFO Recording notice: said inside the agent's words", "after_first_sentence") {
		t.Fatalf("no evidence of where the notice was said:\n%s", log.dump())
	}
	time.Sleep(400 * time.Millisecond)
	stream.Close()
	if !log.has("INFO Recording notice heard in full", "") {
		t.Fatalf("a notice that played out was not recorded as heard:\n%s", log.dump())
	}
}

// Without a first message the model makes the opening, and the notice follows its first sentence. It is not said
// before the model is asked, and the reply recorded for the transcript and the context holds it.
func TestNaturalNoticeInsideAModelOpening(t *testing.T) {
	log := &recordingLogger{}
	tts := &saidTTS{audioMs: 200}
	llm := &chunkedLLM{script: [][]string{{"Hello, this is Nova from Acme. ", "What can I do for you today?"}}}
	stream := naturalCall(t, log, llm, tts, nil)
	stream.NotifyTransportReady()
	waitUntil(t, "the opening", 3*time.Second, func() bool { return len(assistantLines(stream)) == 1 })
	said := strings.Join(tts.said(), " ")
	want := "Hello, this is Nova from Acme. " + naturalNotice + " What can I do for you today?"
	if said != want {
		t.Fatalf("said %q, want %q\n%s", tts.said(), want, log.dump())
	}
	if lines := assistantLines(stream); lines[0] != want {
		t.Fatalf("recorded %q, want %q", lines, want)
	}
	if strings.Count(said, naturalNotice) != 1 {
		t.Fatalf("the notice was said %d times: %q", strings.Count(said, naturalNotice), said)
	}
}

// An agent that waits for whoever picked up: their words are the first turn and the reply to them carries the notice.
// A first sentence that is a question has it in front, so they do not answer over it.
func TestNaturalNoticeWhenTheySpeakFirst(t *testing.T) {
	for _, c := range []struct{ reply, want string }{
		{"Good morning, I am calling about your order. Do you have a minute?", "Good morning, I am calling about your order. " + naturalNotice + " Do you have a minute?"},
		{"Am I speaking with John?", naturalNotice + " Am I speaking with John?"},
	} {
		tts := &saidTTS{audioMs: 200}
		log := &recordingLogger{}
		stream := naturalCall(t, log, &chunkedLLM{script: [][]string{{c.reply}}}, tts, func(cfg *Config) {
			cfg.OpeningWait, cfg.OpeningMessage = 700*time.Millisecond, naturalOpening
		})
		stream.NotifyTransportReady()
		time.Sleep(200 * time.Millisecond)
		if said := tts.said(); len(said) != 0 {
			t.Fatalf("the agent spoke while it was waiting for them: %q", said)
		}
		callerSays(stream, "Hello?")
		time.Sleep(700 * time.Millisecond)
		if said := strings.Join(tts.said(), " "); said != c.want {
			t.Fatalf("said %q, want %q\n%s", tts.said(), c.want, log.dump())
		}
	}
}

// Cut before the notice's words were heard, the agent's next reply carries it again: once. Heard that second time, no
// later reply does. On a transport that flushes at a barge-in and on one that pauses (a phone).
func TestNaturalNoticeCutIsSaidAgainOnce(t *testing.T) {
	for _, pauses := range []bool{false, true} {
		name := "flushing transport"
		if pauses {
			name = "pausing transport"
		}
		t.Run(name, func(t *testing.T) {
			log := &recordingLogger{}
			tts := &saidTTS{audioMs: 1500}
			llm := &chunkedLLM{script: [][]string{{"I am calling about your order."}, {"It left the warehouse today."}}}
			stream := naturalCall(t, log, llm, tts, func(c *Config) { c.OpeningMessage = naturalOpening })
			stream.SetTransportPausesOnBargeIn(pauses)
			stream.NotifyTransportReady()
			waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 1 })

			time.Sleep(300 * time.Millisecond) // "Hi, this is Nova…": the notice's words have not played
			stream.takeFloor(StateIdle)
			stream.confirmBargeInIfPending()
			callerSays(stream, "Who is this?")
			want := []string{naturalOpeningN, "I am calling about your order. " + naturalNotice}
			if said := tts.said(); !reflect.DeepEqual(said, want) {
				t.Fatalf("after an opening cut before its notice, said %q, want %q\n%s", said, want, log.dump())
			}
			if !log.has("WARN Recording notice cut before the caller heard all of it", "") {
				t.Fatalf("the cut notice left no evidence:\n%s", log.dump())
			}

			time.Sleep(1700 * time.Millisecond) // the reply and its notice play out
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

// Cut after the notice's words had played, with the rest of the opening still to come, it was heard: nothing says it
// again.
func TestNaturalNoticeHeardInsideACutOpening(t *testing.T) {
	log := &recordingLogger{}
	tts := &saidTTS{audioMs: 3000}
	llm := &chunkedLLM{script: [][]string{{"I am calling about your order."}}}
	stream := naturalCall(t, log, llm, tts, func(c *Config) { c.OpeningMessage = naturalOpening })
	stream.NotifyTransportReady()
	waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 1 })
	time.Sleep(2700 * time.Millisecond) // 15 of its 21 words are the greeting and the notice: past them, before the end
	stream.takeFloor(StateIdle)
	stream.confirmBargeInIfPending()
	callerSays(stream, "Yes, hi.")
	if said, want := tts.said(), []string{naturalOpeningN, "I am calling about your order."}; !reflect.DeepEqual(said, want) {
		t.Fatalf("said %q, want %q\n%s", said, want, log.dump())
	}
	if !log.has("INFO Recording notice heard in full", "inside_replytrue") {
		t.Fatalf("no evidence that it was heard:\n%s", log.dump())
	}
}

// Cut both times, it is not started a third time, and the log says so.
func TestNaturalNoticeIsNeverRestartedTwice(t *testing.T) {
	log := &recordingLogger{}
	tts := &saidTTS{audioMs: 1500}
	llm := &chunkedLLM{script: [][]string{{"I am calling about your order."}, {"It left the warehouse today."}, {"Tomorrow morning."}}}
	stream := naturalCall(t, log, llm, tts, func(c *Config) { c.OpeningMessage = naturalOpening })
	stream.NotifyTransportReady()
	waitUntil(t, "the opening", 2*time.Second, func() bool { return len(tts.said()) == 1 })
	for _, words := range []string{"Who is this?", "Sorry, who?", "And when?"} {
		time.Sleep(200 * time.Millisecond)
		stream.takeFloor(StateIdle)
		stream.confirmBargeInIfPending()
		callerSays(stream, words)
	}
	said := tts.said()
	if n := strings.Count(strings.Join(said, " "), naturalNotice); n != recordingNoticeAttempts {
		t.Fatalf("the notice was started %d times, want %d: %q\n%s", n, recordingNoticeAttempts, said, log.dump())
	}
	if said[len(said)-1] != "Tomorrow morning." || said[len(said)-2] != "It left the warehouse today." {
		t.Fatalf("the replies after the second cut: %q", said)
	}
	if log.count("WARN Recording notice cut again before the caller heard all of it: not restarted a second time") != 1 {
		t.Fatalf("giving up on the notice left no evidence:\n%s", log.dump())
	}
}

// A call that ends before the agent said anything says so in the log, as before.
func TestNaturalNoticeNeverSaidIsLogged(t *testing.T) {
	log := &recordingLogger{}
	stream := naturalCall(t, log, &chunkedLLM{}, &saidTTS{audioMs: 100}, func(c *Config) {
		c.OpeningWait, c.OpeningMessage = 5*time.Second, naturalOpening
	})
	stream.NotifyTransportReady()
	time.Sleep(100 * time.Millisecond)
	stream.Close()
	if !log.has("WARN Recording notice never said: the call ended before the agent spoke", "") {
		t.Fatalf("no evidence:\n%s", log.dump())
	}
}

func TestSentences(t *testing.T) {
	got := Sentences("¡Hola! Soy Marta, de Clínica Sol. Le atiende el Sr. López a las 4 p.m. ¿Le va bien")
	want := []string{"¡Hola!", "Soy Marta, de Clínica Sol.", "Le atiende el Sr. López a las 4 p.m.", "¿Le va bien"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Sentences = %q, want %q", got, want)
	}
	done, rest := CompleteSentences("Hola. Soy Marta y")
	if !reflect.DeepEqual(done, []string{"Hola."}) || rest != "Soy Marta y" {
		t.Fatalf("CompleteSentences = %q, %q", done, rest)
	}
	if done, rest := CompleteSentences("Hola."); len(done) != 0 || rest != "Hola." {
		t.Fatalf("a text that may go on is not known to have ended: %q, %q", done, rest)
	}
}
