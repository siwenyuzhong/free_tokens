package gateway_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"freetokens/internal/checkin"
	"freetokens/internal/gateway"
	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
)

func newTestServer(t *testing.T, pool *router.Pool) (*httptest.Server, *store.APIKey) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	key, err := st.CreateKey("test", 0)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(gateway.New(st, pool, "", "test").Handler())
	t.Cleanup(ts.Close)
	return ts, key
}

func doChat(t *testing.T, ts *httptest.Server, key *store.APIKey, payload string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key.Secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// mockOpenAI serves OpenAI-compatible SSE with a tool call, plus a check-in route.
func mockOpenAI(t *testing.T, checkins *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"mini"}]}`))
		case "/v1/checkin":
			checkins.Add(1)
			_, _ = w.Write([]byte(`{"credits":50}`))
		case "/v1/chat/completions":
			var in struct {
				Stream bool `json:"stream"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if !in.Stream {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"1","object":"chat.completion","model":"mini","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			events := []string{
				`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"}}]}`,
				`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
				`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"SF\"}"}}]}}]}`,
				`{"id":"1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`,
			}
			for _, e := range events {
				_, _ = fmt.Fprintf(w, "data: %s\n\n", e)
				fl.Flush()
			}
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
}

func TestStreamPassthroughAndToolCalls(t *testing.T) {
	var checkins atomic.Int32
	up := mockOpenAI(t, &checkins)
	defer up.Close()

	p := provider.NewOpenAIApp(provider.OpenAIAppConfig{
		ID: "mock", BaseURL: up.URL, CheckinURL: up.URL + "/v1/checkin",
		ModelMap: map[string]string{"free/mini": "mini"},
	})
	pool := router.New()
	pool.AddProvider(p, []*provider.Account{{Name: "a1", APIKey: "tok"}}, []string{"free/mini"})

	ts, key := newTestServer(t, pool)
	resp := doChat(t, ts, key, `{"model":"free/mini","messages":[{"role":"user","content":"ping"}],"stream":true}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	defer resp.Body.Close()

	var content, args, finish string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("chunk parse: %v (%s)", err, data)
		}
		if len(c.Choices) == 0 {
			continue
		}
		ch := c.Choices[0]
		content += ch.Delta.Content
		for _, tc := range ch.Delta.ToolCalls {
			args += tc.Function.Arguments
			if tc.Function.Name != "" {
				finish = tc.Function.Name
			}
		}
		if ch.FinishReason != "" {
			finish = finish + ":" + ch.FinishReason
		}
	}
	if content != "hi" {
		t.Errorf("content = %q", content)
	}
	if args != `{"city":"SF"}` {
		t.Errorf("tool args = %q", args)
	}
	if !strings.HasPrefix(finish, "get_weather") || !strings.Contains(finish, "tool_calls") {
		t.Errorf("finish = %q", finish)
	}
}

func TestQuotaFailover(t *testing.T) {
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
	payload := `{"model":"free/x","messages":[{"role":"user","content":"ping"}]}`

	resp := doChat(t, ts, key, payload)
	if resp.StatusCode != 200 {
		b, _ := json.Marshal(resp.Status)
		t.Fatalf("expected failover to good upstream, got %s", b)
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	resp.Body.Close()
	if len(out.Choices) == 0 || out.Choices[0].Message.Content != "hi" {
		t.Errorf("unexpected body: %+v", out)
	}

	// dead account must now be in cooldown
	st := pool.Status()
	for _, s := range st {
		if s["provider"] == "dead" {
			if _, ok := s["cooldown_until"]; !ok {
				t.Errorf("dead account not parked: %v", s)
			}
		}
	}
}

func TestCheckInRunsOncePerDay(t *testing.T) {
	var hits atomic.Int32
	up := mockOpenAI(t, &hits)
	defer up.Close()
	st, _ := store.Open(":memory:")
	defer st.Close()
	pool := router.New()
	p := provider.NewOpenAIApp(provider.OpenAIAppConfig{ID: "app", BaseURL: up.URL, CheckinURL: up.URL + "/v1/checkin"})
	pool.AddProvider(p, []*provider.Account{{Name: "a1", APIKey: "t"}}, nil)

	runCheckins(t, st, pool)
	runCheckins(t, st, pool)
	if got := hits.Load(); got != 1 {
		t.Fatalf("checkin hits = %d, want 1 per day", got)
	}
}

func runCheckins(t *testing.T, st *store.Store, pool *router.Pool) {
	t.Helper()
	checkin.New(st, pool).Run(t.Context())
}

func TestAnthropicTranslationStream(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-test" {
			t.Errorf("missing api key header")
		}
		var in map[string]any
		_ = json.NewDecoder(r.Body).Decode(&in)
		tools, _ := json.Marshal(in["tools"])
		if !bytes.Contains(tools, []byte("input_schema")) {
			t.Errorf("tools not translated: %s", tools)
		}
		if sys, _ := in["system"].(string); !strings.Contains(sys, "be nice") {
			t.Errorf("system not extracted: %v", in["system"])
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl := w.(http.Flusher)
		events := []string{
			"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":11}}}",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tu_1\",\"name\":\"search\"}}",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"q\\\":\\\"go\\\"}\"}}",
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":5}}",
			"event: message_stop\ndata: {\"type\":\"message_stop\"}",
		}
		for _, e := range events {
			_, _ = fmt.Fprintf(w, "%s\n\n", e)
			fl.Flush()
		}
	}))
	defer up.Close()

	p := provider.NewAnthropic(provider.AnthropicConfig{
		ID: "ant", BaseURL: up.URL, ChatPath: "/v1/messages",
		ModelMap: map[string]string{"strong/claude": "claude-test"},
	})
	pool := router.New()
	pool.AddProvider(p, []*provider.Account{{Name: "k", APIKey: "sk-ant-test"}}, []string{"strong/claude"})

	ts, key := newTestServer(t, pool)
	payload := `{"model":"strong/claude","stream":true,
		"messages":[{"role":"system","content":"be nice"},{"role":"user","content":"hi"}],
		"tools":[{"type":"function","function":{"name":"search","parameters":{"type":"object"}}}]}`
	resp := doChat(t, ts, key, payload)
	if resp.StatusCode != 200 {
		b, _ := json.Marshal(resp.Status)
		t.Fatalf("status %s", b)
	}
	defer resp.Body.Close()

	var content, toolArgs, toolName, finish string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			break
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			t.Fatalf("chunk: %v / %s", err, data)
		}
		for _, ch := range c.Choices {
			content += ch.Delta.Content
			for _, tc := range ch.Delta.ToolCalls {
				toolArgs += tc.Function.Arguments
				if tc.ID != "" {
					toolName = tc.ID
				}
				if tc.Function.Name != "" {
					toolName += "/" + tc.Function.Name
				}
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
		}
	}
	if content != "hello" {
		t.Errorf("content=%q", content)
	}
	if toolArgs != `{"q":"go"}` || !strings.Contains(toolName, "tu_1") || !strings.Contains(toolName, "search") {
		t.Errorf("tool=%q name=%q", toolArgs, toolName)
	}
	if finish != "tool_calls" {
		t.Errorf("finish=%q", finish)
	}
}

func TestKeyAuthAndBudget(t *testing.T) {
	var checkins atomic.Int32
	up := mockOpenAI(t, &checkins)
	defer up.Close()
	pool := router.New()
	p := provider.NewOpenAIApp(provider.OpenAIAppConfig{ID: "m", BaseURL: up.URL})
	pool.AddProvider(p, []*provider.Account{{Name: "a", APIKey: "t"}}, []string{"free/mini"})

	st, _ := store.Open(":memory:")
	defer st.Close()
	ts := httptest.NewServer(gateway.New(st, pool, "", "test").Handler())
	defer ts.Close()

	// no key
	resp, _ := http.Post(ts.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"x"}`))
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}

	// key with 1-token daily budget; upstream reports usage 7+3=10
	k, _ := st.CreateKey("tiny", 1)
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"free/mini","stream":true,"messages":[{"role":"user","content":"x"}]}`))
	req.Header.Set("Authorization", "Bearer "+k.Secret)
	r1, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = r1.Body.Read(make([]byte, 512))
	r1.Body.Close()

	// second call exceeds budget
	time.Sleep(10 * time.Millisecond)
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"free/mini","messages":[{"role":"user","content":"x"}]}`))
	req2.Header.Set("Authorization", "Bearer "+k.Secret)
	r2, _ := http.DefaultClient.Do(req2)
	r2.Body.Close()
	if r2.StatusCode != 429 {
		t.Fatalf("expected budget enforcement 429, got %d", r2.StatusCode)
	}
}
