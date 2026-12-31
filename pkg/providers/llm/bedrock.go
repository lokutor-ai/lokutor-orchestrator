package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/lokutor-ai/lokutor-orchestrator/pkg/orchestrator"
)

// BedrockLLM runs a Claude model on Amazon Bedrock directly, for calls whose text must stay in the EU: the request goes
// to one regional endpoint (bedrock-runtime.<region>.amazonaws.com) and an "eu." inference profile keeps the model in
// EU regions. OpenRouter's own router is outside the EU without its Business plan, whatever host the model runs on.
//
// It signs with a Bedrock API key (a bearer token). The body is Anthropic's Messages format; the reply is Amazon's
// binary event stream carrying Anthropic's events.
type BedrockLLM struct {
	apiKey, url, model string
	maxTokens          int
}

// bedrockMaxTokens caps a reply when nobody else does: Anthropic's API requires a cap.
const bedrockMaxTokens = 2048

// NewBedrockLLM is model (an inference profile id, "eu.anthropic.claude-haiku-4-5-20251001-v1:0") at region's endpoint.
func NewBedrockLLM(apiKey, region, model string) *BedrockLLM {
	return &BedrockLLM{apiKey: apiKey, model: model, maxTokens: bedrockMaxTokens,
		url: "https://bedrock-runtime." + region + ".amazonaws.com"}
}

// SetDefaultMaxTokens caps every reply whose caller set no cap of its own.
func (l *BedrockLLM) SetDefaultMaxTokens(n int) {
	if n > 0 {
		l.maxTokens = n
	}
}

func (l *BedrockLLM) Name() string { return "bedrock-llm" }

// meterModel is the name the session's meter knows the model by: Claude's tokenizer ratio and cache discount go by the
// "anthropic/" prefix.
func (l *BedrockLLM) meterModel() string { return "anthropic/bedrock:" + l.model }

type block = map[string]interface{}

var cacheMark = block{"type": "ephemeral"}

type claudeTurn struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

// claudeMessages turns an OpenAI-format history into Anthropic's: system messages apart, tool calls and their results
// as blocks, turns alternating and beginning with the user. The API refuses a history where a tool call has no result
// right after it, or a result no call before it (a tool round the caller talked over leaves both), so a missing result
// is sent as such and a result without its call is dropped.
func claudeMessages(messages []orchestrator.Message) (system []block, turns []claudeTurn) {
	open := map[string]bool{} // tool calls of the last assistant turn still without a result
	var order []string
	add := func(role string, b block) {
		if n := len(turns); n > 0 && turns[n-1].Role == role {
			turns[n-1].Content = append(turns[n-1].Content, b)
			return
		}
		turns = append(turns, claudeTurn{Role: role, Content: []block{b}})
	}
	closeCalls := func() {
		for _, id := range order {
			if open[id] {
				add("user", block{"type": "tool_result", "tool_use_id": id, "content": "No result.", "is_error": true})
			}
		}
		open, order = map[string]bool{}, nil
	}
	for _, m := range messages {
		text := strings.TrimSpace(m.Content)
		switch m.Role {
		case "system", "developer":
			if text != "" {
				system = append(system, block{"type": "text", "text": text})
			}
		case "tool":
			if !open[m.ToolCallID] {
				continue
			}
			delete(open, m.ToolCallID)
			if text == "" {
				text = "Done."
			}
			add("user", block{"type": "tool_result", "tool_use_id": m.ToolCallID, "content": text})
		case "assistant":
			closeCalls()
			if len(turns) == 0 && (text != "" || m.ToolCalls != nil) {
				add("user", block{"type": "text", "text": "(The call begins.)"})
			}
			if text != "" {
				add("assistant", block{"type": "text", "text": text})
			}
			for _, tc := range toolCallsOf(m) {
				var input map[string]interface{}
				args := string(tc.Function.Arguments)
				var s string
				if json.Unmarshal(tc.Function.Arguments, &s) == nil {
					args = s
				}
				if json.Unmarshal([]byte(args), &input) != nil || input == nil {
					input = map[string]interface{}{}
				}
				add("assistant", block{"type": "tool_use", "id": tc.ID, "name": tc.Function.Name, "input": input})
				open[tc.ID] = true
				order = append(order, tc.ID)
			}
		default:
			closeCalls()
			if text != "" {
				add("user", block{"type": "text", "text": text})
			}
		}
	}
	closeCalls()
	return system, turns
}

