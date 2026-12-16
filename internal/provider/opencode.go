package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"freetokens/internal/types"
)

// OpenCodeBridge routes chats through the local official opencode service
// (opencode serve --service). OpenCode's free models reject third-party
// HTTP clients at the edge, so the only reliable path is letting the
// official client make the upstream call itself via its session API.
type OpenCodeBridgeConfig struct {
	ID         string            `json:"id"`
	ServiceDir string            `json:"service_dir"` // dir holding service.json; default ~/.config/opencode
	ModelMap   map[string]string `json:"model_map"`
	Directory  string            `json:"directory"` // session working directory; default service cwd
}

type OpenCodeBridge struct {
	cfg  OpenCodeBridgeConfig
	http *http.Client

	mu       sync.Mutex
	endpoint string // http://127.0.0.1:<port>
	password string
}

func NewOpenCodeBridge(cfg OpenCodeBridgeConfig) *OpenCodeBridge {
	return &OpenCodeBridge{cfg: cfg, http: &http.Client{Timeout: 0}}
}

func (p *OpenCodeBridge) ID() string   { return p.cfg.ID }
func (p *OpenCodeBridge) Kind() string { return "opencode" }

func (p *OpenCodeBridge) serviceDir() string {
	if p.cfg.ServiceDir != "" {
		return p.cfg.ServiceDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".config/opencode"
	}
	return filepath.Join(home, ".config", "opencode")
}

