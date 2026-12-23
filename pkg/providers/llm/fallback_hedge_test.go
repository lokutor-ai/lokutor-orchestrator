package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	orchestrator "github.com/lokutor-ai/lokutor-orchestrator/pkg/orchestrator"
)

type fakeStreamer struct {
	name       string
	firstAfter time.Duration
	chunks     []string
	err        error
	calls      atomic.Int32
	cancelled  atomic.Bool
}

func (f *fakeStreamer) Name() string { return f.name }
func (f *fakeStreamer) Complete(ctx context.Context, m []orchestrator.Message, t []orchestrator.Tool) (string, error) {
	return strings.Join(f.chunks, ""), f.err
}
func (f *fakeStreamer) StreamComplete(ctx context.Context, m []orchestrator.Message, t []orchestrator.Tool,
	onChunk func(string) error, onToolCall func(orchestrator.ToolCallEventData) error) (string, error) {
	f.calls.Add(1)
	select {
	case <-time.After(f.firstAfter):
	case <-ctx.Done():
		f.cancelled.Store(true)
		return "", ctx.Err()
	}
	if f.err != nil {
		return "", f.err
	}
	var out strings.Builder
	for _, c := range f.chunks {
		if err := onChunk(c); err != nil {
			f.cancelled.Store(true)
			return out.String(), err
		}
		out.WriteString(c)
	}
	return out.String(), nil
}

func collect(t *testing.T, c *ChainLLM) (string, string, time.Duration, error) {
	t.Helper()
	var mu sync.Mutex
	var got strings.Builder
	start := time.Now()
	text, err := c.StreamComplete(context.Background(), nil, nil, func(s string) error {
		mu.Lock()
		got.WriteString(s)
		mu.Unlock()
		return nil
	}, func(orchestrator.ToolCallEventData) error { return nil })
	return text, got.String(), time.Since(start), err
}

func TestChainHedge_FastPrimaryNeverHedges(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "200")
	a := &fakeStreamer{name: "a", firstAfter: 20 * time.Millisecond, chunks: []string{"Hola", " mundo"}}
	b := &fakeStreamer{name: "b", firstAfter: 10 * time.Millisecond, chunks: []string{"B"}}
	text, streamed, _, err := collect(t, NewChainLLM("t", a, b))
	if err != nil || text != "Hola mundo" || streamed != "Hola mundo" || b.calls.Load() != 0 {
		t.Fatalf("text=%q streamed=%q err=%v b.calls=%d", text, streamed, err, b.calls.Load())
	}
}

func TestChainHedge_SlowPrimaryIsBeatenBySecondary(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "200")
	a := &fakeStreamer{name: "a", firstAfter: 3 * time.Second, chunks: []string{"late"}}
	b := &fakeStreamer{name: "b", firstAfter: 100 * time.Millisecond, chunks: []string{"Rápido", "."}}
	text, streamed, took, err := collect(t, NewChainLLM("t", a, b))
	if err != nil || text != "Rápido." || streamed != "Rápido." {
		t.Fatalf("text=%q streamed=%q err=%v", text, streamed, err)
	}
	if took > time.Second {
		t.Fatalf("took %v; the hedge should answer at ~300ms", took)
	}
	time.Sleep(50 * time.Millisecond)
	if !a.cancelled.Load() {
		t.Fatalf("the losing attempt must be cancelled")
	}
}

func TestChainHedge_PrimaryErrorFailsOver(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "500")
	a := &fakeStreamer{name: "a", firstAfter: 0, err: errors.New("429 rate limited")}
	b := &fakeStreamer{name: "b", firstAfter: 10 * time.Millisecond, chunks: []string{"ok"}}
	text, _, took, err := collect(t, NewChainLLM("t", a, b))
	if err != nil || text != "ok" || took > 400*time.Millisecond {
		t.Fatalf("failover must not wait for the hedge timer: text=%q err=%v took=%v", text, err, took)
	}
}

func TestChainHedge_BothFail(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "50")
	a := &fakeStreamer{name: "a", firstAfter: 100 * time.Millisecond, err: errors.New("boom a")}
	b := &fakeStreamer{name: "b", firstAfter: 10 * time.Millisecond, err: errors.New("boom b")}
	if _, _, _, err := collect(t, NewChainLLM("t", a, b)); err == nil {
		t.Fatalf("expected an error")
	}
}

