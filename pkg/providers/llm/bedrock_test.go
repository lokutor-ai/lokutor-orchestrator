package llm

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lokutor-ai/lokutor-orchestrator/pkg/orchestrator"
)

func bedrockFrame(header, payload string) []byte {
	h := append([]byte{byte(len(":message-type"))}, ":message-type"...)
	h = append(h, 7, 0, byte(len(header)))
	h = append(h, header...)
	b := make([]byte, 12)
	binary.BigEndian.PutUint32(b[0:], uint32(16+len(h)+len(payload)))
	binary.BigEndian.PutUint32(b[4:], uint32(len(h)))
	b = append(append(b, h...), payload...)
	return append(b, 0, 0, 0, 0)
}

func bedrockEvent(ev string) []byte {
	return bedrockFrame("event", `{"bytes":"`+base64.StdEncoding.EncodeToString([]byte(ev))+`"}`)
}

func bedrockServer(t *testing.T, status int, frames ...[]byte) (*BedrockLLM, *map[string]interface{}) {
	got := map[string]interface{}{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" || !strings.HasSuffix(r.URL.Path, "/invoke-with-response-stream") {
			t.Errorf("request to %s with %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &got)
		w.WriteHeader(status)
		for _, f := range frames {
			w.Write(f)
		}
	}))
	t.Cleanup(s.Close)
	l := NewBedrockLLM("k", "eu-west-1", "eu.anthropic.claude-haiku-4-5-20251001-v1:0")
	l.url = s.URL
	return l, &got
}

func TestBedrockStreamsTextToolCallsAndUsage(t *testing.T) {
	l, _ := bedrockServer(t, 200,
		bedrockEvent(`{"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":4000,"cache_creation_input_tokens":90}}}`),
		bedrockEvent(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`),
		bedrockEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Un "}}`),
		bedrockEvent(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"momento."}}`),
		bedrockEvent(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"book"}}`),
		bedrockEvent(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"day\":"}}`),
		bedrockEvent(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"jueves\"}"}}`),
		bedrockEvent(`{"type":"message_delta","usage":{"output_tokens":25}}`),
		bedrockEvent(`{"type":"message_stop"}`))
	var u orchestrator.TokenUsage
	var pieces []string
	var calls []orchestrator.ToolCallEventData
	out, err := l.StreamComplete(orchestrator.WithTokenUsage(context.Background(), &u),
		[]orchestrator.Message{{Role: "user", Content: "hola"}}, nil,
		func(s string) error { pieces = append(pieces, s); return nil },
		func(c orchestrator.ToolCallEventData) error { calls = append(calls, c); return nil })
	if err != nil || out != "Un momento." || len(pieces) != 2 {
		t.Fatalf("reply %q in %d pieces, error %v", out, len(pieces), err)
	}
	if len(calls) != 1 || calls[0].Name != "book" || calls[0].Arguments != `{"day":"jueves"}` || calls[0].CallID != "t1" {
		t.Fatalf("tool calls %+v", calls)
	}
	if p, c, _, ok := u.Snapshot(); !ok || p != 4100 || c != 25 {
		t.Fatalf("usage %d/%d, want the cached part of the prompt counted", p, c)
	}
	if c := u.Cache(); c.CachedTokens != 4000 || c.CacheWriteTokens != 90 || c.DiscountedTokens != 4000 {
		t.Fatalf("cache %+v", c)
	}
}

func TestBedrockFailuresAreErrors(t *testing.T) {
	msgs := []orchestrator.Message{{Role: "user", Content: "hola"}}
	for name, l := range map[string]*BedrockLLM{
		"refused": func() *BedrockLLM { l, _ := bedrockServer(t, 429, []byte(`{"message":"Too many tokens"}`)); return l }(),
		"exception": func() *BedrockLLM {
			l, _ := bedrockServer(t, 200, bedrockFrame("exception", `{"message":"throttled"}`))
			return l
		}(),
		"cut short": func() *BedrockLLM {
			l, _ := bedrockServer(t, 200, bedrockEvent(`{"type":"message_start"}`))
			return l
		}(),
	} {
		if _, err := l.Complete(context.Background(), msgs, nil); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestBedrockHistory(t *testing.T) {
	call := func(id string) []map[string]interface{} {
		return []map[string]interface{}{{"id": id, "type": "function", "function": map[string]interface{}{"name": "f", "arguments": `{"a":1}`}}}
	}
	system, turns := claudeMessages([]orchestrator.Message{
		{Role: "system", Content: "Prompt"},
		{Role: "assistant", Content: "Hola, soy Léa."},
		{Role: "user", Content: "Una cita"},
		{Role: "assistant", ToolCalls: call("a")},
		{Role: "tool", ToolCallID: "a", Content: "ok"},
		{Role: "assistant", Content: "Hecho."},
		{Role: "assistant", ToolCalls: call("b")}, // the caller talked over it: no result
		{Role: "user", Content: "Espera"},
		{Role: "tool", ToolCallID: "lost", Content: "a result nobody asked for"},
		{Role: "system", Content: "Later note"},
	})
	if len(system) != 2 {
		t.Fatalf("system %v", system)
	}
	var shape []string
	for i, m := range turns {
		if i > 0 && turns[i-1].Role == m.Role {
			t.Fatalf("two %s turns in a row", m.Role)
		}
		for _, b := range m.Content {
			shape = append(shape, m.Role[:1]+":"+b["type"].(string))
		}
	}
	want := "u:text a:text u:text a:tool_use u:tool_result a:text a:tool_use u:tool_result u:text"
	if got := strings.Join(shape, " "); got != want {
		t.Fatalf("history\n got %s\nwant %s", got, want)
	}
}

func TestBedrockRequestMarksTheCache(t *testing.T) {
	l, got := bedrockServer(t, 200, bedrockEvent(`{"type":"message_stop"}`))
	msgs := []orchestrator.Message{{Role: "system", Content: "P"}, {Role: "user", Content: "a"}, {Role: "assistant", Content: "b"}, {Role: "user", Content: "c"}}
	tools := []orchestrator.Tool{{Type: "function", Function: map[string]interface{}{"name": "f"}}}
	if _, err := l.Complete(context.Background(), msgs, tools); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(*got)
	if n := strings.Count(string(b), "cache_control"); n != 3 {
		t.Fatalf("%d cache marks, want 3: %s", n, b)
	}
	if (*got)["max_tokens"].(float64) != bedrockMaxTokens || !strings.Contains(string(b), `"input_schema":{`) {
		t.Fatalf("body %s", b)
	}
}