// loadService reads the local service descriptor; the port/password rotate
// whenever the opencode service restarts.
func (p *OpenCodeBridge) loadService() error {
	b, err := os.ReadFile(filepath.Join(p.serviceDir(), "service.json"))
	if err != nil {
		return fmt.Errorf("opencode service.json unreadable (is opencode running?): %w", err)
	}
	var s struct {
		Port     int    `json:"port"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("parse service.json: %w", err)
	}
	if s.Port == 0 || s.Password == "" {
		return fmt.Errorf("service.json missing port/password")
	}
	p.mu.Lock()
	p.endpoint = fmt.Sprintf("http://127.0.0.1:%d", s.Port)
	p.password = s.Password
	p.mu.Unlock()
	return nil
}

// authToken mirrors opencode's local service auth:
// token = "<expiry-epoch>.<base64url(HMAC(HMAC(pw, domain), ts))>",
// sent as Basic auth with username "opencode".
func authToken(password string, now time.Time) string {
	ts := strconv.FormatInt(now.Unix()+30*24*3600, 10)
	k1 := hmac.New(sha256.New, []byte(password))
	k1.Write([]byte("opencode-session-v1"))
	k2 := hmac.New(sha256.New, k1.Sum(nil))
	k2.Write([]byte(ts))
	return ts + "." + base64.RawURLEncoding.EncodeToString(k2.Sum(nil))
}

func (p *OpenCodeBridge) authHeader() string {
	p.mu.Lock()
	pw := p.password
	p.mu.Unlock()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+authToken(pw, time.Now())))
}

func (p *OpenCodeBridge) mapModel(m string) string {
	if real, ok := p.cfg.ModelMap[m]; ok {
		return real
	}
	return m
}

// callJSON performs one service API call, reloading service.json and
// retrying once on 401 (service restarted with fresh credentials).
func (p *OpenCodeBridge) callJSON(ctx context.Context, method, path string, body any, out any) error {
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
			return fmt.Errorf("opencode service unreachable (start opencode first): %w", err)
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
				return fmt.Errorf("parse service response: %w", err)
			}
		}
		return nil
	}
}

func (p *OpenCodeBridge) Models(ctx context.Context, acc *Account) ([]string, error) {
	if len(p.cfg.ModelMap) > 0 {
		ids := make([]string, 0, len(p.cfg.ModelMap))
		for alias := range p.cfg.ModelMap {
			ids = append(ids, alias)
		}
		return ids, nil
	}
	var out struct {
		Data []struct {
			ID         string `json:"id"`
			ProviderID string `json:"providerID"`
		} `json:"data"`
	}
	if err := p.callJSON(ctx, http.MethodGet, "/api/model", nil, &out); err != nil {
		return nil, err
	}
	var ids []string
	for _, m := range out.Data {
		if m.ProviderID == "opencode" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		var b strings.Builder
		for _, pt := range parts {
			if pt.Type == "text" && pt.Text != "" {
				if b.Len() > 0 {
					b.WriteString("\n")
				}
				b.WriteString(pt.Text)
			}
		}
		return b.String()
	}
	return string(raw)
}

// agentRules is the permission set every bridged session gets. The wildcard
// deny has to come first: opencode resolves the last matching rule, so the
// allows below it are what survives. Everything the copher agent loop relies
// on (reading, editing, running commands) is kept; anything that would let
// the model reach outside the task — subagents, MCP, web, automations — is not.
var agentRules = []map[string]string{
	{"action": "*", "resource": "*", "effect": "deny"},
	{"action": "read", "resource": "*", "effect": "allow"},
	{"action": "glob", "resource": "*", "effect": "allow"},
	{"action": "grep", "resource": "*", "effect": "allow"},
	{"action": "edit", "resource": "*", "effect": "allow"},
	{"action": "write", "resource": "*", "effect": "allow"},
	{"action": "shell", "resource": "*", "effect": "allow"},
	{"action": "webfetch", "resource": "*", "effect": "allow"},
	// read/edit/write refuse any path outside the session's working directory
	// unless this is granted first — without it every absolute path in a
	// request comes back as "Permission denied: external_directory".
	{"action": "external_directory", "resource": "*", "effect": "allow"},
}

// bridgePrompt frames the transcript for opencode's agent. Without this the
// model answers the last user turn in prose and stops; the tool catalog it
// actually has belongs to opencode, not to the caller, so the instruction
// below has to say so explicitly.
const bridgePrompt = `You are running as the execution backend for another coding agent. That agent has already decided what to do and is relaying a conversation with you.

Use your own tools (read, glob, grep, edit, write, shell, webfetch) to actually carry out the request. Do not describe what you would do — do it, then report what you actually observed. Work inside the session's working directory unless the request names another path.

`

// toolContent is one piece of a tool's output: inline text, or a file the
// tool wrote or read (opencode answers with either).
type toolContent struct {
	Type string `json:"type"` // text | file
	Text string `json:"text"`
	URI  string `json:"uri"`
	Mime string `json:"mime"`
	Name string `json:"name"`
}

// part is one block of an assistant message: prose, reasoning, or a tool call.
type part struct {
	Type  string `json:"type"`
	Text  string `json:"text"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	State struct {
		Status  string          `json:"status"` // streaming | running | completed | error
		Input   json.RawMessage `json:"input"`
		Content []toolContent   `json:"content"`
		// A failed tool carries no content at all — the reason lives here.
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"state"`
	Time struct {
		Created   int64 `json:"created"`
		Completed int64 `json:"completed"`
	} `json:"time"`
}

// message is one entry of GET /api/session/{id}/message. Only the fields the
// bridge maps to OpenAI shapes are declared; opencode adds more over time and
// the decoder ignores them.
type message struct {
	Type    string  `json:"type"` // user | assistant | idle | ...
	Outcome string  `json:"outcome"`
	Finish  string  `json:"finish"`
	Cost    float64 `json:"cost"`
	Tokens  struct {
		Input  int `json:"input"`
		Output int `json:"output"`
	} `json:"tokens"`
	Content []part `json:"content"`
	// The user-message shape carries its text at top level.
	Text string `json:"text"`
	// An assistant message whose run failed says why here.
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	Time struct {
		Created int64 `json:"created"`
	} `json:"time"`
}

// bridgeResult is what one prompt round produced.
type bridgeResult struct {
	text   strings.Builder
	trace  strings.Builder // tools opencode ran, rendered for the caller to read
	usage  types.Usage
	failed string // non-empty when the run reported a failure
}

// serviceEvent is one frame of GET /api/event. Every event names the session
// it belongs to in data.sessionID, which is what makes filtering possible
// when several sessions run at once.
type serviceEvent struct {
	Type string `json:"type"`
	Data struct {
		SessionID          string          `json:"sessionID"`
		AssistantMessageID string          `json:"assistantMessageID"`
		Delta              string          `json:"delta"`
		Text               string          `json:"text"`
		ID                 string          `json:"id"`
		Name               string          `json:"name"`
		Input              json.RawMessage `json:"input"`
		Content            []toolContent   `json:"content"`
		Error              *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"data"`
}

// eventStream reads the service's event feed and hands each event to fn. It is
// a long-lived connection: the service never ends it on its own, so the caller
// cancels through ctx. fn is called from this goroutine, on the order the
// events actually happened.
func (p *OpenCodeBridge) eventStream(ctx context.Context, fn func(serviceEvent)) error {
	if err := p.ensureEndpoint(); err != nil {
		return err
	}
	p.mu.Lock()
	url := p.endpoint + "/api/event"
	p.mu.Unlock()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", p.authHeader())
	resp, err := p.http.Do(req)
	if err != nil {
		return fmt.Errorf("opencode event stream unreachable: %w", err)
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
			continue // blank separator, "event:" name, "id:" — all redundant here
		}
		body := strings.TrimSpace(line[len("data:"):])
		if body == "" {
			continue
		}
		var ev serviceEvent
		if err := json.Unmarshal([]byte(body), &ev); err != nil {
			continue // an unparseable frame is not worth killing the feed over
		}
		fn(ev)
	}
}

// ensureEndpoint loads the service credentials if a previous call has not.
func (p *OpenCodeBridge) ensureEndpoint() error {
	p.mu.Lock()
	ready := p.endpoint != ""
	p.mu.Unlock()
	if ready {
		return nil
	}
	return p.loadService()
}

// readMessages pulls every message of a session, oldest first as written.
func (p *OpenCodeBridge) readMessages(ctx context.Context, sid string) ([]message, error) {
	var out struct {
		Data []message `json:"data"`
	}
	if err := p.callJSON(ctx, http.MethodGet, "/api/session/"+sid+"/message", nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// conversation renders the earlier turns of a chat request as plain text. The
// current prompt is left out: it goes to opencode as the prompt that starts
// the run, not as history.
func conversation(msgs []types.Message) string {
	var b strings.Builder
	for i, m := range msgs {
		if i == len(msgs)-1 && m.Role == "user" {
			break
		}
		text := contentText(m.Content)
		switch m.Role {
		case "system":
			// Folded into the preamble by ChatStream instead.
		case "user":
			b.WriteString("User: " + text + "\n\n")
		case "assistant":
			if text != "" {
				b.WriteString("Assistant: " + text + "\n\n")
			}
		case "tool":
			b.WriteString("Tool result: " + text + "\n\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// systemText joins every system message, which carries the caller's standing
// instructions for the model.
func systemText(msgs []types.Message) string {
	var b strings.Builder
	for _, m := range msgs {
		if m.Role != "system" {
			continue
		}
		if text := contentText(m.Content); text != "" {
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString(text)
		}
	}
	return b.String()
}

// runOnce drives one prompt through the official agent and waits for it to
// stop, returning everything it did in OpenAI shapes. live, when non-nil, is
// called from this goroutine with each progress event as the service reports
// it, so the caller can stream it out instead of showing nothing until the run
// finishes. It must not be called from the reader goroutine: the caller's emit
// writes to an http.ResponseWriter, which is not safe for concurrent use.
func (p *OpenCodeBridge) runOnce(ctx context.Context, sid, prompt string, live func(serviceEvent)) (*bridgeResult, error) {
	// The event feed is subscribed before the prompt so no first token can be
	// missed between "accepted" and the connection being up.
	var (
		evCtx    context.Context
		cancelEv context.CancelFunc
		events   chan serviceEvent
		liveDone chan struct{}
	)
	if live != nil {
		evCtx, cancelEv = context.WithCancel(ctx)
		events = make(chan serviceEvent, 256)
		liveDone = make(chan struct{})
		go func() {
			defer close(liveDone)
			defer close(events)
			// A feed that dies mid-run loses the live view but not the result:
			// the messages read at the end still carry everything. Only a
			// caller cancellation ends it early.
			_ = p.eventStream(evCtx, func(ev serviceEvent) {
				if ev.Data.SessionID != sid {
					return
				}
				select {
				case events <- ev:
				case <-evCtx.Done():
				}
			})
		}()
		// Stop the feed and drain it before returning, so no event can reach the
		// caller after the response has been finished.
		defer func() {
			cancelEv()
			<-liveDone // reader gone, so events is closed
			for range events {
			}
		}()
	}

	if err := p.callJSON(ctx, http.MethodPost, "/api/session/"+sid+"/prompt",
		map[string]any{"text": prompt}, nil); err != nil {
		return nil, err
	}
	// The prompt call returns as soon as the message is queued, so waiting is
	// what turns "accepted" into "finished". A failure here is reported as a
	// run failure below rather than an RPC error: the messages still hold
	// whatever the agent managed to do.
	// wait returns only when the agent stops, which can take minutes. Live events
	// are drained while it blocks, otherwise the feed would stall on a full
	// channel and the caller would see nothing until the end.
	waitFor := func() error {
		return p.callJSON(ctx, http.MethodPost, "/api/experimental/session/"+sid+"/wait", nil, nil)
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
			return nil, waitErr
		}
		return nil, err
	}

	// The service lists messages newest first; the trace has to read in the
	// order things happened or a caller cannot follow the run.
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].Time.Created < msgs[j].Time.Created })

	var res bridgeResult
	// Tool calls can interleave across messages, so their own timestamps decide
	// the trace order rather than whichever message happened to hold them.
	type runTool struct {
		at   int64
		part *part
	}
	var ran []runTool
	for i := range msgs {
		m := &msgs[i]
		if m.Type != "assistant" {
			if m.Type == "idle" && m.Outcome != "" && m.Outcome != "succeeded" {
				res.failed = "the run ended with outcome " + m.Outcome
			}
			continue
		}
		res.usage.PromptTokens += m.Tokens.Input
		res.usage.CompletionTokens += m.Tokens.Output
		if m.Error != nil && m.Error.Message != "" {
			res.failed = m.Error.Message
		}
		for j := range m.Content {
			c := &m.Content[j]
			switch c.Type {
			case "text":
				if c.Text != "" {
					if res.text.Len() > 0 {
						res.text.WriteString("\n\n")
					}
					res.text.WriteString(c.Text)
				}
			case "tool":
				ran = append(ran, runTool{at: c.Time.Created, part: c})
			}
		}
	}
	sort.SliceStable(ran, func(i, j int) bool { return ran[i].at < ran[j].at })
	for _, t := range ran {
		// The tool has already run inside opencode by the time the session
		// settles — polling never catches it at "streaming". Replaying it as
		// a tool_call would ask the caller's agent loop to run the same
		// side effect a second time, so the trace goes back as text instead.
		res.trace.WriteString(describeTool(t.part))
	}
	res.usage.TotalTokens = res.usage.PromptTokens + res.usage.CompletionTokens
	return &res, nil
}

// drainWhileWaiting blocks on wait() while forwarding live events to broadcast.
// Without this the feed goroutine would fill its channel during a long run and
// stop forwarding, so the caller would see everything only at the end — the
// very thing streaming is meant to avoid.
func (p *OpenCodeBridge) drainWhileWaiting(events <-chan serviceEvent, wait func() error, broadcast func(serviceEvent)) error {
	waited := make(chan error, 1)
	go func() { waited <- wait() }()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				// Feed ended before the run did. The run still has to finish, and
				// the messages read afterwards carry everything it did.
				return <-waited
			}
			broadcast(ev)
		case err := <-waited:
			return p.flushEvents(events, broadcast, err)
		}
	}
}

