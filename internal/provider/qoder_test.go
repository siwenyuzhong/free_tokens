package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"freetokens/internal/types"
)

// ---- body codec ----

func TestQoderCodecRoundTrip(t *testing.T) {
	inputs := []string{
		"", "a", "hi", "hello", "hello world",
		`{"request_id":"abc","messages":[{"role":"user","content":"你好"}]}`,
		strings.Repeat("x", 100),
	}
	for _, in := range inputs {
		if got := qoderDecodeBody(qoderEncodeBody(in)); got != in {
			t.Fatalf("roundtrip %q -> %q", in, got)
		}
	}
}

func TestQoderSwapThirdsInvolutive(t *testing.T) {
	for _, s := range []string{"abcdef", "abc", "abcdefghijklm", "xy"} {
		if got := qoderSwapThirds(qoderSwapThirds(s)); got != s {
			t.Fatalf("swap(%q) twice -> %q", s, got)
		}
	}
}

// ---- mock server ----

type qoderMock struct {
	srv         *httptest.Server
	exchanges   int
	chatHits    int
	chatBodies  []string // decoded wire bodies per attempt
	chatHeaders []http.Header
	claimedID   string
	listAuth    string
	cosySeen    bool
	campaignHeaders http.Header
	failFirst   bool                                   // first chat attempt answers 401
	chatFrames  func(t *testing.T, attempt int) string // raw SSE payload
}

func (m *qoderMock) close() { m.srv.Close() }