func toolCallsOf(m orchestrator.Message) []openAIToolCall {
	if m.ToolCalls == nil {
		return nil
	}
	b, err := json.Marshal(m.ToolCalls)
	if err != nil {
		return nil
	}
	var calls []openAIToolCall
	if json.Unmarshal(b, &calls) != nil {
		return nil
	}
	return calls
}

func claudeTools(tools []orchestrator.Tool) []block {
	var out []block
	for _, t := range tools {
		b, err := json.Marshal(t.Function)
		if err != nil {
			continue
		}
		var fn struct {
			Name        string                 `json:"name"`
			Description string                 `json:"description"`
			Parameters  map[string]interface{} `json:"parameters"`
		}
		if json.Unmarshal(b, &fn) != nil || fn.Name == "" {
			continue
		}
		if fn.Parameters == nil {
			fn.Parameters = map[string]interface{}{"type": "object", "properties": map[string]interface{}{}}
		}
		tool := block{"name": fn.Name, "input_schema": fn.Parameters}
		if fn.Description != "" {
			tool["description"] = fn.Description
		}
		out = append(out, tool)
	}
	return out
}

// request is the body of one request. Cache marks as withPromptCache places them: the agent's prompt, the history before
// the caller's latest turn, and the request's end; none on a request sent once.
func (l *BedrockLLM) request(ctx context.Context, messages []orchestrator.Message, tools []orchestrator.Tool) block {
	system, turns := claudeMessages(messages)
	if !orchestrator.SentOnce(ctx) {
		if len(system) > 0 {
			system[0]["cache_control"] = cacheMark
		}
		mark := func(i int) {
			if i >= 0 && i < len(turns) {
				c := turns[i].Content
				c[len(c)-1]["cache_control"] = cacheMark
			}
		}
		mark(len(turns) - 1)
		mark(len(turns) - 2)
	}
	n := orchestrator.MaxTokensFrom(ctx)
	if n <= 0 {
		n = l.maxTokens
	}
	p := block{"anthropic_version": "bedrock-2023-05-31", "max_tokens": n, "messages": turns}
	if len(system) > 0 {
		p["system"] = system
	}
	if t, ok := orchestrator.TemperatureFrom(ctx); ok {
		if t > 1 { // Anthropic's scale ends at 1
			t = 1
		}
		p["temperature"] = t
	}
	if ts := claudeTools(tools); len(ts) > 0 {
		p["tools"] = ts
	}
	return p
}

// Complete is the whole reply. It is streamed underneath, so a request cancelled on the way is metered like any other.
func (l *BedrockLLM) Complete(ctx context.Context, messages []orchestrator.Message, tools []orchestrator.Tool) (string, error) {
	c := orchestrator.ToolCallCaptureFrom(ctx)
	return l.StreamComplete(ctx, messages, tools, nil, func(tc orchestrator.ToolCallEventData) error {
		if c != nil {
			c.Add(tc)
		}
		return nil
	})
}

// claudeUsage is Anthropic's count: input_tokens leaves out what the cache read or wrote.
type claudeUsage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
}

