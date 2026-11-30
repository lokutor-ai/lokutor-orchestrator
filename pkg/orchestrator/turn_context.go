package orchestrator

import "context"

type turnContextKey struct{}

// WithTurnContext carries what the caller said to start this turn (the final transcript the reply answers) on the turn's
// synthesis context, so a TTS provider whose voice model reads the other party's last words before speaking (a
// "context-trained" model) can pass them along. It is set only on a caller's turn: an opening, a silence check-in, a
// farewell or a host note has no caller words and carries none. Providers that do not use it ignore it.
func WithTurnContext(ctx context.Context, transcript string) context.Context {
	if transcript == "" {
		return ctx
	}
	return context.WithValue(ctx, turnContextKey{}, transcript)
}

// TurnContext returns the caller's words the turn answers (WithTurnContext), or "" when the turn has none.
func TurnContext(ctx context.Context) string {
	v, _ := ctx.Value(turnContextKey{}).(string)
	return v
}