// flushEvents forwards whatever the feed already delivered once a run is known
// to have finished, then returns the run's error. It gives the feed a short
// grace period so the last tokens are not dropped.
func (p *OpenCodeBridge) flushEvents(events <-chan serviceEvent, broadcast func(serviceEvent), runErr error) error {
	grace := time.NewTimer(150 * time.Millisecond)
	defer grace.Stop()
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return runErr
			}
			broadcast(ev)
		case <-grace.C:
			return runErr
		}
	}
}

// describeTool renders one executed tool call as a line an agent can read:
// what ran, what it printed, and whether it failed.
func describeTool(c *part) string {
	args := "{}"
	if len(c.State.Input) > 0 {
		args = string(c.State.Input)
	}
	var out strings.Builder
	for _, part := range c.State.Content {
		if part.Type == "file" && part.Text == "" {
			// A file result is a pointer, not the bytes: say so instead of
			// printing an empty line the caller would read as "no output".
			name := part.Name
			if name == "" {
				name = part.URI
			}
			out.WriteString("[file " + part.Mime + "] " + name)
			continue
		}
		out.WriteString(part.Text)
	}
	body := strings.TrimSpace(out.String())
	switch {
	case c.State.Error != nil && c.State.Error.Message != "":
		// Saying "(no output)" here would read as a silent success and let the
		// caller believe a step that actually failed had worked.
		body = "FAILED: " + c.State.Error.Message
	case body == "":
		body = "(no output)"
	}
	return fmt.Sprintf("[%s] %s\n%s\n\n", c.Name, args, body)
}