func newQoderMock(t *testing.T) (*Qoder, *Account, *qoderMock) {
	t.Helper()
	m := &qoderMock{}
	defFrames := func(t *testing.T, attempt int) string {
		if m.failFirst && attempt == 1 {
			return ""
		}
		return qoderSSEFrames(t,
			`{"id":"c1","choices":[{"index":0,"delta":{"content":"hello"}}]}`,
			`{"id":"c1","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
			`{"id":"c1","choices":[],"usage":{"prompt_tokens":5,"completion_tokens":3,"total_tokens":8}}`,
			"[DONE]")
	}
	m.chatFrames = defFrames

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/jobToken/exchange", func(w http.ResponseWriter, r *http.Request) {
		m.exchanges++
		json.NewEncoder(w).Encode(map[string]any{
			"token": "jt-" + string(rune('a'+m.exchanges)), "refresh_token": "rt-1", "expires_in": 86400000.0,
		})
	})
	mux.HandleFunc("/api/v1/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Errorf("userinfo: missing bearer")
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "u-42", "email": "me@x.io", "name": "tester"})
	})
	mux.HandleFunc("/algo/api/v2/model/list", func(w http.ResponseWriter, r *http.Request) {
		m.listAuth = r.Header.Get("Authorization")
		m.cosySeen = strings.HasPrefix(m.listAuth, "Bearer COSY.")
		json.NewEncoder(w).Encode(map[string]any{
			"app": []any{
				map[string]any{"key": "free-model", "enable": true, "display_name": "Free",
					"source": "system", "max_input_tokens": 200000.0},
				map[string]any{"key": "think-model", "enable": true, "display_name": "Think",
					"source": "system", "is_reasoning": true, "max_input_tokens": 128000.0,
					"thinking_config": map[string]any{"enabled": map[string]any{
						"efforts": map[string]any{
							"low":    map[string]any{"is_default": false},
							"medium": map[string]any{"is_default": true},
						},
					}},
				},
				map[string]any{"key": "auto", "enable": true},
				map[string]any{"key": "off-model", "enable": false},
			},
			"chat": []any{},
		})
	})
	mux.HandleFunc("/algo/api/v2/service/pro/sse/agent_chat_generation", func(w http.ResponseWriter, r *http.Request) {
		m.chatHits++
		raw, _ := io.ReadAll(r.Body)
		decoded := qoderDecodeBody(string(raw))
		m.chatBodies = append(m.chatBodies, decoded)
		m.chatHeaders = append(m.chatHeaders, r.Header.Clone())
		if m.failFirst && m.chatHits == 1 {
			http.Error(w, `{"code":"105","message":"token expired"}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, m.chatFrames(t, m.chatHits))
	})
	mux.HandleFunc("/sash/api/v1/me/campaigns", func(w http.ResponseWriter, r *http.Request) {
		m.campaignHeaders = r.Header.Clone()
		json.NewEncoder(w).Encode(map[string]any{"campaigns": []any{
			map[string]any{"campaignId": "c-day", "actionType": "CLAIM_BENEFIT", "claimStatus": "CLAIMABLE"},
		}})
	})
	mux.HandleFunc("/sash/api/v1/me/campaigns/c-day/claim", func(w http.ResponseWriter, r *http.Request) {
		m.claimedID = "c-day"
		json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	m.srv = httptest.NewServer(mux)
	prov := NewQoder(QoderConfig{ID: "q", Site: "qoder", OpenAPI: m.srv.URL, API: m.srv.URL,
		ModelMap: map[string]string{"qoder/free": "free-model"}})
	acc := &Account{Name: "me", APIKey: "pt-fake"}
	return prov, acc, m
}

// qoderSSEFrames builds envelope frames; inner is a list of body strings
// (OpenAI chunk JSON or "[DONE]"); entries prefixed with "@" are raw envelopes.
func qoderSSEFrames(t *testing.T, inner ...string) string {
	t.Helper()
	var b strings.Builder
	for _, s := range inner {
		var env string
		if strings.HasPrefix(s, "@") {
			env = s[1:]
		} else {
			e, err := json.Marshal(map[string]any{"body": s})
			if err != nil {
				t.Fatal(err)
			}
			env = string(e)
		}
		b.WriteString("data: " + env + "\n\n")
	}
	return b.String()
}

func qoderChatReq(stream bool) *types.ChatRequest {
	return &types.ChatRequest{
		Model:  "qoder/free",
		Stream: stream,
		Messages: []types.Message{
			{Role: "system", Content: json.RawMessage(`"be nice"`)},
			{Role: "user", Content: json.RawMessage(`"hi"`)},
		},
		RawBody: []byte(`{"model":"qoder/free","messages":[{"role":"user","content":"hi"}]}`),
	}
}

func collectEmit(t *testing.T, prov *Qoder, acc *Account, req *types.ChatRequest) ([]string, error) {
	t.Helper()
	var out []string
	err := prov.ChatStream(context.Background(), acc, req, func(b []byte) error {
		out = append(out, string(b))
		return nil
	})
	return out, err
}

// ---- tests ----

func TestQoderModelsListing(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	got, err := prov.Models(context.Background(), acc)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "free-model,think-model" {
		t.Fatalf("models: %v", got)
	}
	if !m.cosySeen {
		t.Fatalf("model list Authorization not COSY-signed: %q", m.listAuth)
	}
	var _ ModelDescriber = (*Qoder)(nil)
	descs, err := prov.ModelsDetailed(context.Background(), acc)
	if err != nil {
		t.Fatal(err)
	}
	// the mock's default model_map pins qoder/free -> free-model, so the
	// exposed alias must surface instead of the real key
	if len(descs) != 2 || descs[0].Name != "qoder/free" || descs[0].DisplayName != "Free" ||
		descs[1].Name != "think-model" || descs[1].DisplayName != "Think" {
		t.Fatalf("detailed: %+v", descs)
	}
	prov2, acc2, m2 := newQoderMock(t)
	defer m2.close()
	prov2.cfg.ModelMap = map[string]string{"q/fast": "free-model"}
	descs2, err := prov2.ModelsDetailed(context.Background(), acc2)
	if err != nil {
		t.Fatal(err)
	}
	if descs2[0].Name != "q/fast" {
		t.Fatalf("alias not exposed: %+v", descs2)
	}
}

func TestQoderStreamForwardsChunks(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	emitted, err := collectEmit(t, prov, acc, qoderChatReq(true))
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(emitted, "|")
	if !strings.Contains(joined, "hello") {
		t.Fatalf("content not forwarded: %v", emitted)
	}
	if emitted[len(emitted)-1] != "[DONE]" {
		t.Fatalf("last emit: %q", emitted[len(emitted)-1])
	}
	// wire body must be decoded JSON carrying the mapped model key header
	hdr := m.chatHeaders[0]
	if hdr.Get("X-Model-Key") != "free-model" {
		t.Fatalf("X-Model-Key: %q", hdr.Get("X-Model-Key"))
	}
	if !strings.HasPrefix(hdr.Get("Authorization"), "Bearer COSY.") {
		t.Fatalf("chat auth: %q", hdr.Get("Authorization"))
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(m.chatBodies[0]), &body); err != nil {
		t.Fatalf("decoded chat body not json: %v — %q", err, m.chatBodies[0])
	}
	if _, ok := body["request_set_id"]; !ok {
		t.Fatalf("chat body missing request_set_id: %v", body)
	}
	if body["model_config"].(map[string]any)["key"] != "free-model" {
		t.Fatalf("model_config.key: %v", body["model_config"])
	}
}

func TestQoderNonStreamAggregates(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	emitted, err := collectEmit(t, prov, acc, qoderChatReq(false))
	if err != nil {
		t.Fatal(err)
	}
	if len(emitted) != 2 || emitted[1] != "[DONE]" {
		t.Fatalf("emitted: %v", emitted)
	}
	var resp types.ChatResponse
	if err := json.Unmarshal([]byte(emitted[0]), &resp); err != nil {
		t.Fatal(err)
	}
	txt, _ := rawText(resp.Choices[0].Message.Content)
	if txt != "hello" {
		t.Fatalf("content: %q", txt)
	}
	if resp.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish: %q", resp.Choices[0].FinishReason)
	}
	if resp.Usage == nil || resp.Usage.TotalTokens != 8 {
		t.Fatalf("usage: %+v", resp.Usage)
	}
}