func TestChainHedge_DisabledIsSequential(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "0")
	a := &fakeStreamer{name: "a", firstAfter: 300 * time.Millisecond, chunks: []string{"a"}}
	b := &fakeStreamer{name: "b", firstAfter: 0, chunks: []string{"b"}}
	text, _, _, err := collect(t, NewChainLLM("t", a, b))
	if err != nil || text != "a" || b.calls.Load() != 0 {
		t.Fatalf("text=%q err=%v b.calls=%d", text, err, b.calls.Load())
	}
}

// When every provider fails, each one's error is reported by name, not only the last. On 2026-09-29
// the backup's instant 429 (Groq's 8,000 tokens/minute) was the only error logged for five silent
// turns, and the primary's failure -- the one that mattered -- was lost.
func TestHedgedChainReportsEveryProvidersFailure(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "50")
	primaryErr := errors.New("cerebras api error (status 400): bad tool message")
	backupErr := errors.New("groq api error (status 429): rate limit")
	primary := &fakeStreamer{name: "cerebras", firstAfter: 10 * time.Millisecond, err: primaryErr}
	backup := &fakeStreamer{name: "groq", err: backupErr}
	c := NewChainLLM("test", primary, backup)

	_, err := c.StreamComplete(context.Background(), nil, nil,
		func(string) error { return nil }, func(orchestrator.ToolCallEventData) error { return nil })
	if err == nil {
		t.Fatal("expected an error when every provider fails")
	}
	if !errors.Is(err, primaryErr) || !errors.Is(err, backupErr) {
		t.Fatalf("both providers' errors must be reachable, got %v", err)
	}
	for _, want := range []string{"cerebras:", "bad tool message", "groq:", "429"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err.Error(), want)
		}
	}
}

// Which provider answered is recorded on the turn's usage sink, for the turn log: since 2026-09-29 the
// second provider is a different model at a different price.
func TestChainRecordsWhichProviderAnswered(t *testing.T) {
	run := func(c *ChainLLM) string {
		u := &orchestrator.TokenUsage{}
		ctx := orchestrator.WithTokenUsage(context.Background(), u)
		if _, err := c.StreamComplete(ctx, nil, nil, func(string) error { return nil }, nil); err != nil {
			t.Fatal(err)
		}
		return u.AnsweredBy()
	}
	t.Setenv("LLM_HEDGE_MS", "200")
	if got := run(NewChainLLM("t", &fakeStreamer{name: "a", firstAfter: 10 * time.Millisecond, chunks: []string{"x"}},
		&fakeStreamer{name: "b", chunks: []string{"y"}})); got != "a" {
		t.Fatalf("fast primary: answered by %q", got)
	}
	if got := run(NewChainLLM("t", &fakeStreamer{name: "a", firstAfter: 3 * time.Second, chunks: []string{"x"}},
		&fakeStreamer{name: "b", firstAfter: 50 * time.Millisecond, chunks: []string{"y"}})); got != "b" {
		t.Fatalf("hedge win: answered by %q", got)
	}
	if got := run(NewChainLLM("t", &fakeStreamer{name: "a", err: errors.New("429")},
		&fakeStreamer{name: "b", chunks: []string{"y"}})); got != "b" {
		t.Fatalf("failover: answered by %q", got)
	}
	t.Setenv("LLM_HEDGE_MS", "0")
	if got := run(NewChainLLM("t", &fakeStreamer{name: "a", err: errors.New("429")},
		&fakeStreamer{name: "b", chunks: []string{"y"}})); got != "b" {
		t.Fatalf("sequential failover: answered by %q", got)
	}
}

// The talker's chain since 2026-12-23: the same model on two hosts, then another model as the last resort.

