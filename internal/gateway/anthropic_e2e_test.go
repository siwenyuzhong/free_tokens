package gateway_test

import (
	"bufio"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"freetokens/internal/provider"
	"freetokens/internal/router"
)

func doMessages(t *testing.T, ts *httptest.Server, secret string, payload string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/messages", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

type antFrame struct {
	event string
	data  map[string]any
}

func readAntFrames(t *testing.T, resp *http.Response) []antFrame {
	t.Helper()
	defer resp.Body.Close()
	var out []antFrame
	scanner := bufio.NewScanner(resp.Body)
	var pending string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			pending = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			var d map[string]any
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d); err != nil {
				t.Fatalf("frame parse: %v — %s", err, line)
			}
			out = append(out, antFrame{event: pending, data: d})
		}
	}
	return out
}

func TestMessagesStreamEvents(t *testing.T) {
	var checkins atomic.Int32
	up := mockOpenAI(t, &checkins)
	defer up.Close()
	pool := router.New()
	p := provider.NewOpenAIApp(provider.OpenAIAppConfig{ID: "mock", BaseURL: up.URL,
		ModelMap: map[string]string{"free/mini": "mini"}})
	pool.AddProvider(p, []*provider.Account{{Name: "a1", APIKey: "tok"}}, []string{"free/mini"})

	ts, key := newTestServer(t, pool)
	resp := doMessages(t, ts, key.Secret,
		`{"model":"free/mini","stream":true,"max_tokens":64,"system":"be nice","messages":[{"role":"user","content":"ping"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %s", resp.Status)
	}
	frames := readAntFrames(t, resp)

	var events, text, partial, toolName, toolID, stopReason string
	var in, out float64
	openBlocks, closedBlocks := 0, 0
	for _, f := range frames {
		events += f.event + ","
		switch f.event {
		case "content_block_start":
			openBlocks++
			blk, _ := f.data["content_block"].(map[string]any)
			if blk["type"] == "tool_use" {
				toolID, _ = blk["id"].(string)
				toolName, _ = blk["name"].(string)
			}
		case "content_block_delta":
			d, _ := f.data["delta"].(map[string]any)
			if d["type"] == "text_delta" {
				text += d["text"].(string)
			}
			if d["type"] == "input_json_delta" {
				partial += d["partial_json"].(string)
			}
		case "content_block_stop":
			closedBlocks++
		case "message_delta":
			u, _ := f.data["usage"].(map[string]any)
			out, _ = u["output_tokens"].(float64)
			d, _ := f.data["delta"].(map[string]any)
			stopReason, _ = d["stop_reason"].(string)
		case "message_start":
			msg, _ := f.data["message"].(map[string]any)
			u, _ := msg["usage"].(map[string]any)
			in, _ = u["input_tokens"].(float64)
		}
	}
	if !strings.HasPrefix(events, "message_start,content_block_start,") {
		t.Fatalf("event order: %s", events)
	}
	if !strings.HasSuffix(events, "message_delta,message_stop,") {
		t.Fatalf("event tail: %s", events)
	}
	if text != "hi" {
		t.Errorf("text=%q", text)
	}
	if partial != `{"city":"SF"}` || toolName != "get_weather" || toolID == "" {
		t.Errorf("tool: name=%q id=%q args=%q", toolName, toolID, partial)
	}
	if stopReason != "tool_use" {
		t.Errorf("stop_reason=%q", stopReason)
	}
	if out != 3 {
		t.Errorf("message_delta usage out=%v in=%v", out, in)
	}
	if openBlocks != closedBlocks {
		t.Errorf("blocks opened=%d closed=%d", openBlocks, closedBlocks)
	}
}

func TestMessagesNonStream(t *testing.T) {
	var checkins atomic.Int32
	up := mockOpenAI(t, &checkins)
	defer up.Close()
	pool := router.New()
	p := provider.NewOpenAIApp(provider.OpenAIAppConfig{ID: "mock", BaseURL: up.URL})
	pool.AddProvider(p, []*provider.Account{{Name: "a1", APIKey: "tok"}}, []string{"mini"})

	ts, key := newTestServer(t, pool)
	resp := doMessages(t, ts, key.Secret,
		`{"model":"mini","max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`)
	if resp.StatusCode != 200 {
		b := make([]byte, 512)
		n, _ := resp.Body.Read(b)
		t.Fatalf("status %s: %s", resp.Status, b[:n])
	}
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if m["type"] != "message" || m["stop_reason"] != "end_turn" {
		t.Fatalf("envelope: %v", m)
	}
	blocks, _ := m["content"].([]any)
	if len(blocks) != 1 {
		t.Fatalf("blocks: %v", m["content"])
	}
	if blk := blocks[0].(map[string]any); blk["type"] != "text" || blk["text"] != "hi" {
		t.Fatalf("block: %v", blk)
	}
	usage := m["usage"].(map[string]any)
	if usage["input_tokens"].(float64) != 7 {
		t.Fatalf("usage: %v", usage)
	}
}

func TestMessagesQuotaFailover(t *testing.T) {
	var checkins atomic.Int32
	good := mockOpenAI(t, &checkins)
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte(`{"error":{"message":"quota exceeded"}}`))
	}))
	defer bad.Close()

	pool := router.New()
	dead := provider.NewOpenAIApp(provider.OpenAIAppConfig{ID: "dead", BaseURL: bad.URL,
		ModelMap: map[string]string{"free/x": "x"}})
	alive := provider.NewOpenAIApp(provider.OpenAIAppConfig{ID: "alive", BaseURL: good.URL,
		ModelMap: map[string]string{"free/x": "x"}})
	pool.AddProvider(dead, []*provider.Account{{Name: "d1", APIKey: "t"}}, []string{"free/x"})
	pool.AddProvider(alive, []*provider.Account{{Name: "a1", APIKey: "t"}}, []string{"free/x"})

	ts, key := newTestServer(t, pool)
	resp := doMessages(t, ts, key.Secret,
		`{"model":"free/x","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"ping"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected failover to good upstream, got %s", resp.Status)
	}
	frames := readAntFrames(t, resp)
	if len(frames) == 0 || frames[0].event != "message_start" {
		t.Fatalf("frames: %+v", frames)
	}
}
