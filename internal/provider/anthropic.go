package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"freetokens/internal/types"
)

// AnthropicConfig targets an Anthropic-Messages-compatible upstream
// (api.anthropic.com, or any app whose private API follows the same shape).
// Clients always talk OpenAI format to us; translation happens here.
type AnthropicConfig struct {
	ID        string            `json:"id"`
	BaseURL   string            `json:"base_url"` // default https://api.anthropic.com
	ChatPath  string            `json:"chat_path"`
	Headers   map[string]string `json:"headers"`
	ModelMap  map[string]string `json:"model_map"`
	MaxTokens int               `json:"max_tokens"` // default cap when client omits it
}

type Anthropic struct {
	cfg  AnthropicConfig
	http *http.Client
}

func NewAnthropic(cfg AnthropicConfig) *Anthropic {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.anthropic.com"
	}
	if cfg.ChatPath == "" {
		cfg.ChatPath = "/v1/messages"
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = 8192
	}
	return &Anthropic{cfg: cfg, http: &http.Client{Timeout: 0}}
}

func (p *Anthropic) ID() string   { return p.cfg.ID }
func (p *Anthropic) Kind() string { return "anthropic" }

func (p *Anthropic) Models(context.Context, *Account) ([]string, error) {
	var ids []string
	for alias := range p.cfg.ModelMap {
		ids = append(ids, alias)
	}
	return ids, nil
}

func (p *Anthropic) CheckIn(context.Context, *Account) (string, error)   { return "", nil }
func (p *Anthropic) Usage(context.Context, *Account) (*UsageInfo, error) { return nil, nil }

func (p *Anthropic) applyAuth(req *http.Request, acc *Account) {
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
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
	if acc.Token != "" { // OAuth token from a logged-in app account
		req.Header.Set("Authorization", "Bearer "+acc.Token)
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	} else if acc.APIKey != "" {
		req.Header.Set("x-api-key", acc.APIKey)
	}
}

// ---- request translation: OpenAI -> Anthropic ----

type antMessage struct {
	Role    string   `json:"role"`
	Content []antBlk `json:"content"`
}

type antBlk struct {
	Type      string  `json:"type"`
	Text      string  `json:"text,omitempty"`
	ID        string  `json:"id,omitempty"`
	Name      string  `json:"name,omitempty"`
	Input     any     `json:"input,omitempty"`
	ToolUseID string  `json:"tool_use_id,omitempty"`
	Content   any     `json:"content,omitempty"`
	Source    *antSrc `json:"source,omitempty"`
}

type antSrc struct {
	Type  string `json:"type"`
	URL   string `json:"url,omitempty"`
	Media string `json:"media_type,omitempty"`
	Data  string `json:"data,omitempty"`
}

type antTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func translateRequest(req *types.ChatRequest, defaultMax int) (map[string]any, error) {
	var systemParts []string
	var msgs []antMessage
	for _, m := range req.Messages {
		switch m.Role {
		case "system":
			if s, ok := rawText(m.Content); ok {
				systemParts = append(systemParts, s)
			}
		case "tool":
			txt, _ := rawText(m.Content)
			msgs = append(msgs, antMessage{Role: "user", Content: []antBlk{{
				Type: "tool_result", ToolUseID: m.ToolCallID, Content: txt,
			}}})
		case "assistant":
			var blks []antBlk
			if s, ok := rawText(m.Content); ok && s != "" {
				blks = append(blks, antBlk{Type: "text", Text: s})
			}
			for _, tc := range m.ToolCalls {
				var input any
				if tc.Function.Arguments != "" {
					_ = json.Unmarshal([]byte(tc.Function.Arguments), &input)
				}
				if input == nil {
					input = map[string]any{}
				}
				blks = append(blks, antBlk{Type: "tool_use", ID: tc.ID, Name: tc.Function.Name, Input: input})
			}
			if len(blks) == 0 {
				continue
			}
			msgs = append(msgs, antMessage{Role: "assistant", Content: blks})
		default: // user
			var blks []antBlk
			if parts, ok := rawParts(m.Content); ok {
				for _, part := range parts {
					switch part.Type {
					case "text":
						if part.Text != "" {
							blks = append(blks, antBlk{Type: "text", Text: part.Text})
						}
					case "image_url":
						blks = append(blks, antBlk{Type: "image", Source: translateImage(part.ImageURL.URL)})
					}
				}
			} else if s, ok := rawText(m.Content); ok {
				blks = append(blks, antBlk{Type: "text", Text: s})
			}
			// tool_calls inside a user turn (parallel results follow-up)
			for _, tc := range m.ToolCalls {
				var input any
				_ = json.Unmarshal([]byte(tc.Function.Arguments), &input)
				blks = append(blks, antBlk{Type: "tool_use", ID: tc.ID, Name: tc.Function.Name, Input: input})
			}
			if len(blks) == 0 {
				continue
			}
			msgs = append(msgs, antMessage{Role: "user", Content: blks})
		}
	}

	body := map[string]any{
		"messages":   msgs,
		"max_tokens": defaultMax,
		"stream":     req.Stream,
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		body["max_tokens"] = *req.MaxTokens
	}
	if len(systemParts) > 0 {
		body["system"] = strings.Join(systemParts, "\n")
	}
	if req.Temperature != nil {
		body["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		body["top_p"] = *req.TopP
	}
	if req.Stop != nil {
		var stop any
		if json.Unmarshal(req.Stop, &stop) == nil && stop != nil {
			body["stop_sequences"] = stop
		}
	}
	if len(req.Tools) > 0 {
		tools := make([]antTool, 0, len(req.Tools))
		for _, t := range req.Tools {
			schema := t.Function.Parameters
			if len(schema) == 0 {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, antTool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
		}
		body["tools"] = tools
		if req.ToolChoice != nil {
			switch strings.Trim(string(req.ToolChoice), `"`) {
			case "required":
				body["tool_choice"] = map[string]any{"type": "any"}
			case "none":
			default:
				body["tool_choice"] = map[string]any{"type": "auto"}
			}
		}
	}
	return body, nil
}

func translateImage(url string) *antSrc {
	if strings.HasPrefix(url, "data:") {
		// data:<media>;base64,<data>
		head, data, _ := strings.Cut(url, ",")
		media, _, _ := strings.Cut(strings.TrimPrefix(head, "data:"), ";")
		return &antSrc{Type: "base64", Media: media, Data: data}
	}
	return &antSrc{Type: "url", URL: url}
}

func rawText(content json.RawMessage) (string, bool) {
	if len(content) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s, true
	}
	var parts []contentPart
	if json.Unmarshal(content, &parts) == nil {
		var b strings.Builder
		for _, p := range parts {
			if p.Type == "text" {
				b.WriteString(p.Text)
			}
		}
		return b.String(), true
	}
	return "", false
}

type contentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	ImageURL struct {
		URL string `json:"url"`
	} `json:"image_url"`
}

func rawParts(content json.RawMessage) ([]contentPart, bool) {
	var parts []contentPart
	if json.Unmarshal(content, &parts) == nil && len(parts) > 0 {
		for _, p := range parts {
			if p.Type == "image_url" {
				return parts, true
			}
		}
	}
	return nil, false
}

// ---- response translation: Anthropic -> OpenAI ----

