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
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"freetokens/internal/types"
)

// PhanthyBridge routes chats through the local PhanthyWork service
// (`phanthy-codeo serve`, an opencode fork). Phanthy's free models
// (Phai-A1 and Phanthy-fast) reject generic OpenAI clients: the public
// endpoint answers 402 missing_or_expired_plan for free accounts, so the
// reliable path is to let the desktop app's own service make the upstream
// call through its local session API.
//
// The local service speaks an opencode-flavoured session protocol:
//   - auth: Basic `phanthy-codeo:<password>` (PHANTHY_CODEO_SERVER_* of the
//     serve process the app spawns)
//   - discover: GET /config/providers, provider `phanthy`'s `models` map
//   - send: POST /session/{id}/message with {"parts":[{"type":"text",...}],
//     "model":{"providerID":"phanthy","modelID":"..."}}
//   - wait: POST /session/{id}/wait (blocks until the agent loop idles)
//   - feed: GET /event, frames carry the payload under `properties`
//   - messages: GET /session/{id}/message, a bare JSON array (`info` + `parts`)
type PhanthyBridgeConfig struct {
	ID         string            `json:"id"`
	Endpoint   string            `json:"endpoint"`    // phanthy-codeo serve address, e.g. http://127.0.0.1:50087
	Password   string            `json:"password"`    // PHANTHY_CODEO_SERVER_PASSWORD of that service
	ServiceDir string            `json:"service_dir"` // fallback: dir holding service.json (default ~/.local/share/phanthy-codeo)
	ModelMap   map[string]string `json:"model_map"`
	Directory  string            `json:"directory"` // session working directory
}

type PhanthyBridge struct {
	cfg  PhanthyBridgeConfig
	http *http.Client

	mu        sync.Mutex
	endpoint  string
	username  string
	password  string
	serveProc *os.Process // serve we spawned ourselves; kept alive for the process lifetime

	// bootMu serialises serve boot/replacement so concurrent requests never
	// spawn competing serves on the same port.
	bootMu sync.Mutex
}

func NewPhanthyBridge(cfg PhanthyBridgeConfig) *PhanthyBridge {
	return &PhanthyBridge{cfg: cfg, http: &http.Client{Timeout: 45 * time.Second}, username: "phanthy-codeo"}
}

func (p *PhanthyBridge) ID() string   { return p.cfg.ID }
func (p *PhanthyBridge) Kind() string { return "phanthy" }

func (p *PhanthyBridge) serviceDir() string {
	if p.cfg.ServiceDir != "" {
		return p.cfg.ServiceDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".local/share/phanthy-codeo"
	}
	return filepath.Join(home, ".local", "share", "phanthy-codeo")
}

