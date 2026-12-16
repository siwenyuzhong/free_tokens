package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
	"freetokens/internal/types"
)

// Anthropic Messages front-end: Claude Code and friends speak
// POST /v1/messages; we normalize to the internal OpenAI shape, route
// through the same pool, and render replies back as Anthropic JSON/SSE.

func anthropicError(w http.ResponseWriter, code int, msg, errType string) {
	writeJSON(w, code, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": errType, "message": msg},
	})
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	key := r.Context().Value(keyCtxKey{}).(*store.APIKey)
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		anthropicError(w, http.StatusBadRequest, "read body: "+err.Error(), "invalid_request_error")
		return
	}
	req, err := parseAnthropicRequest(body)
	if err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid messages payload: "+err.Error(), "invalid_request_error")
		return
	}
	// providers pass RawBody verbatim upstream; rebuild it in OpenAI shape
	raw, err := json.Marshal(req)
	if err != nil {
		anthropicError(w, http.StatusInternalServerError, err.Error(), "api_error")
		return
	}
	req.RawBody = raw
	req.SessionSeed = req.ComputeSessionSeed()

	candidates := s.pool.Pick(req.Model, req.SessionSeed)
	if len(candidates) == 0 {
		anthropicError(w, http.StatusNotFound,
			fmt.Sprintf("model %q not served by any active account", req.Model), "not_found_error")
		return
	}
	if req.Stream {
		s.serveMessagesStream(r, w, key, req, candidates)
		return
	}
	s.serveMessagesJSON(r, w, key, req, candidates)
}

func (s *Server) serveMessagesJSON(r *http.Request, w http.ResponseWriter, key *store.APIKey,
	req *types.ChatRequest, candidates []router.Target) {
	var lastErr error
	for _, t := range candidates {
		var final []byte
		err := t.Provider.ChatStream(r.Context(), t.Account, req, func(data []byte) error {
			if string(data) != "[DONE]" {
				final = data
			}
			return nil
		})
		if err != nil {
			lastErr = err
			s.pool.Report(t, err)
			log.Printf("messages failover: %s/%s: %v", t.Provider.ID(), t.Account.Name, err)
			continue
		}
		out, cerr := anthropicMessage(final, req.Model)
		if cerr != nil {
			lastErr = cerr
			continue
		}
		s.pool.Bind(req.SessionSeed, t)
		s.logRequest(key, t, req, final, "ok")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(out)
		return
	}
	code, class := http.StatusBadGateway, "api_error"
	if provider.IsQuota(lastErr) {
		code, class = http.StatusTooManyRequests, "rate_limit_error"
	} else if provider.IsAuth(lastErr) {
		code = http.StatusServiceUnavailable
	}
	anthropicError(w, code, "all accounts failed: "+lastErr.Error(), class)
	s.logRequest(key, candidates[0], req, nil, "error")
}

func (s *Server) serveMessagesStream(r *http.Request, w http.ResponseWriter, key *store.APIKey,
	req *types.ChatRequest, candidates []router.Target) {
	var lastErr error
	for _, t := range candidates {
		conv := newAntStreamWriter(w, req.Model)
		err := t.Provider.ChatStream(r.Context(), t.Account, req, conv.chunk)
		if conv.fw.started() {
			// bytes already on the wire: report the failure in-band
			if err != nil {
				_ = conv.fail(err)
			} else {
				_ = conv.close()
			}
			s.pool.Report(t, err)
			s.logRequestUsage(key, t, req, conv.usage, "ok-stream")
			return
		}
		if err != nil {
			lastErr = err
			s.pool.Report(t, err)
			log.Printf("messages stream failover: %s/%s: %v", t.Provider.ID(), t.Account.Name, err)
			continue
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("%s/%s returned no data", t.Provider.ID(), t.Account.Name)
		}
	}
	anthropicError(w, http.StatusBadGateway, "all accounts failed: "+lastErr.Error(), "api_error")
	s.logRequest(key, candidates[0], req, nil, "error")
}

// ---- request translation: Anthropic -> internal OpenAI shape ----

type antInMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type antIn struct {
	Model         string          `json:"model"`
	Messages      []antInMsg      `json:"messages"`
	System        json.RawMessage `json:"system"`
	Stream        bool            `json:"stream"`
	MaxTokens     *int            `json:"max_tokens"`
	Temperature   *float64        `json:"temperature"`
	TopP          *float64        `json:"top_p"`
	StopSequences json.RawMessage `json:"stop_sequences"`
	Tools         []struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		InputSchema json.RawMessage `json:"input_schema"`
	} `json:"tools"`
	ToolChoice json.RawMessage `json:"tool_choice"`
}

type antBlkIn struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	Source    struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

func parseAnthropicRequest(body []byte) (*types.ChatRequest, error) {
	var in antIn
	if err := json.Unmarshal(body, &in); err != nil {
		return nil, err
	}
	if in.Model == "" || len(in.Messages) == 0 {
		return nil, fmt.Errorf("model and messages are required")
	}
	req := &types.ChatRequest{Model: in.Model, Stream: in.Stream,
		MaxTokens: in.MaxTokens, Temperature: in.Temperature, TopP: in.TopP}
	if len(in.StopSequences) > 0 {
		req.Stop = in.StopSequences
	}

	if sys := antSystem(in.System); sys != "" {
		sj, _ := json.Marshal(sys)
		req.Messages = append(req.Messages, types.Message{Role: "system", Content: sj})
	}

	for _, m := range in.Messages {
		var blocks []antBlkIn
		var text string
		isBlocks := json.Unmarshal(m.Content, &blocks) == nil && len(blocks) > 0
		if !isBlocks {
			_ = json.Unmarshal(m.Content, &text)
		}
		switch m.Role {
		case "assistant":
			var txt strings.Builder
			var calls []types.ToolCall
			if !isBlocks {
				txt.WriteString(text)
			}
			for _, b := range blocks {
				switch b.Type {
				case "text":
					txt.WriteString(b.Text)
				case "tool_use":
					args := string(b.Input)
					if args == "" {
						args = "{}"
					}
					calls = append(calls, types.ToolCall{ID: b.ID, Type: "function",
						Function: types.FunctionCall{Name: b.Name, Arguments: compactJSON(args)}})
				}
			}
			mj := types.Message{Role: "assistant", ToolCalls: calls}
			if s := txt.String(); s != "" {
				mj.Content, _ = json.Marshal(s)
			}
			req.Messages = append(req.Messages, mj)
		default: // user (tool_result blocks live in user turns)
			if !isBlocks {
				if text != "" {
					cj, _ := json.Marshal(text)
					req.Messages = append(req.Messages, types.Message{Role: "user", Content: cj})
				}
				continue
			}
			var parts []any
			flushParts := func() {
				if len(parts) == 0 {
					return
				}
				pj, _ := json.Marshal(parts)
				req.Messages = append(req.Messages, types.Message{Role: "user", Content: pj})
				parts = nil
			}
			for _, b := range blocks {
				switch b.Type {
				case "text":
					if b.Text != "" {
						parts = append(parts, map[string]any{"type": "text", "text": b.Text})
					}
				case "image":
					parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": antImageURL(b.Source)}})
				case "tool_result":
					flushParts()
					txt := antToolResultText(b.Content)
					cj, _ := json.Marshal(txt)
					req.Messages = append(req.Messages, types.Message{Role: "tool", ToolCallID: b.ToolUseID, Content: cj})
				}
			}
			flushParts()
		}
	}

	for _, t := range in.Tools {
		schema := t.InputSchema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		req.Tools = append(req.Tools, types.Tool{Type: "function", Function: types.ToolFunction{
			Name: t.Name, Description: t.Description, Parameters: schema,
		}})
	}
	if len(in.ToolChoice) > 0 {
		var tc struct {
			Type string `json:"type"`
			Name string `json:"name"`
		}
		if json.Unmarshal(in.ToolChoice, &tc) == nil {
			switch tc.Type {
			case "any":
				req.ToolChoice = json.RawMessage(`"required"`)
			case "tool":
				req.ToolChoice, _ = json.Marshal(tc.Name)
			}
		}
	}
	return req, nil
}

