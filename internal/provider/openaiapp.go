package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strings"

	"freetokens/internal/types"
)

// OpenAIAppConfig describes an upstream that speaks (a superset of) the
// OpenAI Chat Completions protocol: official free tiers (OpenRouter :free,
// Groq, GLM free models) as well as third-party apps whose private chat
// endpoint mimics OpenAI once you packet-captured it (fill base_url,
// headers and checkin_url from your own findings).
type OpenAIAppConfig struct {
	ID            string            `json:"id"`
	BaseURL       string            `json:"base_url"`
	ChatPath      string            `json:"chat_path"`   // default /chat/completions
	ModelsPath    string            `json:"models_path"` // default /models
	CheckinURL    string            `json:"checkin_url"` // optional daily sign-in endpoint
	CheckinBody   string            `json:"checkin_body"`
	Headers       map[string]string `json:"headers"`        // device fingerprint / version headers if any
	TokenTemplate string            `json:"token_template"` // e.g. "Bearer {token}" ; default "Bearer {token}" or x-api-key via Headers
	ModelMap      map[string]string `json:"model_map"`      // exposed alias -> real upstream model
	FallbackModel string            `json:"fallback_model"`
	StreamOnly    bool              `json:"stream_only"` // upstream refuses non-stream chats; we buffer for such clients
}

type OpenAIApp struct {
	cfg  OpenAIAppConfig
	http *http.Client
}

func NewOpenAIApp(cfg OpenAIAppConfig) *OpenAIApp {
	return &OpenAIApp{cfg: cfg, http: &http.Client{Timeout: 0}}
}

func (p *OpenAIApp) ID() string   { return p.cfg.ID }
func (p *OpenAIApp) Kind() string { return "openaiapp" }

func (p *OpenAIApp) chatURL() string {
	base := strings.TrimRight(p.cfg.BaseURL, "/")
	path := p.cfg.ChatPath
	if path == "" {
		path = "/chat/completions"
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	// a bare host gets the conventional /v1 prefix; a base that already
	// carries a version path (…/v2, …/api/v3) is used verbatim
	u, err := neturl.Parse(base)
	if err == nil && (u.Path == "" || u.Path == "/") && !strings.Contains(path, "/v1") {
		base += "/v1"
	}
	return base + path
}

func (p *OpenAIApp) applyAuth(req *http.Request, acc *Account) {
	tok := acc.Token
	if tok == "" {
		tok = acc.APIKey
	}
	setHdr := func(k, v string) {
		if strings.Contains(v, "{token}") {
			v = strings.ReplaceAll(v, "{token}", tok)
		}
		req.Header.Set(k, v)
	}
	for k, v := range p.cfg.Headers {
		setHdr(k, v)
	}
	for k, v := range acc.Headers {
		setHdr(k, v)
	}
	if tok == "" {
		return
	}
	tmpl := p.cfg.TokenTemplate
	if tmpl == "" {
		tmpl = "Bearer {token}"
	}
	if strings.Contains(tmpl, "{token}") {
		req.Header.Set("Authorization", strings.ReplaceAll(tmpl, "{token}", tok))
	} else {
		req.Header.Set(tmpl, tok)
	}
}

func (p *OpenAIApp) mapModel(m string) string {
	if real, ok := p.cfg.ModelMap[m]; ok {
		return real
	}
	if len(p.cfg.ModelMap) > 0 && p.cfg.FallbackModel != "" {
		return p.cfg.FallbackModel
	}
	return m
}

func (p *OpenAIApp) Models(ctx context.Context, acc *Account) ([]string, error) {
	base := strings.TrimRight(p.cfg.BaseURL, "/")
	path := p.cfg.ModelsPath
	if path == "" {
		path = "/models"
	}
	u, err := neturl.Parse(base)
	if err == nil && (u.Path == "" || u.Path == "/") {
		base += "/v1"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
	if err != nil {
		return nil, err
	}
	p.applyAuth(req, acc)
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, ClassifyHTTPError(resp, body)
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("parse models: %w", err)
	}
	var ids []string
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

func (p *OpenAIApp) CheckIn(ctx context.Context, acc *Account) (string, error) {
	if p.cfg.CheckinURL == "" {
		return "", nil
	}
	var body io.Reader
	if p.cfg.CheckinBody != "" {
		body = strings.NewReader(p.cfg.CheckinBody)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.CheckinURL, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	p.applyAuth(req, acc)
	resp, err := p.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", ClassifyHTTPError(resp, b)
	}
	return snippet(b), nil
}

func (p *OpenAIApp) Usage(ctx context.Context, acc *Account) (*UsageInfo, error) {
	return nil, nil // upstream dependent; extend per vendor
}

// ChatStream passes the original body through, only rewriting the model.
// Unknown client fields (reasoning_effort, web_search_options, ...) survive.
func (p *OpenAIApp) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	payload := req.RawBody
	needModelRewrite := p.mapModel(req.Model) != req.Model
	forcedStream := p.cfg.StreamOnly && !req.Stream
	if needModelRewrite || forcedStream {
		var v map[string]any
		if json.Unmarshal(payload, &v) == nil {
			if needModelRewrite {
				v["model"] = p.mapModel(req.Model)
			}
			if forcedStream {
				v["stream"] = true
			}
			if b, err := json.Marshal(v); err == nil {
				payload = b
			}
		}
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.chatURL(), bytes.NewReader(payload))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	p.applyAuth(httpReq, acc)

	resp, err := p.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		err := ClassifyHTTPError(resp, body)
		// some vendors return quota exhaustion with HTTP 200 + error body
		if resp.StatusCode == http.StatusOK && bytes.Contains(body, []byte(`"error"`)) {
			if bytes.Contains(body, []byte("quota")) || bytes.Contains(body, []byte("credit")) || bytes.Contains(body, []byte("insufficient")) {
				return fmt.Errorf("%w: %s", ErrQuota, snippet(body))
			}
		}
		return err
	}

	if !req.Stream {
		if forcedStream {
			return bufferStream(resp.Body, req, emit)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if err := emit(body); err != nil {
			return err
		}
		return emit([]byte("[DONE]"))
	}

	done := false
	err = ParseSSE(resp.Body, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			done = true
			return nil
		}
		return emit([]byte(data))
	})
	if err != nil {
		return err
	}
	if !done {
		return emit([]byte("[DONE]"))
	}
	return nil
}