func TestQoderQuotaEnvelope(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	m.chatFrames = func(t *testing.T, attempt int) string {
		return qoderSSEFrames(t,
			`@{"statusCodeValue":429,"body":"{\"code\":\"110\",\"message\":\"limit reached\"}"}`)
	}
	_, err := collectEmit(t, prov, acc, qoderChatReq(true))
	if err == nil || !IsQuota(err) {
		t.Fatalf("want quota error, got %v", err)
	}
}

func TestQoderQueuedIsNotQuota(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	m.chatFrames = func(t *testing.T, attempt int) string {
		return qoderSSEFrames(t,
			`@{"statusCodeValue":503,"body":"{\"code\":\"10605\",\"queue\":{\"retryAfterSeconds\":12}}"}`)
	}
	_, err := collectEmit(t, prov, acc, qoderChatReq(true))
	if err == nil || !errors.Is(err, ErrQoderQueued) || IsQuota(err) {
		t.Fatalf("want queued non-quota error, got %v", err)
	}
}

func TestQoderLapsedResignsOnce(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	m.failFirst = true
	emitted, err := collectEmit(t, prov, acc, qoderChatReq(true))
	if err != nil {
		t.Fatalf("after re-signin: %v", err)
	}
	if m.chatHits != 2 || m.exchanges != 2 {
		t.Fatalf("hits=%d exchanges=%d", m.chatHits, m.exchanges)
	}
	if emitted[len(emitted)-1] != "[DONE]" {
		t.Fatalf("emitted: %v", emitted)
	}
}

func TestQoderCheckInClaimsCampaign(t *testing.T) {
	prov, acc, m := newQoderMock(t)
	defer m.close()
	msg, err := prov.CheckIn(context.Background(), acc)
	if err != nil {
		t.Fatal(err)
	}
	if m.claimedID != "c-day" || !strings.Contains(msg, "claimed") {
		t.Fatalf("claim=%q msg=%q", m.claimedID, msg)
	}
	if v, os := m.campaignHeaders.Get("Cosy-Version"), m.campaignHeaders.Get("Cosy-MachineOS"); v == "" || os == "" {
		t.Fatalf("campaign request missing client identity headers: version=%q os=%q", v, os)
	}
}

func qoderClaimedServer(t *testing.T, start, end time.Time) *Qoder {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/jobToken/exchange" {
			json.NewEncoder(w).Encode(map[string]any{"token": "jt-1", "refresh_token": "rt-1", "expires_in": 86400000.0})
			return
		}
		if r.URL.Path == "/api/v1/userinfo" {
			json.NewEncoder(w).Encode(map[string]any{"id": "u-42", "email": "me@x.io", "name": "tester"})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"campaigns": []any{
			map[string]any{"campaignId": "c-cycle", "actionType": "CLAIM_BENEFIT", "claimStatus": "CLAIMED",
				"startAt": start.Unix(), "endAt": end.Unix()},
		}})
	}))
	t.Cleanup(srv.Close)
	return NewQoder(QoderConfig{ID: "q", Site: "qoder", OpenAPI: srv.URL, API: srv.URL})
}

func TestQoderCheckInPreviousCycleStaysRetryable(t *testing.T) {
	cst := time.FixedZone("UTC+8", 8*3600)
	now := time.Now().In(cst)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, cst)
	// cycle started yesterday 10:00, ends today 09:59
	prov := qoderClaimedServer(t, midnight.Add(-14*time.Hour), midnight.Add(10*time.Hour-time.Minute))
	_, err := prov.CheckIn(context.Background(), &Account{Name: "me", APIKey: "pt-fake"})
	if err == nil || !strings.Contains(err.Error(), "开放") {
		t.Fatalf("previous-cycle CLAIMED must stay retryable, got %v", err)
	}
}

func TestQoderCheckInClaimedTodayIsDone(t *testing.T) {
	cst := time.FixedZone("UTC+8", 8*3600)
	now := time.Now().In(cst)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, cst)
	prov := qoderClaimedServer(t, midnight.Add(10*time.Hour), midnight.Add(34*time.Hour-time.Minute))
	msg, err := prov.CheckIn(context.Background(), &Account{Name: "me", APIKey: "pt-fake"})
	if err != nil || !strings.Contains(msg, "already claimed today") {
		t.Fatalf("same-day CLAIMED should be done, msg=%q err=%v", msg, err)
	}
}
