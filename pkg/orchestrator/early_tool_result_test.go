package orchestrator

import (
	"context"
	"testing"
	"time"
)

// A client that answers a tool before its waiter registers (the phone's transfer_call answers at once) must not
// lose the result to a 10-second timeout (2026-12-19: a transfer that never dialled).
func TestToolResultSubmittedBeforeTheWaiterIsKept(t *testing.T) {
	ms := &ManagedStream{ctx: context.Background(), clientToolResults: map[string]chan string{}, orch: &Orchestrator{}}
	ms.SubmitToolResult("call_1", `{"status":"transferring"}`)
	start := time.Now()
	got := ms.runToolCall(context.Background(), ToolCallEventData{CallID: "call_1", Name: "transfer_call"})
	if got != `{"status":"transferring"}` || time.Since(start) > time.Second {
		t.Fatalf("got %q after %v", got, time.Since(start))
	}
	if len(ms.earlyToolResults) != 0 {
		t.Fatalf("early result kept after use")
	}
}