// bufferStream turns a stream-only upstream into one OpenAI JSON response
// for clients that asked for a non-streaming completion.
func bufferStream(r io.Reader, req *types.ChatRequest, emit func([]byte) error) error {
	var (
		id, finish         string
		created            int64
		content, reasoning strings.Builder
		toolCalls          = map[int]*types.ToolCall{}
		toolOrder          []int
		usage              *types.Usage
	)
	err := ParseSSE(r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" || data == "[DONE]" {
			return nil
		}
		var c types.Chunk
		if json.Unmarshal([]byte(data), &c) != nil {
			return nil
		}
		if id == "" {
			id, created = c.ID, c.Created
		}
		if c.Usage != nil {
			usage = c.Usage
		}
		for _, ch := range c.Choices {
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			content.WriteString(ch.Delta.Content)
			reasoning.WriteString(ch.Delta.ReasoningContent)
			for _, tc := range ch.Delta.ToolCalls {
				if tc.Index == nil {
					continue
				}
				idx := *tc.Index
				cur, ok := toolCalls[idx]
				if !ok {
					cur = &types.ToolCall{}
					toolCalls[idx] = cur
					toolOrder = append(toolOrder, idx)
				}
				if tc.ID != "" {
					cur.ID = tc.ID
				}
				if tc.Type != "" {
					cur.Type = tc.Type
				}
				if tc.Function.Name != "" {
					cur.Function.Name = tc.Function.Name
				}
				cur.Function.Arguments += tc.Function.Arguments
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	var calls []types.ToolCall
	for _, idx := range toolOrder {
		calls = append(calls, *toolCalls[idx])
	}
	msg := types.Message{Role: "assistant", ToolCalls: calls}
	if s := content.String(); s != "" {
		msg.Content, _ = json.Marshal(s)
	}
	resp := types.ChatResponse{
		ID: id, Object: "chat.completion", Created: created, Model: req.Model,
		Choices: []types.Choice{{Index: 0, FinishReason: finish, Message: msg}},
		Usage:   usage,
	}
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if err := emit(b); err != nil {
		return err
	}
	return emit([]byte("[DONE]"))
}