func (p *Anthropic) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	body, err := translateRequest(req, p.cfg.MaxTokens)
	if err != nil {
		return err
	}
	model := req.Model
	if real, ok := p.cfg.ModelMap[model]; ok {
		model = real
		body["model"] = real
	} else {
		body["model"] = model
	}
	if len(req.Messages) == 0 {
		return fmt.Errorf("empty messages")
	}

	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(p.cfg.BaseURL, "/")+p.cfg.ChatPath, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	p.applyAuth(httpReq, acc)
	if req.Stream {
		httpReq.Header.Set("Accept", "text/event-stream")
	}

	resp, err := p.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		err := ClassifyHTTPError(resp, b)
		// 200 + error body (finish_reason:"error" trap magpie hit too)
		if resp.StatusCode == http.StatusOK && bytes.Contains(b, []byte(`"error"`)) {
			if bytes.Contains(b, []byte("quota")) || bytes.Contains(b, []byte("credit")) || bytes.Contains(b, []byte("rate_limit")) {
				return fmt.Errorf("%w: %s", ErrQuota, snippet(b))
			}
		}
		return err
	}

	if !req.Stream {
		var ant struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
			Content    []antBlk `json:"content"`
			StopReason string   `json:"stop_reason"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&ant); err != nil {
			return err
		}
		var text strings.Builder
		var calls []types.ToolCall
		for _, blk := range ant.Content {
			switch blk.Type {
			case "text":
				text.WriteString(blk.Text)
			case "tool_use":
				arg, _ := json.Marshal(blk.Input)
				calls = append(calls, types.ToolCall{ID: blk.ID, Type: "function", Function: types.FunctionCall{Name: blk.Name, Arguments: string(arg)}})
			}
		}
		contentJSON, _ := json.Marshal(text.String())
		out := types.ChatResponse{
			ID: ant.ID, Object: "chat.completion", Created: time.Now().Unix(), Model: req.Model,
			Choices: []types.Choice{{Index: 0, FinishReason: mapStop(ant.StopReason), Message: types.Message{
				Role: "assistant", Content: contentJSON, ToolCalls: calls,
			}}},
			Usage: &types.Usage{PromptTokens: ant.Usage.InputTokens, CompletionTokens: ant.Usage.OutputTokens},
		}
		out.Usage.TotalTokens = out.Usage.PromptTokens + out.Usage.CompletionTokens
		b, err := json.Marshal(out)
		if err != nil {
			return err
		}
		if err := emit(b); err != nil {
			return err
		}
		return emit([]byte("[DONE]"))
	}

	return p.stream(resp.Body, req, emit)
}

func mapStop(s string) string {
	switch s {
	case "tool_use":
		return "tool_calls"
	case "max_tokens":
		return "length"
	default:
		return "stop"
	}
}

// stream converts Anthropic SSE events into OpenAI-style chunk payloads.
func (p *Anthropic) stream(r io.Reader, req *types.ChatRequest, emit func([]byte) error) error {
	id := fmt.Sprintf("chatcmpl-%d", time.Now().UnixNano())
	created := time.Now().Unix()
	send := func(d types.Delta, finish string, usage *types.Usage) error {
		c := types.Chunk{ID: id, Object: "chat.completion.chunk", Created: created, Model: req.Model}
		c.Choices = append(c.Choices, struct {
			Index        int         `json:"index"`
			Delta        types.Delta `json:"delta"`
			FinishReason string      `json:"finish_reason,omitempty"`
		}{0, d, finish})
		c.Usage = usage
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return emit(b)
	}

	var (
		toolIdx           int
		inTool            bool
		usageIn, usageOut int
		finishSeen        bool
	)

	err := ParseSSE(r, func(ev SSEEvent) error {
		var d map[string]any
		if json.Unmarshal([]byte(ev.Data), &d) != nil {
			return nil
		}
		switch ev.Event {
		case "message_start":
			if inner, ok := d["message"].(map[string]any); ok {
				if u, ok := inner["usage"].(map[string]any); ok {
					usageIn = asInt(u["input_tokens"])
				}
			}
			return send(types.Delta{Role: "assistant"}, "", nil)
		case "content_block_start":
			blk, _ := d["content_block"].(map[string]any)
			switch blk["type"] {
			case "tool_use":
				inTool = true
				name, _ := blk["name"].(string)
				return send(types.Delta{ToolCalls: []types.ToolCall{{
					ID: fmt.Sprint(blk["id"]), Type: "function",
					Function: types.FunctionCall{Name: name},
				}}}, "", nil)
			}
		case "content_block_delta":
			delta, _ := d["delta"].(map[string]any)
			switch delta["type"] {
			case "text_delta":
				if s, _ := delta["text"].(string); s != "" {
					return send(types.Delta{Content: s}, "", nil)
				}
			case "thinking_delta":
				if s, _ := delta["thinking"].(string); s != "" {
					return send(types.Delta{ReasoningContent: s}, "", nil)
				}
			case "input_json_delta":
				if s, _ := delta["partial_json"].(string); s != "" {
					idx := toolIdx
					return send(types.Delta{ToolCalls: []types.ToolCall{{
						Index: &idx, Function: types.FunctionCall{Arguments: s},
					}}}, "", nil)
				}
			case "signature_delta":
			}
		case "content_block_stop":
			if inTool {
				inTool = false
				toolIdx++
			}
		case "message_delta":
			if u, ok := d["usage"].(map[string]any); ok {
				usageOut = asInt(u["output_tokens"])
			}
			fr := ""
			if inner, ok := d["delta"].(map[string]any); ok {
				if sr, _ := inner["stop_reason"].(string); sr != "" {
					fr = mapStop(sr)
				}
			}
			if fr != "" {
				finishSeen = true
				usage := &types.Usage{PromptTokens: usageIn, CompletionTokens: usageOut, TotalTokens: usageIn + usageOut}
				return send(types.Delta{}, fr, usage)
			}
		case "message_stop":
			if !finishSeen {
				return send(types.Delta{}, "stop", nil)
			}
		case "error":
			errObj, _ := d["error"].(map[string]any)
			msg, _ := errObj["message"].(string)
			return fmt.Errorf("%w: anthropic stream error: %s", ErrQuota, msg)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return emit([]byte("[DONE]"))
}

func asInt(v any) int {
	if f, ok := v.(float64); ok {
		return int(f)
	}
	return 0
}
