package orchestrator

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A caller who asked for time is not checked on at the ordinary silence; the check-in that comes in the end knows why they
// are silent and does not end the wait; the agent's next answer does.
func TestGiveTimeHoldsTheCheckInUntilTheAgentAnswers(t *testing.T) {
	ms := &ManagedStream{logger: &NoOpLogger{}, session: NewConversationSession("t")}
	ms.payloadGen = 5
	short := 8 * time.Second
	wait := func() time.Duration { ms.mu.Lock(); defer ms.mu.Unlock(); return ms.silenceWaitLocked(short) }
	if wait() != short {
		t.Fatal("changed without being asked")
	}
	if ms.GiveTime(time.Minute) {
		t.Fatal("already waiting")
	}
	if wait() != time.Minute {
		t.Fatalf("wait %v", wait())
	}
	ms.endGivenTimeOnSpeech(6) // the words said with it, after the tool
	ms.session.AddMessage("user", "un segundo, que lo busco")
	ms.session.AddMessage("assistant", "Claro, sin prisa.")
	ms.payloadGen, ms.checkInGen, ms.checkInsUnanswered = 7, 7, 1
	msgs := ms.llmMessagesBare(silenceTimeoutTrigger)
	if n := msgs[len(msgs)-1].Content; !strings.Contains(n, "asked you for a moment") || !strings.Contains(n, "60 seconds") {
		t.Fatalf("note %q", n)
	}
	ms.endGivenTimeOnSpeech(7) // the check-in itself
	if wait() != time.Minute {
		t.Fatal("the check-in ended the wait")
	}
	ms.givenTimeTurns++ // the caller's next turn
	if !ms.GiveTime(time.Minute) {
		t.Fatal("not already waiting") // still busy: silent
	}
	ms.givenTimeTurns++
	ms.endGivenTimeOnSpeech(8) // "¿dónde lo habré puesto?", answered: they go on looking
	if wait() != time.Minute {
		t.Fatal("one answer ended the wait")
	}
	ms.givenTimeTurns++
	ms.endGivenTimeOnSpeech(9) // the conversation goes on
	if wait() != short {
		t.Fatal("still waiting after the conversation went on")
	}
	ms.GiveTime(time.Minute)
	ms.orch = &Orchestrator{silentTools: map[string]bool{"give_time": true}}
	ms.recordToolExchange("", []toolExchange{{TC: ToolCallEventData{Name: "give_time"}}})
	if wait() != time.Minute {
		t.Fatal("ended by the tool that gave it")
	}
	ms.recordToolExchange("", []toolExchange{{TC: ToolCallEventData{Name: "identify_customer"}}})
	if wait() != short {
		t.Fatal("still waiting after they gave the number")
	}
	ms.GiveTime(3 * time.Second) // never shorter than the agent's own
	if wait() != short {
		t.Fatal("shorter than the agent's silence")
	}
}

// Said with words ("Claro, sin prisa."), the words are the turn: the model is not asked again.
func TestGiveTimeToolEndsTheTurn(t *testing.T) {
	a := &stepLLM{name: "a", call: "give_time"}
	tts := &recordingTTS{}
	ms, orch := listenStream(t, &MockSTTProvider{}, a, tts)
	orch.SetSilentTools("other")
	orch.AddSilentTools("give_time")
	if !orch.isSilentTool("other") || !orch.isSilentTool("give_time") {
		t.Fatal("silent tools replaced, not added")
	}
	ms.session.SetTools([]Tool{toolNamed("give_time")})
	orch.RegisterTool("give_time", func(string) (string, error) { ms.GiveTime(time.Minute); return `{"ok":true}`, nil })
	ms.session.AddMessage("user", "vale")
	ms.mu.Lock()
	ms.payloadGen++
	gen := ms.payloadGen
	ms.mu.Unlock()
	ms.runStreamingLLM(context.Background(), a, gen, "vale")
	time.Sleep(200 * time.Millisecond)
	a.mu.Lock()
	defer a.mu.Unlock()
	if tts.all() != "" || a.asked != 1 {
		t.Fatalf("spoke %q, asked %d", tts.all(), a.asked)
	}
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.givenTime != time.Minute {
		t.Fatal("no time given")
	}
}
