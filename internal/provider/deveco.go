package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"freetokens/internal/types"
)

// DevEcoBridge routes chats through the local DevEco Code service, the
// Huawei/OpenHarmony fork of opencode. DevEco's free models (DeepSeek-V4.1-Flash
// and GLM-5.3) reject generic OpenAI clients, so the reliable path is to let
// the official CLI make the upstream call through its local session API.
//
// DevEco speaks an older, v1-flavoured session protocol than current opencode:
//   - auth: Basic `deveco:<password>` (opencode uses a hashed token with user "opencode")
//   - send: POST /session/{id}/message with {"parts":[{"type":"text","text":...}]}
//   - wait: POST /session/{id}/wait  (the v2 /api/.../wait is not implemented)
//   - feed: GET /event, frames carry the payload under `properties`
//   - messages: GET /session/{id}/message, a bare JSON array (`info` + `parts`)
type DevEcoBridgeConfig struct {
	ID         string            `json:"id"`
	Endpoint   string            `json:"endpoint"`    // deveco serve address, e.g. http://127.0.0.1:4096
	Password   string            `json:"password"`    // DEVECO_SERVER_PASSWORD of that service
	ServiceDir string            `json:"service_dir"` // fallback: dir holding service.json (default ~/.config/deveco)
	ModelMap   map[string]string `json:"model_map"`
	Directory  string            `json:"directory"` // session working directory
}

type DevEcoBridge struct {
	cfg  DevEcoBridgeConfig
	http *http.Client

	mu       sync.Mutex
	endpoint string
	username string
	password string
}

func NewDevEcoBridge(cfg DevEcoBridgeConfig) *DevEcoBridge {
	return &DevEcoBridge{cfg: cfg, http: &http.Client{Timeout: 0}, username: "deveco"}
}

func (p *DevEcoBridge) ID() string   { return p.cfg.ID }
func (p *DevEcoBridge) Kind() string { return "deveco" }

func (p *DevEcoBridge) serviceDir() string {
	if p.cfg.ServiceDir != "" {
		return p.cfg.ServiceDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".config/deveco"
	}
	return filepath.Join(home, ".config", "deveco")
}

