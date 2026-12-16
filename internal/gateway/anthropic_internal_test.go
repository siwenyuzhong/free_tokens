package gateway

import (
	"encoding/json"
	"testing"
)

func TestParseAnthropicRequestNormalization(t *testing.T) {
	body := []byte(`{
		"model":"claude-x","stream":false,"max_tokens":128,
		"system":[{"type":"text","text":"be nice"}],
		"messages":[
			{"role":"user","content":"hi"},
			{"role":"assistant","content":[
				{"type":"text","text":"checking"},
				{"type":"tool_use","id":"tu_1","name":"get_weather","input":{"city":"SF"}}
			]},
			{"role":"user","content":[
				{"type":"tool_result","tool_use_id":"tu_1","content":[{"type":"text","text":"sunny"}]},
				{"type":"text","text":"and now?"}
			]}
		],
		"tools":[{"name":"get_weather","description":"w","input_schema":{"type":"object"}}],
		"tool_choice":{"type":"any"}
	}`)
	req, err := parseAnthropicRequest(body)
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "claude-x" || req.MaxTokens == nil || *req.MaxTokens != 128 {
		t.Fatalf("header fields: %+v", req)
	}
	if len(req.Messages) != 5 {
		t.Fatalf("messages len=%d: %v", len(req.Messages), req.Messages)
	}
	ms := req.Messages
	if ms[0].Role != "system" {
		t.Fatalf("msg0 role=%q", ms[0].Role)
	}
	var sys string
	_ = json.Unmarshal(ms[0].Content, &sys)
	if sys != "be nice" {
		t.Fatalf("system=%q", sys)
	}
	if ms[2].Role != "assistant" || len(ms[2].ToolCalls) != 1 || ms[2].ToolCalls[0].ID != "tu_1" {
		t.Fatalf("assistant: %v", ms[2])
	}
	if ms[2].ToolCalls[0].Function.Arguments != `{"city":"SF"}` {
		t.Fatalf("tool args=%q", ms[2].ToolCalls[0].Function.Arguments)
	}
	if ms[3].Role != "tool" || ms[3].ToolCallID != "tu_1" {
		t.Fatalf("tool msg: %v", ms[3])
	}
	var tr string
	_ = json.Unmarshal(ms[3].Content, &tr)
	if tr != "sunny" {
		t.Fatalf("tool result=%q", tr)
	}
	if ms[4].Role != "user" {
		t.Fatalf("expect user text after tool_result flush, got %q", ms[4].Role)
	}
	var parts []map[string]any
	_ = json.Unmarshal(ms[4].Content, &parts)
	if len(parts) == 0 || parts[0]["text"] != "and now?" {
		t.Fatalf("user follow-up: %s", ms[4].Content)
	}
	if string(req.ToolChoice) != `"required"` {
		t.Fatalf("tool_choice=%s", req.ToolChoice)
	}
	if len(req.Tools) != 1 || req.Tools[0].Function.Name != "get_weather" {
		t.Fatalf("tools: %v", req.Tools)
	}
}

func TestAnthropicMessageConversion(t *testing.T) {
	openai := []byte(`{"id":"1","object":"chat.completion","model":"x",
		"choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant",
			"content":"done","tool_calls":[{"id":"tu_9","type":"function","function":{"name":"f","arguments":"{\"a\":1}"}}]}}],
		"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`)
	out, err := anthropicMessage(openai, "x")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("output not json: %v — %s", err, out)
	}
	if m["stop_reason"] != "tool_use" {
		t.Fatalf("stop_reason=%v", m["stop_reason"])
	}
	blocks, _ := m["content"].([]any)
	if len(blocks) != 2 {
		t.Fatalf("blocks=%d: %s", len(blocks), out)
	}
	b0, b1 := blocks[0].(map[string]any), blocks[1].(map[string]any)
	if b0["type"] != "text" || b0["text"] != "done" {
		t.Fatalf("block0: %v", b0)
	}
	if b1["type"] != "tool_use" || b1["id"] != "tu_9" {
		t.Fatalf("block1: %v", b1)
	}
	in, _ := json.Marshal(b1["input"])
	if string(in) != `{"a":1}` {
		t.Fatalf("tool input: %s", in)
	}
	usage := m["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 7 || usage["output_tokens"].(float64) != 3 {
		t.Fatalf("usage: %v", usage)
	}
}