func (p *OpenCodeBridge) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	model := p.mapModel(req.Model)

	// The current turn is the prompt that starts the run; everything before it
	// is history the agent has to be given as text, because opencode's session
	// begins empty every time.
	turns := req.Messages
	prompt := ""
	if n := len(turns); n > 0 && turns[n-1].Role == "user" {
		prompt = contentText(turns[n-1].Content)
		turns = turns[:n-1]
	}
	if strings.TrimSpace(prompt) == "" {
		// A turn with no user text left (a tool result arriving late) still has
		// to start a run, otherwise the caller's loop would wait forever.
		prompt = "(continue)"
	}

	var b strings.Builder
	b.WriteString(bridgePrompt)
	if sys := systemText(req.Messages); sys != "" {
		b.WriteString(sys)
		b.WriteString("\n\n")
	}
	if hist := conversation(turns); hist != "" {
		b.WriteString("Earlier in the conversation:\n\n")
		b.WriteString(hist)
		b.WriteString("\n\n")
	}
	b.WriteString("Current request:\n\n")
	b.WriteString(prompt)

	sessBody := map[string]any{
		"model":       map[string]string{"providerID": "opencode", "id": model},
		"title":       "freetokens",
		"permissions": agentRules,
	}
	// location is where the session's tools run; without it they run in
	// whatever directory the opencode service was started from.
	if p.cfg.Directory != "" {
		sessBody["location"] = map[string]string{"directory": p.cfg.Directory}
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := p.callJSON(ctx, http.MethodPost, "/api/session", sessBody, &created); err != nil {
		return err
	}
	sid := created.Data.ID
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = p.callJSON(cctx, http.MethodDelete, "/api/session/"+sid, nil, nil)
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
		res, err := p.runOnce(ctx, sid, b.String(), nil)
		if err != nil {
			return err
		}
		if res.failed != "" && res.text.Len() == 0 && res.trace.Len() == 0 {
			return fmt.Errorf("opencode agent: %s", res.failed)
		}
		finalText := res.text.String()
		if res.trace.Len() > 0 {
			// The caller's agent never saw these tools; without the trace it has no
			// way to tell "the file was edited" from "the model claimed it would".
			if finalText != "" {
				finalText = finalText + "\n\n"
			}
			finalText += "Executed inside opencode:\n\n" + strings.TrimSpace(res.trace.String())
		}
		content, _ := json.Marshal(finalText)
		msg := types.Message{Role: "assistant", Content: content}
		resp := types.ChatResponse{
			ID: id, Object: "chat.completion", Created: createdTs, Model: req.Model,
			Choices: []types.Choice{{Index: 0, FinishReason: "stop", Message: msg}},
			Usage:   &res.usage,
		}
		if b, err := json.Marshal(resp); err != nil {
			return err
		} else if err := emit(b); err != nil {
			return err
		}
		return emit([]byte("[DONE]"))
	}

	// Streaming: the service reports every token and every tool as it happens,
	// so the caller sees the run instead of a blank wait followed by one blob.
	// What was already sent live is tracked so the final messages do not repeat it.
	var (
		sentText  strings.Builder
		toolNames = map[string]string{}
		toolSeen  = map[string]bool{}
		emitErr   error
	)
	onEvent := func(ev serviceEvent) {
		if emitErr != nil {
			return
		}
		switch ev.Type {
		case "session.text.delta":
			if ev.Data.Delta == "" {
				return
			}
			sentText.WriteString(ev.Data.Delta)
			emitErr = chunk(types.Delta{Content: ev.Data.Delta}, "", false, nil)
		case "session.reasoning.delta":
			if ev.Data.Delta == "" {
				return
			}
			emitErr = chunk(types.Delta{ReasoningContent: ev.Data.Delta}, "", false, nil)
		case "session.tool.input.started":
			// The tool's name arrives here, not on tool.called — that event only
			// carries the id and the arguments, so the two have to be joined by id.
			if ev.Data.ID != "" {
				toolNames[ev.Data.ID] = ev.Data.Name
			}
		case "session.tool.called":
			// The tool runs inside opencode, so this is progress the caller can
			// follow — not a tool_call it should execute again. It goes down the
			// reasoning channel, not the content one: a caller's UI folds
			// reasoning into its "thinking" block, while content is the answer
			// and would print the run's bookkeeping as prose in the chat.
			name := toolNames[ev.Data.ID]
			if name == "" {
				name = "tool"
			}
			// Models do repeat an identical call (the same read issued two or
			// three times in a row). A streamed line cannot be taken back, so a
			// repeat is dropped rather than annotated — the trace at the end
			// still records every call that actually ran.
			key := name + "\x00" + string(ev.Data.Input)
			if toolSeen[key] {
				return
			}
			toolSeen[key] = true
			emitErr = chunk(types.Delta{ReasoningContent: toolProgress(name, ev.Data.Input)}, "", false, nil)
		case "session.tool.failed":
			name := toolNames[ev.Data.ID]
			if name == "" {
				name = "tool"
			}
			msg := "failed"
			if ev.Data.Error != nil && ev.Data.Error.Message != "" {
				msg = ev.Data.Error.Message
			}
			emitErr = chunk(types.Delta{ReasoningContent: fmt.Sprintf("*%s failed* — %s\n\n", name, msg)}, "", false, nil)
		}
	}

	res, err := p.runOnce(ctx, sid, b.String(), onEvent)
	if emitErr != nil {
		return emitErr
	}
	if err != nil {
		return err
	}
	if res.failed != "" && res.text.Len() == 0 && res.trace.Len() == 0 {
		return fmt.Errorf("opencode agent: %s", res.failed)
	}

	// The live feed already carried the prose. Re-sending it from the stored
	// messages duplicates the answer — they word the same run differently
	// (blank-line joining, chunk boundaries), so no line comparison can align
	// them reliably. Only a run that produced no live text at all needs the
	// stored copy, and that is the fallback below.
	if sentText.Len() == 0 {
		if rest := strings.TrimSpace(res.text.String()); rest != "" {
			if err := chunk(types.Delta{Content: rest}, "", false, nil); err != nil {
				return err
			}
		}
	}
	if res.trace.Len() > 0 {
		// Same channel as the live progress lines: the trace is what the run
		// did on its own, not part of the answer the caller is handing back.
		if err := chunk(types.Delta{ReasoningContent: "\n\nExecuted inside opencode:\n\n" + strings.TrimSpace(res.trace.String())}, "", false, nil); err != nil {
			return err
		}
	}
	if err := chunk(types.Delta{}, "stop", true, &res.usage); err != nil {
		return err
	}
	return emit([]byte("[DONE]"))
}

