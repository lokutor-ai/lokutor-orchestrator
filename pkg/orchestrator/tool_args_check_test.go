package orchestrator

import (
	"strings"
	"testing"
)

func testTools() []Tool {
	return []Tool{{Type: "function", Function: map[string]interface{}{
		"name": "book",
		"parameters": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"name":  map[string]interface{}{"type": "string"},
				"party": map[string]interface{}{"type": "integer"},
				"kind":  map[string]interface{}{"type": "string", "enum": []interface{}{"a", "b"}},
			},
			"required": []interface{}{"name", "party"},
		},
	}}, {Type: "function", Function: map[string]interface{}{"name": "end_call"}}}
}

func TestCheckToolArguments(t *testing.T) {
	cases := []struct {
		name, tool, args string
		want             string // substring of the message, "" = accepted
	}{
		{"all given", "book", `{"name":"Ana","party":2}`, ""},
		{"blank string", "book", `{"name":"  ","party":2}`, "name"},
		{"missing", "book", `{"name":"Ana"}`, "party"},
		{"null", "book", `{"name":"Ana","party":null}`, "party"},
		{"all empty", "book", `{"name":"","party":0,"kind":""}`, "name"},
		{"wrong type", "book", `{"name":"Ana","party":"two"}`, "party must be of type integer"},
		{"enum", "book", `{"name":"Ana","party":2,"kind":"z"}`, "kind must be one of a, b"},
		{"not json", "book", `{oops`, "not a valid JSON object"},
		{"no schema", "end_call", ``, ""},
		{"unknown tool", "nope", `{}`, ""},
		{"zero is a value", "book", `{"name":"Ana","party":0}`, ""},
	}
	for _, c := range cases {
		got := checkToolArguments(testTools(), c.tool, c.args)
		if c.want == "" && got != "" || c.want != "" && !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want containing %q", c.name, got, c.want)
		}
	}
}

func TestCallToolRunsTheHandlerAndChecksArguments(t *testing.T) {
	o := &Orchestrator{toolHandlers: map[string]ToolHandler{}}
	var got string
	o.RegisterTool("book", func(args string) (string, error) { got = args; return `{"ok":true}`, nil })
	if !o.HasTool("book") || o.HasTool("nope") {
		t.Fatal("HasTool")
	}
	if _, ok := o.CallTool(testTools(), "nope", `{}`); ok {
		t.Fatal("no handler must be reported")
	}
	res, ok := o.CallTool(testTools(), "book", `{"name":"","party":2}`)
	if !ok || !strings.Contains(res, "not run") || got != "" {
		t.Fatalf("blank arguments must not reach the handler: %q %v %q", res, ok, got)
	}
	res, _ = o.CallTool(testTools(), "book", `{"name":"Ana","party":2}`)
	if res != `{"ok":true}` || !strings.Contains(got, "Ana") {
		t.Fatalf("handler not run: %q %q", res, got)
	}
}

// The call a trial talker sent on 2026-12-22 (DeepSeek V4.1 Flash, 3 of 66 simulated calls): a booking with its required
// phone empty. The tool is not run, and the model is told which argument is missing.
func TestABookingWithAnEmptyRequiredPhoneIsNotRun(t *testing.T) {
	tools := []Tool{{Type: "function", Function: map[string]interface{}{
		"name": "book_visit",
		"parameters": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"date": map[string]interface{}{"type": "string"}, "name": map[string]interface{}{"type": "string"},
				"phone": map[string]interface{}{"type": "string"}, "address": map[string]interface{}{"type": "string"},
			},
			"required": []interface{}{"date", "name", "phone", "address"},
		},
	}}}
	o := &Orchestrator{toolHandlers: map[string]ToolHandler{}}
	ran := false
	o.RegisterTool("book_visit", func(string) (string, error) { ran = true; return `{"ok":true}`, nil })
	for _, args := range []string{
		`{"address":"Rúa Real 14","date":"2026-11-26","name":"Xoán Outeiro Rei","phone":""}`,
		`{"address":"Rúa Real 14","date":"2026-11-26","name":"Xoán Outeiro Rei","phone":" "}`,
		`{"address":"Rúa Real 14","date":"2026-11-26","name":"Xoán Outeiro Rei"}`,
	} {
		res, ok := o.CallTool(tools, "book_visit", args)
		if !ok || ran || !strings.Contains(res, "missing or empty required arguments: phone") {
			t.Fatalf("%s: ran %v, result %q", args, ran, res)
		}
	}
}
