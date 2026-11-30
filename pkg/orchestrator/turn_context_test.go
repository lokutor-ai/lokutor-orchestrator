package orchestrator

import (
	"context"
	"testing"
)

func TestTurnContextCarriesTheCallersWordsAndNothingElse(t *testing.T) {
	ctx := context.Background()
	if got := TurnContext(ctx); got != "" {
		t.Fatalf("a context without a turn has %q", got)
	}
	if got := TurnContext(WithTurnContext(ctx, "")); got != "" {
		t.Fatalf("an empty transcript set %q", got)
	}
	c := WithTurnContext(ctx, "¿Me puede cambiar la cita al jueves?")
	sub, cancel := context.WithCancel(WithTurnOpener(c))
	defer cancel()
	if got := TurnContext(sub); got != "¿Me puede cambiar la cita al jueves?" {
		t.Fatalf("a synthesis context derived from the turn lost it: %q", got)
	}
}