func antSystem(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []antBlkIn
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, x := range blocks {
			if x.Type == "text" {
				b.WriteString(x.Text)
			}
		}
		return b.String()
	}
	return ""
}

func antToolResultText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []antBlkIn
	if json.Unmarshal(raw, &blocks) == nil {
		var b strings.Builder
		for _, x := range blocks {
			if x.Type == "text" {
				b.WriteString(x.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

func antImageURL(src struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
	URL       string `json:"url"`
}) string {
	if src.Type == "base64" {
		return "data:" + src.MediaType + ";base64," + src.Data
	}
	return src.URL
}

func compactJSON(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	b, err := json.Marshal(v)
	if err != nil {
		return s
	}
	return string(b)
}

func antStopReason(fr string) string {
	switch fr {
	case "tool_calls":
		return "tool_use"
	case "length":
		return "max_tokens"
	default:
		return "end_turn"
	}
}

// ---- non-streaming response: OpenAI ChatResponse -> Anthropic message ----

func anthropicMessage(openaiBody []byte, model string) ([]byte, error) {
	var resp types.ChatResponse
	if err := json.Unmarshal(openaiBody, &resp); err != nil {
		return nil, err
	}
	var blocks []any
	stop := "end_turn"
	if len(resp.Choices) > 0 {
		ch := resp.Choices[0]
		stop = antStopReason(ch.FinishReason)
		var txt string
		if json.Unmarshal(ch.Message.Content, &txt) == nil && txt != "" {
			blocks = append(blocks, map[string]any{"type": "text", "text": txt})
		}
		for _, tc := range ch.Message.ToolCalls {
			blocks = append(blocks, map[string]any{"type": "tool_use", "id": tc.ID,
				"name": tc.Function.Name, "input": json.RawMessage(compactOrEmpty(tc.Function.Arguments))})
		}
	}
	p, c := 0, 0
	if resp.Usage != nil {
		p, c = resp.Usage.PromptTokens, resp.Usage.CompletionTokens
	}
	out, err := json.Marshal(map[string]any{
		"id": "msg_" + resp.ID, "type": "message", "role": "assistant", "model": model,
		"content": blocks, "stop_reason": stop, "stop_sequence": nil,
		"usage": map[string]any{"input_tokens": p, "output_tokens": c},
	})
	if err != nil {
		return nil, err
	}
	return append(out, '\n'), nil
}

func compactOrEmpty(s string) string {
	if s == "" {
		return "{}"
	}
	return s
}

// ---- streaming response: OpenAI chunks -> Anthropic SSE events ----

type antStreamWriter struct {
	fw       *sseFlusher
	id       string
	model    string
	started  bool
	blocks   int
	thinkIdx int
	textIdx  int
	toolIdx  map[int]int
	usage    *types.Usage
	finish   string
}

func newAntStreamWriter(w http.ResponseWriter, model string) *antStreamWriter {
	return &antStreamWriter{
		fw:       &sseFlusher{w: w},
		id:       fmt.Sprintf("msg_%d", time.Now().UnixNano()),
		model:    model,
		thinkIdx: -1, textIdx: -1, toolIdx: map[int]int{},
	}
}

func (a *antStreamWriter) event(name string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return a.fw.sendEvent(name, b)
}

func (a *antStreamWriter) start() error {
	if a.started {
		return nil
	}
	a.started = true
	return a.event("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{"id": a.id, "type": "message", "role": "assistant",
			"model": a.model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": 0, "output_tokens": 0}},
	})
}

func (a *antStreamWriter) closeBlock(idx int) error {
	return a.event("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
}

// closeEverything ends every block still open.
func (a *antStreamWriter) closeEverything() error {
	if a.thinkIdx >= 0 {
		if err := a.closeBlock(a.thinkIdx); err != nil {
			return err
		}
		a.thinkIdx = -1
	}
	if a.textIdx >= 0 {
		if err := a.closeBlock(a.textIdx); err != nil {
			return err
		}
		a.textIdx = -1
	}
	for k, idx := range a.toolIdx {
		if err := a.closeBlock(idx); err != nil {
			return err
		}
		delete(a.toolIdx, k)
	}
	return nil
}

// chunk consumes one internal OpenAI-format payload emitted by a provider.
func (a *antStreamWriter) chunk(data []byte) error {
	if string(data) == "[DONE]" {
		return nil
	}
	var c types.Chunk
	if json.Unmarshal(data, &c) != nil {
		return nil
	}
	if c.Usage != nil && (c.Usage.PromptTokens > 0 || c.Usage.CompletionTokens > 0) {
		a.usage = c.Usage
	}
	if len(c.Choices) == 0 {
		return nil
	}
	ch := c.Choices[0]
	if ch.FinishReason != "" {
		a.finish = ch.FinishReason
	}
	d := ch.Delta

	if d.ReasoningContent != "" {
		if a.thinkIdx < 0 {
			if err := a.start(); err != nil {
				return err
			}
			a.thinkIdx = a.blocks
			a.blocks++
			if err := a.event("content_block_start", map[string]any{"type": "content_block_start",
				"index": a.thinkIdx, "content_block": map[string]any{"type": "thinking", "thinking": ""}}); err != nil {
				return err
			}
		}
		return a.event("content_block_delta", map[string]any{"type": "content_block_delta",
			"index": a.thinkIdx, "delta": map[string]any{"type": "thinking_delta", "thinking": d.ReasoningContent}})
	}

	if d.Content != "" {
		if a.textIdx < 0 {
			if a.thinkIdx >= 0 {
				if err := a.closeBlock(a.thinkIdx); err != nil {
					return err
				}
				a.thinkIdx = -1
			}
			if err := a.start(); err != nil {
				return err
			}
			a.textIdx = a.blocks
			a.blocks++
			if err := a.event("content_block_start", map[string]any{"type": "content_block_start",
				"index": a.textIdx, "content_block": map[string]any{"type": "text", "text": ""}}); err != nil {
				return err
			}
		}
		return a.event("content_block_delta", map[string]any{"type": "content_block_delta",
			"index": a.textIdx, "delta": map[string]any{"type": "text_delta", "text": d.Content}})
	}

	for _, tc := range d.ToolCalls {
		idx := 0
		if tc.Index != nil {
			idx = *tc.Index
		}
		block, open := a.toolIdx[idx]
		if !open {
			if err := a.closeEverything(); err != nil {
				return err
			}
			if err := a.start(); err != nil {
				return err
			}
			block = a.blocks
			a.blocks++
			a.toolIdx[idx] = block
			id := tc.ID
			if id == "" {
				id = fmt.Sprintf("toolu_%d_%d", time.Now().UnixNano(), idx)
			}
			if err := a.event("content_block_start", map[string]any{"type": "content_block_start",
				"index": block, "content_block": map[string]any{"type": "tool_use", "id": id, "name": tc.Function.Name, "input": map[string]any{}}}); err != nil {
				return err
			}
		}
		if tc.Function.Arguments != "" {
			if err := a.event("content_block_delta", map[string]any{"type": "content_block_delta",
				"index": block, "delta": map[string]any{"type": "input_json_delta", "partial_json": tc.Function.Arguments}}); err != nil {
				return err
			}
		}
	}
	return nil
}

// close ends the stream: every open block gets a stop, then message_delta + message_stop.
func (a *antStreamWriter) close() error {
	if err := a.closeEverything(); err != nil {
		return err
	}
	if err := a.start(); err != nil {
		return err
	}
	out := 0
	if a.usage != nil {
		out = a.usage.CompletionTokens
	}
	stop := antStopReason(a.finish)
	if err := a.event("message_delta", map[string]any{"type": "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": out}}); err != nil {
		return err
	}
	return a.event("message_stop", map[string]any{"type": "message_stop"})
}

func (a *antStreamWriter) fail(err error) error {
	return a.event("error", map[string]any{"type": "error",
		"error": map[string]any{"type": "upstream_error", "message": err.Error()}})
}