// loadService resolves the service address/credentials. deveco serve does not
// write a service.json by itself, so the config's endpoint+password is the
// primary source; service.json is only a fallback for setups that create one.
func (p *DevEcoBridge) loadService() error {
	if p.cfg.Endpoint != "" {
		p.mu.Lock()
		p.endpoint = strings.TrimRight(p.cfg.Endpoint, "/")
		p.username = "deveco"
		p.password = p.cfg.Password
		p.mu.Unlock()
		return nil
	}
	b, err := os.ReadFile(filepath.Join(p.serviceDir(), "service.json"))
	if err != nil {
		return fmt.Errorf("deveco service.json unreadable (is `deveco serve` running?): %w", err)
	}
	var s struct {
		Port     int    `json:"port"`
		Password string `json:"password"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("parse deveco service.json: %w", err)
	}
	if s.Port == 0 || s.Password == "" {
		return fmt.Errorf("deveco service.json missing port/password")
	}
	user := s.Username
	if user == "" {
		user = "deveco"
	}
	p.mu.Lock()
	p.endpoint = fmt.Sprintf("http://127.0.0.1:%d", s.Port)
	p.username = user
	p.password = s.Password
	p.mu.Unlock()
	return nil
}

func (p *DevEcoBridge) authHeader() string {
	p.mu.Lock()
	u, pw := p.username, p.password
	p.mu.Unlock()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+pw))
}

// callJSON is the single RPC helper: reloads the descriptor and retries once
// on 401 (service restarted with fresh credentials).
func (p *DevEcoBridge) callJSON(ctx context.Context, method, path string, body any, out any) error {
	if p.endpoint == "" {
		if err := p.loadService(); err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		var rdr io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				return err
			}
			rdr = bytes.NewReader(b)
		}
		p.mu.Lock()
		url := p.endpoint + path
		p.mu.Unlock()
		req, err := http.NewRequestWithContext(ctx, method, url, rdr)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", p.authHeader())
		resp, err := p.http.Do(req)
		if err != nil {
			return fmt.Errorf("deveco service unreachable (start `deveco serve` first): %w", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			if err := p.loadService(); err != nil {
				return err
			}
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return ClassifyHTTPError(resp, b)
		}
		if out != nil {
			if err := json.Unmarshal(b, out); err != nil {
				return fmt.Errorf("parse deveco service response: %w", err)
			}
		}
		return nil
	}
}

func (p *DevEcoBridge) Models(ctx context.Context, acc *Account) ([]string, error) {
	if len(p.cfg.ModelMap) > 0 {
		ids := make([]string, 0, len(p.cfg.ModelMap))
		for alias := range p.cfg.ModelMap {
			ids = append(ids, alias)
		}
		sort.Strings(ids)
		return ids, nil
	}
	// /config/providers is the reliable source: it lists deveco's own models
	// even when /api/model is dominated by opencode's free catalogue.
	// `models` is a map (id -> descriptor) in deveco's service response.
	var cp struct {
		Providers []struct {
			ID     string         `json:"id"`
			Models map[string]any `json:"models"`
		} `json:"providers"`
	}
	if err := p.callJSON(ctx, http.MethodGet, "/config/providers", nil, &cp); err != nil {
		return nil, err
	}
	var ids []string
	for _, pr := range cp.Providers {
		if pr.ID != "deveco" {
			continue
		}
		for id := range pr.Models {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// devEvent is one SSE frame of GET /event. DevEco puts the payload under
// `properties` (newer opencode uses `data`).
type devEvent struct {
	Type       string `json:"type"`
	Properties struct {
		SessionID string          `json:"sessionID"`
		MessageID string          `json:"messageID"`
		Delta     string          `json:"delta"`
		Field     string          `json:"field"`
		Part      json.RawMessage `json:"part"`
		Status    struct {
			Type string `json:"type"`
		} `json:"status"`
	} `json:"properties"`
}

func (p *DevEcoBridge) eventStream(ctx context.Context, fn func(devEvent)) error {
	p.mu.Lock()
	url := p.endpoint + "/event"
	p.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", p.authHeader())
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("deveco event stream unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return ClassifyHTTPError(resp, b)
	}
	rd := bufio.NewReaderSize(resp.Body, 64*1024)
	for {
		line, rerr := rd.ReadString('\n')
		if rerr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return rerr
		}
		line = strings.TrimRight(line, "\r\n")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		body := strings.TrimSpace(line[len("data:"):])
		if body == "" {
			continue
		}
		var ev devEvent
		if json.Unmarshal([]byte(body), &ev) == nil {
			fn(ev)
		}
	}
}

// devMessage is one entry of GET /session/{id}/message (a bare array).
type devMessage struct {
	Info struct {
		ID     string `json:"id"`
		Role   string `json:"role"`
		Finish string `json:"finish"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
		Tokens struct {
			Input  int `json:"input"`
			Output int `json:"output"`
		} `json:"tokens"`
	} `json:"info"`
	Parts []struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		State struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"state"`
	} `json:"parts"`
}

func (p *DevEcoBridge) readMessages(ctx context.Context, sid string) ([]devMessage, error) {
	var out []devMessage
	if err := p.callJSON(ctx, http.MethodGet, "/session/"+sid+"/message", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *DevEcoBridge) runOnce(ctx context.Context, sid, prompt string, live func(devEvent)) (string, types.Usage, string, error) {
	var usage types.Usage
	// Subscribe before sending so no first token is missed.
	var (
		evCtx    context.Context
		cancelEv context.CancelFunc
		events   chan devEvent
		liveDone chan struct{}
	)
	if live != nil {
		evCtx, cancelEv = context.WithCancel(ctx)
		events = make(chan devEvent, 256)
		liveDone = make(chan struct{})
		go func() {
			defer close(liveDone)
			defer close(events)
			_ = p.eventStream(evCtx, func(ev devEvent) {
				if ev.Properties.SessionID != sid {
					return
				}
				select {
				case events <- ev:
				case <-evCtx.Done():
				}
			})
		}()
		defer func() {
			cancelEv()
			<-liveDone
			for range events {
			}
		}()
	}

	// DevEco's message endpoint takes the parts array, not opencode's `text`.
	if err := p.callJSON(ctx, http.MethodPost, "/session/"+sid+"/message",
		map[string]any{"parts": []map[string]string{{"type": "text", "text": prompt}}}, nil); err != nil {
		return "", usage, "", err
	}
	// /session/{id}/wait blocks until the agent loop goes idle.
	waitFor := func() error {
		return p.callJSON(ctx, http.MethodPost, "/session/"+sid+"/wait", nil, nil)
	}
	var waitErr error
	if live == nil {
		waitErr = waitFor()
	} else {
		waitErr = p.drainWhileWaiting(events, waitFor, live)
	}
	msgs, err := p.readMessages(ctx, sid)
	if err != nil {
		if waitErr != nil {
			return "", usage, "", waitErr
		}
		return "", usage, "", err
	}

	var text, failed strings.Builder
	for _, m := range msgs {
		if m.Info.Role != "assistant" {
			continue
		}
		usage.PromptTokens += m.Info.Tokens.Input
		usage.CompletionTokens += m.Info.Tokens.Output
		if m.Info.Error != nil && m.Info.Error.Message != "" {
			failed.WriteString(m.Info.Error.Message)
		}
		for _, pt := range m.Parts {
			if pt.Type == "text" && pt.Text != "" {
				if text.Len() > 0 {
					text.WriteString("\n\n")
				}
				text.WriteString(pt.Text)
			}
			if pt.State.Error != nil && pt.State.Error.Message != "" {
				failed.WriteString(pt.State.Error.Message)
			}
		}
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	return text.String(), usage, failed.String(), nil
}

func (p *DevEcoBridge) drainWhileWaiting(events <-chan devEvent, wait func() error, live func(devEvent)) error {
	done := make(chan error, 1)
	go func() { done <- wait() }()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return <-done
			}
			live(ev)
		case err := <-done:
			// Drain what is already queued so no token is lost before finishing.
			for {
				select {
				case ev, ok := <-events:
					if !ok {
						return err
					}
					live(ev)
				default:
					return err
				}
			}
		}
	}
}

func (p *DevEcoBridge) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	// Build a session with deveco's own provider id; using "opencode" would
	// create a session the model router rejects (ProviderModelNotFoundError).
	turns := req.Messages
	prompt := ""
	if len(turns) > 0 {
		prompt = contentText(turns[len(turns)-1].Content)
	}
	var b strings.Builder
	if prompt == "" {
		prompt = "(continue)"
	}
	if hist := conversation(turns); hist != "" {
		b.WriteString("Earlier in the conversation:\n\n")
		b.WriteString(hist)
		b.WriteString("\n\n")
	}
	b.WriteString("Current request:\n\n")
	b.WriteString(prompt)
	model := p.cfg.ModelMap[req.Model]
	if model == "" {
		model = req.Model
	}
	sessBody := map[string]any{
		"model": map[string]string{"providerID": "deveco", "id": model},
		"title": "freetokens",
	}
	if p.cfg.Directory != "" {
		sessBody["location"] = map[string]string{"directory": p.cfg.Directory}
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := p.callJSON(ctx, http.MethodPost, "/session", sessBody, &created); err != nil {
		return err
	}
	sid := created.ID
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.callJSON(cctx, http.MethodDelete, "/session/"+sid, nil, nil)
	}()

	id := "chatcmpl-" + sid
	createdTs := time.Now().Unix()
	chunk := func(delta types.Delta, finish string, withUsage bool, usage *types.Usage) error {
		c := types.Chunk{ID: id, Object: "chat.completion.chunk", Created: createdTs, Model: req.Model}
		c.Choices = append(c.Choices, struct {
			Index        int         `json:"index"`
			Delta        types.Delta `json:"delta"`
			FinishReason string      `json:"finish_reason,omitempty"`
		}{Index: 0, Delta: delta, FinishReason: finish})
		if withUsage {
			c.Usage = usage
		}
		b, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return emit(b)
	}

	if !req.Stream {
		text, usage, failed, err := p.runOnce(ctx, sid, b.String(), nil)
		if err != nil {
			return err
		}
		if failed != "" && text == "" {
			return fmt.Errorf("deveco agent: %s", failed)
		}
		content, _ := json.Marshal(text)
		resp := types.ChatResponse{
			ID: id, Object: "chat.completion", Created: createdTs, Model: req.Model,
			Choices: []types.Choice{{Index: 0, FinishReason: "stop", Message: types.Message{Role: "assistant", Content: content}}},
			Usage:   &usage,
		}
		raw, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		if err := emit(raw); err != nil {
			return err
		}
		return emit([]byte("[DONE]"))
	}

	var (
		sentText strings.Builder
		emitErr  error
	)
	onEvent := func(ev devEvent) {
		if emitErr != nil {
			return
		}
		switch ev.Type {
		case "message.part.delta":
			if ev.Properties.Field == "text" && ev.Properties.Delta != "" {
				sentText.WriteString(ev.Properties.Delta)
				emitErr = chunk(types.Delta{Content: ev.Properties.Delta}, "", false, nil)
			}
		case "session.idle":
			// finished below from the message history
		}
	}
	text, usage, failed, err := p.runOnce(ctx, sid, b.String(), onEvent)
	if err != nil {
		return err
	}
	if emitErr != nil {
		return emitErr
	}
	// Emit any text not delivered live (non-streaming upstream, reconnect, etc.).
	if text != "" && text != sentText.String() {
		if err := chunk(types.Delta{Content: text}, "", false, nil); err != nil {
			return err
		}
	}
	if failed != "" && text == "" {
		return fmt.Errorf("deveco agent: %s", failed)
	}
	if err := chunk(types.Delta{}, "stop", true, &usage); err != nil {
		return err
	}
	return emit([]byte("[DONE]"))
}
