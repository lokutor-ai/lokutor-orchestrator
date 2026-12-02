package orchestrator

import "testing"

func TestShortAsidesReachTheNextTurnOnlyWhenOn(t *testing.T) {
	off := &ManagedStream{orch: &Orchestrator{config: Config{}}, logger: &NoOpLogger{}}
	off.keepShortAside("sí")
	if got := off.withShortAsides("Vale, ¿y cuánto cuesta?"); got != "Vale, ¿y cuánto cuesta?" {
		t.Fatalf("off: %q", got)
	}
	on := &ManagedStream{orch: &Orchestrator{config: Config{KeepShortBargeIns: true}}, logger: &NoOpLogger{}}
	for _, w := range []string{"ajá", " ", "sí", "vale", "claro"} {
		on.keepShortAside(w)
	}
	got := on.withShortAsides("¿Y cuánto cuesta?")
	if got != "[While you were speaking they also said «sí», «vale», «claro».] ¿Y cuánto cuesta?" {
		t.Fatalf("on: %q", got)
	}
	on.lastResponseText = "Perfecto, le mando el correo ahora mismo."
	on.keepShortAside("correo")
	if again := on.withShortAsides("Gracias"); again != "Gracias" {
		t.Fatalf("asides used twice: %q", again)
	}
}
