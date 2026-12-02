package orchestrator

import "testing"

func TestSpecMissOutcomeNamesEachMiss(t *testing.T) {
	cases := []struct {
		state            SpeculativeState
		started, timeout bool
		guessed, final   string
		want             string
	}{
		{SpecIdle, false, false, "", "quiero una cita", "not_started"},
		{SpecIdle, true, false, "", "quiero una cita", "cancelled"},
		{SpecRunning, true, false, "quiero una", "Quiero una cita para mañana.", "caller_went_on"},
		{SpecReady, true, false, "quiero una visita", "Quiero una cita.", "words_differ"},
		{SpecRunning, true, true, "Quiero una cita", "quiero una cita.", "too_late"},
		{SpecRunning, true, true, "", "quiero una cita", "too_late"},
		{SpecReady, true, false, "", "quiero una cita", "failed"},
		{SpecReady, true, false, "quiero una cita", "Quiero una cita.", "empty_reply"},
		{SpecRunning, true, true, "quiero", "quiero una cita", "caller_went_on"}, // a wrong guess is named, not "too late"
	}
	for _, c := range cases {
		if got := specMissOutcome(c.state, c.started, c.timeout, c.guessed, c.final); got != c.want {
			t.Errorf("state %v started %v timeout %v %q vs %q: %q, want %q", c.state, c.started, c.timeout, c.guessed, c.final, got, c.want)
		}
	}
}

func TestSpecOutcomeKeepsTheFirstMissButAHitOrDiscardWins(t *testing.T) {
	ms := &ManagedStream{}
	ms.noteSpecOutcome("words_differ", false)
	ms.noteSpecOutcome("off", false)
	if ms.specOutcome != "words_differ" {
		t.Fatalf("a later miss overwrote the first: %q", ms.specOutcome)
	}
	ms.noteSpecOutcome("not_speech", false)
	if ms.specOutcome != "not_speech" {
		t.Fatalf("a discard must be named: %q", ms.specOutcome)
	}
}

func TestPeekReportsTheGuessWithoutChangingIt(t *testing.T) {
	se := NewSpeculativeExecutor(0)
	se.mu.Lock()
	se.state, se.runTranscript, se.runID = SpecRunning, "hola", 3
	se.mu.Unlock()
	st, tr, runs := se.Peek()
	if st != SpecRunning || tr != "hola" || runs != 3 || se.State() != SpecRunning {
		t.Fatalf("Peek: %v %q %d", st, tr, runs)
	}
}
