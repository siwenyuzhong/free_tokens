package provider_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"freetokens/internal/provider"
	"freetokens/internal/types"
)

func TestStreamOnlyBufferingAndTokenHeaders(t *testing.T) {
	var gotAuth, gotKeyHdr, gotUA string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
			t.Errorf("path = %s", r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		gotKeyHdr = r.Header.Get("X-API-Key")
		gotUA = r.Header.Get("User-Agent")
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in["stream"] != true {
			t.Errorf("stream_only upstream must receive stream:true, got %v", in["stream"])
		}
		if in["model"] != "real-model" {
			t.Errorf("model not mapped: %v", in["model"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"u1\",\"created\":100,\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"par\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"u1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c1\",\"type\":\"function\",\"function\":{\"name\":\"f\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"u1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\"{\\\"a\\\"\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"u1\",\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"function\":{\"arguments\":\":1}\"}}]}},{\"index\":1,\"delta\":{\"tool_calls\":[{\"index\":1,\"id\":\"c2\",\"function\":{\"name\":\"g\",\"arguments\":\"{}\"}}]}}]}\n\n")
		fmt.Fprint(w, "data: {\"id\":\"u1\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"tool_calls\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":6,\"total_tokens\":9}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer up.Close()

	p := provider.NewOpenAIApp(provider.OpenAIAppConfig{
		ID: "wb", BaseURL: up.URL + "/v2", StreamOnly: true,
		Headers: map[string]string{
			"X-API-Key":  "{token}",
			"User-Agent": "WorkBuddy/5.9.3 test CLI/2.165.0",
		},
		ModelMap: map[string]string{"workbuddy/mid": "real-model"},
	})
	acc := &provider.Account{APIKey: "ck_abcdef1234567890"}
	req := &types.ChatRequest{
		Model:       "workbuddy/mid",
		RawBody:     []byte(`{"model":"workbuddy/mid","stream":false,"messages":[]}`),
		SessionSeed: "s",
	}
	var final []byte
	err := p.ChatStream(t.Context(), acc, req, func(d []byte) error {
		if string(d) != "[DONE]" {
			final = d
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer ck_abcdef1234567890" || gotKeyHdr != "ck_abcdef1234567890" {
		t.Errorf("auth headers: %q / %q", gotAuth, gotKeyHdr)
	}
	if !strings.HasPrefix(gotUA, "WorkBuddy/") {
		t.Errorf("UA = %q", gotUA)
	}
	var out types.ChatResponse
	if err := json.Unmarshal(final, &out); err != nil {
		t.Fatalf("aggregate not JSON: %v / %s", err, final)
	}
	if len(out.Choices) != 1 || out.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("choices: %s", final)
	}
	msg := out.Choices[0].Message
	var text string
	_ = json.Unmarshal(msg.Content, &text)
	if text != "par" {
		t.Errorf("content = %q", text)
	}
	if len(msg.ToolCalls) != 2 {
		t.Fatalf("tool calls = %d, want 2 merged", len(msg.ToolCalls))
	}
	if msg.ToolCalls[0].ID != "c1" || msg.ToolCalls[0].Function.Name != "f" ||
		msg.ToolCalls[0].Function.Arguments != `{"a":1}` {
		t.Errorf("tc0 = %+v", msg.ToolCalls[0])
	}
	if msg.ToolCalls[1].Function.Arguments != "{}" {
		t.Errorf("tc1 = %+v", msg.ToolCalls[1])
	}
	if out.Usage == nil || out.Usage.TotalTokens != 9 {
		t.Errorf("usage = %+v", out.Usage)
	}
}