// toolProgress renders one tool call as a short line for the live view. The
// full arguments go to the trace at the end; showing them here would bury the
// answer under JSON the reader cannot act on. Both travel as reasoning, so the
// wording stays plain: a caller may print reasoning verbatim in a collapsed
// block, and a fence there would read as an unfinished code sample.
func toolProgress(name string, raw json.RawMessage) string {
	var args map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &args)
	}
	pick := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := args[k]; ok {
				if s, ok := v.(string); ok && s != "" {
					return s
				}
			}
		}
		return ""
	}
	var detail string
	switch name {
	case "read", "edit", "write":
		detail = pick("path", "filePath", "file")
	case "shell", "bash":
		detail = pick("command")
	default:
		detail = pick("path", "command", "pattern", "url", "query")
	}
	if len(detail) > 90 {
		detail = detail[:90] + "…"
	}
	// Leading newline: a progress line almost always follows prose that did not
	// end with one, and "*read*" glued to a sentence reads as a typo.
	// Two trailing spaces are a markdown hard break: copher renders without
	// `breaks`, so a bare newline is a soft wrap that glues the line to the
	// prose before it, while a blank line would open a full paragraph gap
	// (`.md p` has 0.65em margins) for what is only a progress note.
	if detail == "" {
		return fmt.Sprintf("  \n*%s*\n\n", name)
	}
	return fmt.Sprintf("  \n*%s* `%s`\n\n", name, detail)
}