func TestChainLastResort_HedgeGoesToTheSecondHostNotTheOtherModel(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "100")
	a := &fakeStreamer{name: "talker", firstAfter: 3 * time.Second, chunks: []string{"late"}}
	b := &fakeStreamer{name: "talker", firstAfter: 50 * time.Millisecond, chunks: []string{"Segundo", " host."}}
	c := &fakeStreamer{name: "other", firstAfter: 10 * time.Millisecond, chunks: []string{"otro modelo"}}
	u := &orchestrator.TokenUsage{}
	text, err := NewChainLLM("t", a, b, c).WithLastResort(2, time.Second).StreamComplete(
		orchestrator.WithTokenUsage(context.Background(), u), nil, nil, func(string) error { return nil }, func(orchestrator.ToolCallEventData) error { return nil })
	if err != nil || text != "Segundo host." || c.calls.Load() != 0 {
		t.Fatalf("text=%q err=%v other.calls=%d", text, err, c.calls.Load())
	}
	if at, ms := u.FirstOutput(); at != 1 || ms < 140 || ms > 600 {
		t.Fatalf("first output noted as attempt %d after %d ms, want attempt 1 after ~150 ms", at, ms)
	}
}

func TestChainLastResort_WritesOnlyWhenBothHostsAreVeryLate(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "50")
	a := &fakeStreamer{name: "talker", firstAfter: 3 * time.Second, chunks: []string{"late"}}
	b := &fakeStreamer{name: "talker", firstAfter: 3 * time.Second, chunks: []string{"late too"}}
	c := &fakeStreamer{name: "other", firstAfter: 20 * time.Millisecond, chunks: []string{"otro modelo"}}
	chain := NewChainLLM("t", a, b, c).WithLastResort(2, 300*time.Millisecond)
	text, _, took, err := collect(t, chain)
	if err != nil || text != "otro modelo" {
		t.Fatalf("text=%q err=%v", text, err)
	}
	if took < 300*time.Millisecond || took > 900*time.Millisecond {
		t.Fatalf("the last resort answered after %v, want just past 300 ms", took)
	}
	if b.calls.Load() != 1 {
		t.Fatalf("the second host was started %d times, want 1", b.calls.Load())
	}
}

func TestChainLastResort_FailuresReachItAtOnce(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "500")
	a := &fakeStreamer{name: "talker", firstAfter: 10 * time.Millisecond, err: errors.New("402")}
	b := &fakeStreamer{name: "talker", firstAfter: 10 * time.Millisecond, err: errors.New("402")}
	c := &fakeStreamer{name: "other", firstAfter: 20 * time.Millisecond, chunks: []string{"otro modelo"}}
	text, _, took, err := collect(t, NewChainLLM("t", a, b, c).WithLastResort(2, 5*time.Second))
	if err != nil || text != "otro modelo" || took > 400*time.Millisecond {
		t.Fatalf("text=%q err=%v took=%v: two refusals must reach the last resort without waiting for any timer", text, err, took)
	}
}

func TestChainLastResort_ASlowSecondHostStillLosesToTheFirst(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "50")
	a := &fakeStreamer{name: "talker", firstAfter: 150 * time.Millisecond, chunks: []string{"primero"}}
	b := &fakeStreamer{name: "talker", firstAfter: 3 * time.Second, chunks: []string{"segundo"}}
	c := &fakeStreamer{name: "other", firstAfter: 10 * time.Millisecond, chunks: []string{"otro"}}
	u := &orchestrator.TokenUsage{}
	text, err := NewChainLLM("t", a, b, c).WithLastResort(2, time.Second).StreamComplete(
		orchestrator.WithTokenUsage(context.Background(), u), nil, nil, func(string) error { return nil }, func(orchestrator.ToolCallEventData) error { return nil })
	if at, _ := u.FirstOutput(); err != nil || text != "primero" || at != 0 || c.calls.Load() != 0 {
		t.Fatalf("text=%q err=%v attempt=%d other.calls=%d", text, err, at, c.calls.Load())
	}
}

func TestChainLastResort_OfTwoProvidersTheHedgeNeverStartsTheOtherModel(t *testing.T) {
	t.Setenv("LLM_HEDGE_MS", "50")
	a := &fakeStreamer{name: "talker", firstAfter: 250 * time.Millisecond, chunks: []string{"primero"}}
	c := &fakeStreamer{name: "other", firstAfter: 10 * time.Millisecond, chunks: []string{"otro"}}
	text, _, _, err := collect(t, NewChainLLM("t", a, c).WithLastResort(1, 2*time.Second))
	if err != nil || text != "primero" || c.calls.Load() != 0 {
		t.Fatalf("text=%q err=%v other.calls=%d", text, err, c.calls.Load())
	}
}