func (l *BedrockLLM) StreamComplete(ctx context.Context, messages []orchestrator.Message, tools []orchestrator.Tool,
	onChunk func(string) error, onToolCall func(orchestrator.ToolCallEventData) error) (string, error) {
	body, err := json.Marshal(l.request(ctx, messages, tools))
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, "POST",
		l.url+"/model/"+url.PathEscape(l.model)+"/invoke-with-response-stream", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/vnd.amazon.eventstream")
	req.Header.Set("Authorization", "Bearer "+l.apiKey)
	sent := startRequest(ctx, l.meterModel(), body)
	defer sent.end()
	resp, err := getSharedLLMClient().Do(sent.trace(req))
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		sent.failed = true
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return "", fmt.Errorf("bedrock api error (status %d): %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	sent.answered = true
	orchestrator.TokenUsageFrom(ctx).SetUpstream("Amazon Bedrock (EU)")

	var text strings.Builder
	var use claudeUsage
	type call struct {
		id, name string
		args     strings.Builder
	}
	calls, order := map[int]*call{}, []int(nil)
	ended := false
	for !ended {
		payload, err := readBedrockEvent(resp.Body)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			sent.broke()
			if errors.Is(err, io.EOF) {
				err = errors.New("the stream ended before the reply did")
			}
			return text.String(), fmt.Errorf("bedrock stream error: %w", err)
		}
		var ev struct {
			Type    string `json:"type"`
			Index   int    `json:"index"`
			Message struct {
				Usage claudeUsage `json:"usage"`
			} `json:"message"`
			Block struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
				Text string `json:"text"`
			} `json:"content_block"`
			Delta struct {
				Text string `json:"text"`
				JSON string `json:"partial_json"`
			} `json:"delta"`
			Usage claudeUsage `json:"usage"`
		}
		if json.Unmarshal(payload, &ev) != nil {
			continue
		}
		piece := ""
		switch ev.Type {
		case "message_start":
			use = ev.Message.Usage
		case "content_block_start":
			if ev.Block.Type == "tool_use" {
				calls[ev.Index] = &call{id: ev.Block.ID, name: ev.Block.Name}
				order = append(order, ev.Index)
				sent.reply += len(ev.Block.Name)
			} else {
				piece = ev.Block.Text
			}
		case "content_block_delta":
			piece = ev.Delta.Text
			if c := calls[ev.Index]; c != nil {
				c.args.WriteString(ev.Delta.JSON)
				sent.reply += len(ev.Delta.JSON)
			}
		case "message_delta":
			use.Output = ev.Usage.Output
		case "message_stop":
			ended = true
		}
		if piece == "" {
			continue
		}
		sent.reply += len([]rune(piece))
		text.WriteString(piece)
		if onChunk != nil {
			if err := onChunk(piece); err != nil {
				sent.stopped = true
				return "", err
			}
		}
	}
	prompt := use.Input + use.CacheRead + use.CacheWrite
	u := usagePayload{PromptTokens: prompt, CompletionTokens: use.Output, TotalTokens: prompt + use.Output}
	u.PromptTokensDetails.CachedTokens, u.PromptTokensDetails.CacheWriteTokens = use.CacheRead, use.CacheWrite
	sent.usage(u)
	for _, i := range order {
		c := calls[i]
		args := c.args.String()
		if args == "" {
			args = "{}"
		}
		if onToolCall != nil {
			if err := onToolCall(orchestrator.ToolCallEventData{Name: c.name, Arguments: args, CallID: c.id}); err != nil {
				return "", err
			}
		}
	}
	return text.String(), nil
}

// readBedrockEvent reads one frame of Amazon's event stream and returns the model event in it. A frame is: total length,
// headers length and their checksum (4 bytes each), the headers, the payload, a checksum (4 bytes). The connection is
// TLS, so the checksums are not verified. An error frame (throttled, model error) is an error.
func readBedrockEvent(r io.Reader) ([]byte, error) {
	var pre [12]byte
	if _, err := io.ReadFull(r, pre[:]); err != nil {
		return nil, err
	}
	total, headers := int(binary.BigEndian.Uint32(pre[0:4])), int(binary.BigEndian.Uint32(pre[4:8]))
	if total < 16+headers || headers < 0 || total > 16<<20 {
		return nil, fmt.Errorf("bad frame (%d bytes, %d of headers)", total, headers)
	}
	rest := make([]byte, total-12)
	if _, err := io.ReadFull(r, rest); err != nil {
		if errors.Is(err, io.EOF) {
			err = io.ErrUnexpectedEOF
		}
		return nil, err
	}
	payload := rest[headers : len(rest)-4]
	if bytes.Contains(rest[:headers], []byte("exception")) || bytes.Contains(rest[:headers], []byte(":error-code")) {
		return nil, fmt.Errorf("%s", strings.TrimSpace(string(payload)))
	}
	var chunk struct {
		Bytes string `json:"bytes"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(chunk.Bytes)
}