// loadService resolves the service address/credentials. phanthy-codeo serve
// does not write a service.json by itself, so the config's endpoint+password
// is the primary source; service.json is only a fallback for setups that
// create one.
func (p *PhanthyBridge) loadService() error {
	if p.cfg.Endpoint != "" {
		p.mu.Lock()
		p.endpoint = strings.TrimRight(p.cfg.Endpoint, "/")
		p.username = "phanthy-codeo"
		p.password = p.cfg.Password
		p.mu.Unlock()
		return nil
	}
	b, err := os.ReadFile(filepath.Join(p.serviceDir(), "service.json"))
	if err != nil {
		return fmt.Errorf("phanthy-codeo service.json unreadable (is `phanthy-codeo serve` running?): %w", err)
	}
	var s struct {
		Port     int    `json:"port"`
		Password string `json:"password"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("parse phanthy-codeo service.json: %w", err)
	}
	if s.Port == 0 || s.Password == "" {
		return fmt.Errorf("phanthy-codeo service.json missing port/password")
	}
	user := s.Username
	if user == "" {
		user = "phanthy-codeo"
	}
	p.mu.Lock()
	p.endpoint = fmt.Sprintf("http://127.0.0.1:%d", s.Port)
	p.username = user
	p.password = s.Password
	p.mu.Unlock()
	return nil
}

// ensureEndpoint loads the service credentials if a previous call has not.
func (p *PhanthyBridge) ensureEndpoint() error {
	p.mu.Lock()
	ready := p.endpoint != ""
	p.mu.Unlock()
	if ready {
		return nil
	}
	return p.loadService()
}

func (p *PhanthyBridge) authHeader() string {
	p.mu.Lock()
	u, pw := p.username, p.password
	p.mu.Unlock()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(u+":"+pw))
}

// spawnServe boots the PhanthyWork desktop app's own serve in TCP mode
// when nothing is listening on the configured endpoint. The app runs its
// serve over stdio for its own UI, so the free models need a TCP instance.
// No password by default (the serve prints a warning and serves open);
// inherits the app's login state via XDG_DATA_HOME. Idempotent.
func (p *PhanthyBridge) spawnServe() error {
	p.bootMu.Lock()
	defer p.bootMu.Unlock()
	return p.spawnServeLocked()
}

func (p *PhanthyBridge) spawnServeLocked() error {
	p.mu.Lock()
	endpoint := p.endpoint
	p.mu.Unlock()
	if endpoint == "" {
		return p.loadService()
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Port() == "" {
		return fmt.Errorf("phanthy endpoint %q has no port to probe", endpoint)
	}
	addr := "127.0.0.1:" + u.Port()
	if probe(addr) {
		return nil
	}
	bin := "/Applications/PhanthyWork.app/Contents/MacOS/phanthy-codeo"
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("phanthy-codeo serve not found at %s", bin)
	}
	cmd := exec.Command(bin, "serve", "--hostname=127.0.0.1", "--port="+u.Port())
	home, _ := os.UserHomeDir()
	cmd.Env = append(os.Environ(),
		"XDG_DATA_HOME="+filepath.Join(home, "Library", "Application Support", "com.phanthy.work.desktop"),
	)
	var stderr bytes.Buffer
	cmd.Stdout = &stderr
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start phanthy-codeo serve: %w", err)
	}
	if err := cmd.Process.Release(); err != nil {
		return fmt.Errorf("release phanthy-codeo serve: %w", err)
	}
	p.mu.Lock()
	p.serveProc = cmd.Process
	p.mu.Unlock()
	return nil
}

// replaceServe swaps the listener on the configured port for one this
// bridge owns: kills whatever holds the port (the app's own serve with
// fresh credentials, or an older boot of ours) and spawns a fresh one.
// Used when a call comes back 401 — the config credentials cannot work
// against a serve we did not start.
func (p *PhanthyBridge) replaceServe() error {
	p.bootMu.Lock()
	defer p.bootMu.Unlock()
	p.mu.Lock()
	endpoint := p.endpoint
	p.mu.Unlock()
	u, err := url.Parse(endpoint)
	if err != nil || u.Port() == "" {
		return fmt.Errorf("phanthy endpoint %q has no port to replace", endpoint)
	}
	// Only kill a serve we started ourselves; killing a listener owned by
	// the desktop app takes down both sides when the replacement fails.
	p.mu.Lock()
	proc := p.serveProc
	p.serveProc = nil
	p.mu.Unlock()
	if proc != nil {
		_ = proc.Signal(syscall.SIGTERM)
	}
	return p.spawnServeLocked()
}

// callJSON is the single RPC helper: reloads the descriptor and retries once
// on 401 (service restarted with fresh credentials).
func (p *PhanthyBridge) callJSON(ctx context.Context, method, path string, body any, out any) error {
	if err := p.ensureEndpoint(); err != nil {
		return err
	}
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		bodyBytes = b
	}
	for attempt := 0; ; attempt++ {
		var rdr io.Reader
		if bodyBytes != nil {
			rdr = bytes.NewReader(bodyBytes)
		}
		p.mu.Lock()
		url := p.endpoint + path
		p.mu.Unlock()
		reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, method, url, rdr)
		if err != nil {
			cancel()
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", p.authHeader())
		resp, err := p.http.Do(req)
		if err != nil {
			if p.spawnServe() == nil {
				if req2, rerr := http.NewRequestWithContext(reqCtx, method, url, bytes.NewReader(bodyBytes)); rerr == nil {
					req2.Header.Set("Content-Type", "application/json")
					req2.Header.Set("Authorization", p.authHeader())
					if resp2, derr := p.http.Do(req2); derr == nil {
						resp, err = resp2, nil
					}
				}
			}
		}
		if err != nil {
			cancel()
			return fmt.Errorf("phanthy service unreachable (is PhanthyWork running?): %w", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			// Reload credentials first; only replace a serve we spawned
			// ourselves, never kill an arbitrary listener on the port.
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
				return fmt.Errorf("parse phanthy service response: %w", err)
			}
		}
		return nil
	}
}

func (p *PhanthyBridge) Models(ctx context.Context, acc *Account) ([]string, error) {
	if len(p.cfg.ModelMap) > 0 {
		ids := make([]string, 0, len(p.cfg.ModelMap))
		for alias := range p.cfg.ModelMap {
			ids = append(ids, alias)
		}
		sort.Strings(ids)
		return ids, nil
	}
	// /config/providers is the reliable source: it lists Phanthy's own
	// models with their zero-cost status. `models` is a map (id ->
	// descriptor) in the service response.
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
		if pr.ID != "phanthy" {
			continue
		}
		for id, m := range pr.Models {
			// Only expose models the provider marks active and free
			// (cost 0/0): paid models on a free plan fail upstream.
			desc, ok := m.(map[string]any)
			if !ok {
				ids = append(ids, id)
				continue
			}
			if status, _ := desc["status"].(string); status != "" && status != "active" {
				continue
			}
			cost, _ := desc["cost"].(map[string]any)
			if cost == nil {
				ids = append(ids, id)
				continue
			}
			if in, _ := cost["input"].(float64); in != 0 {
				continue
			}
			if outc, _ := cost["output"].(float64); outc != 0 {
				continue
			}
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// phanthyEvent is one SSE frame of GET /event. Phanthy (opencode fork)
// puts the payload under `properties`.
type phanthyEvent struct {
	Type       string `json:"type"`
	Properties struct {
		SessionID string          `json:"sessionID"`
		MessageID string          `json:"messageID"`
		Delta     string          `json:"delta"`
		Part      json.RawMessage `json:"part"`
		Status    struct {
			Type string `json:"type"`
		} `json:"status"`
	} `json:"properties"`
}

func (p *PhanthyBridge) eventStream(ctx context.Context, fn func(phanthyEvent)) error {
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
		return fmt.Errorf("phanthy event stream unreachable: %w", err)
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
		var ev phanthyEvent
		if json.Unmarshal([]byte(body), &ev) == nil {
			fn(ev)
		}
	}
}

// phanthyMessage is one entry of GET /session/{id}/message (a bare array).
type phanthyMessage struct {
	Info struct {
		ID      string `json:"id"`
		Role    string `json:"role"`
		Finish  string `json:"finish"`
		ModelID string `json:"modelID"`
		Error   *struct {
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

func (p *PhanthyBridge) readMessages(ctx context.Context, sid string) ([]phanthyMessage, error) {
	var out []phanthyMessage
	if err := p.callJSON(ctx, http.MethodGet, "/session/"+sid+"/message", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// phanthyPart is one block of a streamed message: prose, reasoning, or a
// tool call.
type phanthyPart struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	State struct {
		Status string          `json:"status"` // streaming | running | completed | error
		Input  json.RawMessage `json:"input"`
	} `json:"state"`
}

// runOnce sends one prompt through a session and collects the answer. With
// live != nil it also relays part deltas as they arrive; either way the
// stored transcript is reconciled when the agent loop idles (the feed can
// drop late frames).
func (p *PhanthyBridge) runOnce(ctx context.Context, sid, model, prompt string, live func(kind, text string)) (text, reasoning string, usage types.Usage, failed string, err error) {
	// Subscribe before sending so no first token is missed.
	var (
		evCtx    context.Context
		cancelEv context.CancelFunc
		events   chan phanthyEvent
		liveDone chan struct{}
	)
	if live != nil {
		evCtx, cancelEv = context.WithCancel(ctx)
		events = make(chan phanthyEvent, 256)
		liveDone = make(chan struct{})
		go func() {
			defer close(liveDone)
			defer close(events)
			_ = p.eventStream(evCtx, func(ev phanthyEvent) {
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

	// The message endpoint takes the parts array plus the provider/model
	// pair; the model rides on the message body, not the session.
	if err := p.callJSON(ctx, http.MethodPost, "/session/"+sid+"/message",
		map[string]any{
			"parts": []map[string]string{{"type": "text", "text": prompt}},
			"model": map[string]string{"providerID": "phanthy", "modelID": model},
		}, nil); err != nil {
		return "", "", usage, "", err
	}
	// /session/{id}/wait would block until the agent loop idles, but on the
	// phanthy fork it answers 500 even when the turn already finished, so the
	// wait is best-effort: a failed wait must not fail an otherwise complete
	// turn, the transcript read below is the source of truth.
	waitFor := func() error {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/session/"+sid+"/wait", nil)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", p.authHeader())
		resp, err := p.http.Do(req)
		if err != nil {
			return fmt.Errorf("phanthy wait unreachable: %w", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return nil
		}
		if resp.StatusCode != http.StatusInternalServerError {
			return ClassifyHTTPError(resp, b)
		}
		return nil
	}

	var waitErr error
	if live == nil {
		waitErr = waitFor()
	} else {
		waitErr = p.drainWhileWaiting(events, waitFor, func(ev phanthyEvent) {
			switch ev.Type {
			case "message.part.updated", "message.part.delta":
				var pt phanthyPart
				if json.Unmarshal(ev.Properties.Part, &pt) != nil {
					return
				}
				switch pt.Type {
				case "text":
					if pt.Text != "" {
						live("text", pt.Text)
					}
				case "reasoning":
					if pt.Text != "" {
						live("reasoning", pt.Text)
					}
				}
			case "message.updated":
				if ev.Properties.Status.Type == "error" {
					failed = "upstream reported an error"
				}
			}
		})
	}

	// Reconcile with the stored transcript (also covers the non-live path).
	msgs, readErr := p.readMessages(ctx, sid)
	if readErr != nil && waitErr == nil {
		waitErr = readErr
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if m.Info.Role != "assistant" {
			continue
		}
		for _, pt := range m.Parts {
			switch pt.Type {
			case "text":
				if pt.Text != "" {
					if text != "" {
						text += "\n\n"
					}
					text += pt.Text
				}
			case "reasoning":
				if pt.Text != "" {
					if reasoning != "" {
						reasoning += "\n\n"
					}
					reasoning += pt.Text
				}
			}
			if pt.State.Error != nil && pt.State.Error.Message != "" {
				failed = pt.State.Error.Message
			}
		}
		if m.Info.Error != nil && m.Info.Error.Message != "" {
			failed = m.Info.Error.Message
		}
		if m.Info.Finish == "error" && failed == "" {
			failed = "assistant turn ended with an error"
		}
		usage.PromptTokens += m.Info.Tokens.Input
		usage.CompletionTokens += m.Info.Tokens.Output
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if failed == "" && text == "" {
		// Nothing arrived at all: treat as a failure so the gateway fails
		// over instead of answering with empty content.
		failed = "no assistant text received"
	}
	return text, reasoning, usage, failed, waitErr
}

// drainWhileWaiting runs the wait and the event feed in parallel: the wait
// goroutine signals completion while the main loop keeps relaying part
// deltas, draining whatever is still queued before returning.
func (p *PhanthyBridge) drainWhileWaiting(events <-chan phanthyEvent, wait func() error, live func(phanthyEvent)) error {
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

func (p *PhanthyBridge) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	// Build a session; the model is picked per message, so the session
	// itself only carries the working directory.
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
		"model": map[string]string{"providerID": "phanthy", "id": model},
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
		raw, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return emit(raw)
	}

	if !req.Stream {
		text, _, usage, failed, err := p.runOnce(ctx, sid, model, b.String(), nil)
		if err != nil {
			return err
		}
		if failed != "" {
			return fmt.Errorf("phanthy agent: %s", failed)
		}
		// An empty completion is not a valid answer: Phanthy returns one when
		// upstream rate-limits. Failing over to another account is better than
		// passing an empty content: "" back to the caller.
		if strings.TrimSpace(text) == "" {
			return fmt.Errorf("phanthy agent: empty response from upstream (likely rate limited)")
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

	var emitErr error
	var sentEmitted strings.Builder
	onDelta := func(kind, text string) {
		if emitErr != nil {
			return
		}
		if kind == "text" {
			sentEmitted.WriteString(text)
		}
		if kind == "reasoning" {
			emitErr = chunk(types.Delta{ReasoningContent: text}, "", false, nil)
			return
		}
		emitErr = chunk(types.Delta{Content: text}, "", false, nil)
	}
	text, _, usage, failed, err := p.runOnce(ctx, sid, model, b.String(), onDelta)
	if err != nil {
		return err
	}
	if failed != "" {
		return fmt.Errorf("phanthy agent: %s", failed)
	}
	if emitErr != nil {
		return emitErr
	}
	// If the feed never yielded deltas (event types differ), fall back to the
	// reconciled text so the caller still gets the answer. Already-emitted
	// text is trimmed from the front so the fallback doesn't repeat it.
	if text != "" {
		emitted := sentEmitted.String()
		if strings.HasPrefix(text, emitted) {
			text = strings.TrimPrefix(text, emitted)
		}
		if text != "" && emitErr == nil {
			emitErr = chunk(types.Delta{Content: text}, "", false, nil)
		}
	}
	if emitErr != nil {
		return emitErr
	}
	if emitErr == nil {
		emitErr = chunk(types.Delta{}, "stop", true, &usage)
	}
	if emitErr == nil {
		emitErr = emit([]byte("[DONE]"))
	}
	return emitErr
}
