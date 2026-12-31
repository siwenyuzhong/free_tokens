package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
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

// FreeCodeBridge routes chats through the local FreeCode service
// (`freecode serve`, an opencode fork shipped as FreeCode.app). FreeCode's
// free models reject third-party HTTP clients the same way opencode's do,
// so the reliable path is letting FreeCode's own service make the upstream
// call through its local session API.
//
// The local service speaks an opencode-flavoured protocol with a few
// renamed pieces:
//   - auth: Basic `opencode:<ts>.<hmac>` — identical construction
//     (HMAC-SHA256 of "opencode-session-v1"), password is the one the
//     serve process printed at startup (server password)
//   - models: GET /api/model, provider `opencode` entries are the free ones
//   - prompt: POST /api/session/{id}/prompt with {"text": "..."} (opencode's
//     message route is 404 here; prompt takes a bare text field)
//   - wait: FreeCode has no /wait route — completion is detected by polling
//     GET /api/session/{id}/message until the newest message is an assistant
//     turn (or an idle message carrying an outcome)
//   - messages: GET /api/session/{id}/message, same shape as opencode's
//     (data[] with type/content/error/outcome), so parsing is shared
type FreeCodeBridgeConfig struct {
	ID         string            `json:"id"`
	Endpoint   string            `json:"endpoint"`    // freecode serve address, e.g. http://127.0.0.1:51102
	Password   string            `json:"password"`    // server password printed by the serve process
	ServiceDir string            `json:"service_dir"` // fallback: dir holding service.json (default ~/.config/freecode)
	ModelMap   map[string]string `json:"model_map"`
	Directory  string            `json:"directory"` // session working directory
}

type FreeCodeBridge struct {
	cfg  FreeCodeBridgeConfig
	http *http.Client

	mu       sync.Mutex
	endpoint string
	password string
	spawned  *spawnedServe // serve we spawned ourselves; nil when we probed an existing one

	// bootMu serialises serve boot/replacement so concurrent requests never
	// spawn competing serves on the same port or kill each other's process.
	bootMu sync.Mutex
}

// spawnedServe is the serve process this bridge started. Its Wait goroutine
// owns reaping and closes done. Stop may only signal while done is open:
// until Wait returns the child is unreaped, so the kernel cannot hand its
// pid to another process — signalling by handle is safe.
type spawnedServe struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func NewFreeCodeBridge(cfg FreeCodeBridgeConfig) *FreeCodeBridge {
	return &FreeCodeBridge{cfg: cfg, http: &http.Client{Timeout: 45 * time.Second}}
}

func (p *FreeCodeBridge) ID() string   { return p.cfg.ID }
func (p *FreeCodeBridge) Kind() string { return "freecode" }

// Stop terminates the serve we spawned, if any. Called at gateway shutdown
// so the subprocess does not outlive the gateway as an orphan. A serve we
// did not spawn (probe succeeded at startup) is left alone.
//
// Signal safety: we never signal a bare pid. The child is kept unreaped
// (its Wait runs in spawnedServe's goroutine), so while done is open the
// pid still belongs to our child — the kernel cannot reuse it until Wait
// returns. If the child already exited, done is closed and Stop does
// nothing at all.
func (p *FreeCodeBridge) Stop() {
	p.mu.Lock()
	s := p.spawned
	p.mu.Unlock()
	if s == nil {
		return // never spawned: leave whatever serves the endpoint alone
	}
	select {
	case <-s.done:
		return // exited and reaped: never touch its pid again
	default:
	}
	pid := s.cmd.Process.Pid
	if err := s.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		log.Printf("freecode stop: signal spawned serve %d: %v", pid, err)
		return
	}
	select {
	case <-s.done:
		log.Printf("freecode stop: spawned serve %d exited", pid)
	case <-time.After(5 * time.Second):
		_ = s.cmd.Process.Kill()
		log.Printf("freecode stop: spawned serve %d ignored SIGTERM, killed", pid)
	}
}

func (p *FreeCodeBridge) serviceDir() string {
	if p.cfg.ServiceDir != "" {
		return p.cfg.ServiceDir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".config/freecode"
	}
	return filepath.Join(home, ".config", "freecode")
}

// loadService resolves the service address/credentials. The config's
// endpoint+password is the primary source; service.json is only a fallback
// for setups that write one.
func (p *FreeCodeBridge) loadService() error {
	if p.cfg.Endpoint != "" {
		p.mu.Lock()
		p.endpoint = strings.TrimRight(p.cfg.Endpoint, "/")
		p.password = p.cfg.Password
		p.mu.Unlock()
		return nil
	}
	b, err := os.ReadFile(filepath.Join(p.serviceDir(), "service.json"))
	if err != nil {
		return fmt.Errorf("freecode service.json unreadable (is `freecode serve` running?): %w", err)
	}
	var s struct {
		Port     int    `json:"port"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("parse freecode service.json: %w", err)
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

func (p *FreeCodeBridge) authHeader() string {
	p.mu.Lock()
	pw := p.password
	p.mu.Unlock()
	return "Basic " + base64.StdEncoding.EncodeToString([]byte("opencode:"+authToken(pw, time.Now())))
}

func (p *FreeCodeBridge) mapModel(m string) string {
	if real, ok := p.cfg.ModelMap[m]; ok {
		return real
	}
	return m
}

// callJSON performs one service API call, retrying once on 401 (service
// restarted with fresh credentials).
func (p *FreeCodeBridge) callJSON(ctx context.Context, method, path string, body any, out any) error {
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
		// Bound every individual RPC: a hung serve must fail this request only,
		// never pin a gateway goroutine indefinitely.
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
			// Nothing was listening: try to boot the app's serve
			// ourselves, then retry once with the fresh credentials.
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
			return fmt.Errorf("freecode service unreachable (start freecode serve first): %w", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		cancel()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			// The serve on the port may be the app's own instance with a
			// fresh random password. Reload credentials and retry first;
			// only replace a serve we spawned ourselves as a last resort.
			p.mu.Lock()
			p.password = ""
			p.mu.Unlock()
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

// ensureEndpoint loads the service credentials if a previous call has not.
func (p *FreeCodeBridge) ensureEndpoint() error {
	p.mu.Lock()
	ready := p.endpoint != ""
	p.mu.Unlock()
	if ready {
		return nil
	}
	return p.loadService()
}

// spawnServe boots the FreeCode desktop app's own serve in TCP mode when
// nothing is listening on the configured endpoint. The app runs its serve
// over stdio for its own UI, so the free models need a TCP instance — this
// starts one that inherits the app's login state (XDG_DATA_HOME) and
// reads the random server password off stdout. Idempotent: a second call
// while the probe succeeds is a no-op.
func (p *FreeCodeBridge) spawnServe() error {
	p.bootMu.Lock()
	defer p.bootMu.Unlock()
	return p.spawnServeLocked()
}

func (p *FreeCodeBridge) spawnServeLocked() error {
	p.mu.Lock()
	endpoint := p.endpoint
	p.mu.Unlock()
	if endpoint == "" {
		return p.loadService()
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Port() == "" {
		return fmt.Errorf("freecode endpoint %q has no port to probe", endpoint)
	}
	addr := "127.0.0.1:" + u.Port()
	if probe(addr) {
		return nil // something already serves there; config creds apply
	}
	bin := "/Applications/FreeCode.app/Contents/Resources/freecode"
	if _, err := os.Stat(bin); err != nil {
		return fmt.Errorf("freecode serve not found at %s", bin)
	}
	cmd := exec.Command(bin, "serve", "--hostname=127.0.0.1", "--port="+u.Port())
	home, _ := os.UserHomeDir()
	env := append(os.Environ(),
		"XDG_DATA_HOME="+filepath.Join(home, "Library", "Application Support", "cc.freewriting.freecode.desktop", "core"),
	)
	cmd.Env = env
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("freecode serve stdout pipe: %w", err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start freecode serve: %w", err)
	}
	// Hand reaping to a goroutine and keep the child unreaped for the rest
	// of its life — Stop's signal-safety depends on it.
	s := &spawnedServe{cmd: cmd, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(s.done)
	}()
	// Wait for the password line ("server password <hex>") — the serve
	// prints it right after the listening line. Bounded so a silent
	// failure cannot hang the caller forever.
	// Stream stdout line by line instead of buffering all output in memory;
	// a long-lived serve can log continuously after printing the password.
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-s.done:
				return
			}
		}
		close(lines)
	}()
	pw := ""
	deadline := time.After(10 * time.Second)
	for pw == "" {
		select {
		case line, ok := <-lines:
			if !ok {
				_ = cmd.Process.Kill()
				return fmt.Errorf("freecode serve exited before printing password")
			}
			if strings.Contains(line, "server password ") {
				pw = strings.TrimSpace(strings.TrimPrefix(line[strings.Index(line, "server password "):], "server password "))
			}
		case <-s.done:
			return fmt.Errorf("freecode serve exited before printing password")
		case <-deadline:
			// The spawn we are giving up on is ours: reap it instead of
			// leaking an orphan nobody tracks.
			_ = cmd.Process.Kill()
			return fmt.Errorf("freecode serve started but printed no password")
		}
	}
	p.mu.Lock()
	p.password = pw
	p.spawned = s
	p.mu.Unlock()
	return nil
}

// replaceServe swaps the listener on the configured port for one this
// bridge owns: kills whatever holds the port (the app's own serve with a
// random password, or an older boot of ours) and spawns a fresh serve
// whose password we capture. Used when a call comes back 401 — the
// config password cannot work against a serve we did not start.
func (p *FreeCodeBridge) replaceServe() error {
	p.bootMu.Lock()
	defer p.bootMu.Unlock()
	p.mu.Lock()
	endpoint := p.endpoint
	spawned := p.spawned
	p.mu.Unlock()
	if endpoint == "" {
		return p.loadService()
	}
	u, err := url.Parse(endpoint)
	if err != nil || u.Port() == "" {
		return fmt.Errorf("freecode endpoint %q has no port to replace", p.endpoint)
	}
	// Only terminate a serve we created ourselves. Killing an arbitrary
	// listener on this port can take down the FreeCode desktop app's own
	// serve, leaving neither side working.
	if spawned != nil {
		select {
		case <-spawned.done:
		default:
			_ = spawned.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-spawned.done:
			case <-time.After(2 * time.Second):
				_ = spawned.cmd.Process.Kill()
			}
		}
		p.mu.Lock()
		p.spawned = nil
		p.mu.Unlock()
	}
	return p.spawnServeLocked()
}

// probe checks whether something listens on addr.
func probe(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// stdoutMatching returns the first buffered stdout line containing sub,
// consumed as it scans. Used to read the serve's password line.
func stdoutMatching(buf *bytes.Buffer, sub string) string {
	for {
		line, err := buf.ReadString('\n')
		if err != nil && line == "" {
			return ""
		}
		if strings.Contains(line, sub) {
			return line
		}
		if err != nil {
			return ""
		}
	}
}

func (p *FreeCodeBridge) Models(ctx context.Context, acc *Account) ([]string, error) {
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
		// The serve may have died since startup; try booting our own
		// before giving up (spawnServe is a no-op if a listener exists).
		if serr := p.spawnServe(); serr == nil {
			if err2 := p.callJSON(ctx, http.MethodGet, "/api/model", nil, &out); err2 == nil {
				err = nil
			}
		}
		if err != nil {
			return nil, err
		}
	}
	var ids []string
	for _, m := range out.Data {
		if m.ProviderID == "opencode" {
			ids = append(ids, m.ID)
		}
	}
	return ids, nil
}

// prompt is FreeCode's send route: {"text": "..."} queues a user turn.
func (p *FreeCodeBridge) promptSession(ctx context.Context, sid, text string) error {
	return p.callJSON(ctx, http.MethodPost, "/api/session/"+sid+"/prompt",
		map[string]string{"text": text}, nil)
}

// waitSession polls messages until the agent settles: the newest message is
// an assistant turn or an idle message. FreeCode dropped opencode's /wait
// route, so polling is the completion signal. live, when non-nil, is fed the
// service's event stream in parallel so streaming callers see deltas while
// the poll loop runs; the feed ends with the caller's context.
func (p *FreeCodeBridge) waitSession(ctx context.Context, sid string, poll time.Duration, live func(serviceEvent)) ([]message, error) {
	if live != nil {
		go func() { _ = p.eventStream(ctx, live) }()
	}
	deadline := time.Now().Add(20 * time.Minute)
	var last []message
	retries := 0
	for {
		msgs, err := p.readMessages(ctx, sid)
		if err != nil {
			// A cancelled client is a real cancellation; anything
			// else (a dropped poll while the agent is still working,
			// a serve restart) is transient — keep waiting, the way
			// the app's own UI does, instead of failing the whole run.
			if ctx.Err() != nil {
				return last, err
			}
			if retries >= 30 {
				return last, err
			}
			retries++
			select {
			case <-ctx.Done():
				return last, ctx.Err()
			case <-time.After(poll):
			}
			continue
		}
		retries = 0
		if len(msgs) == 0 {
			return nil, fmt.Errorf("session produced no messages")
		}
		last = msgs
		if settled(msgs) {
			return last, nil
		}
		if time.Now().After(deadline) {
			return last, nil // let readMessages report whatever it has
		}
		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(poll):
		}
	}
}

// settled reports whether the session's newest message ends the run:
// an assistant turn, or an idle message whose outcome is known.
// FreeCode lists messages newest first, so the newest is element 0.
func settled(msgs []message) bool {
	last := msgs[0]
	if last.Type == "assistant" || last.Type == "idle" {
		if last.Type == "idle" && last.Outcome != "" && last.Outcome != "succeeded" {
			return true
		}
		if last.Type == "idle" && last.Outcome == "" {
			return false // run still going
		}
		return true
	}
	return false
}

// readMessages pulls every message of a session; FreeCode lists newest
// first, matching opencode's shape.
func (p *FreeCodeBridge) readMessages(ctx context.Context, sid string) ([]message, error) {
	var out struct {
		Data []message `json:"data"`
	}
	if err := p.callJSON(ctx, http.MethodGet, "/api/session/"+sid+"/message", nil, &out); err != nil {
		return nil, err
	}
	return out.Data, nil
}

// runOnce sends one prompt, waits for the agent to settle, and folds the
// messages into text + tool trace + usage. live, when non-nil, receives every
// service event as it happens (streaming path); the feed is driven inside
// waitSession, so polling and live deltas share one loop.
func (p *FreeCodeBridge) runOnce(ctx context.Context, sid, prompt string, live func(serviceEvent)) (*bridgeResult, error) {
	if err := p.promptSession(ctx, sid, prompt); err != nil {
		return nil, err
	}
	msgs, err := p.waitSession(ctx, sid, 2*time.Second, live)
	if err != nil {
		return nil, err
	}
	// FreeCode lists messages newest first; the trace has to read in the
	// order things happened.
	sort.SliceStable(msgs, func(i, j int) bool { return msgs[i].Time.Created < msgs[j].Time.Created })

	var res bridgeResult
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
		// The tool already ran inside FreeCode by the time the session
		// settles — replaying it as a tool_call would ask the caller's agent
		// loop to run the same side effect a second time, so the trace
		// goes back as text instead.
		res.trace.WriteString(describeTool(t.part))
	}
	res.usage.TotalTokens = res.usage.PromptTokens + res.usage.CompletionTokens
	return &res, nil
}

// ChatStream implements Provider; FreeCode sessions are single-shot agent runs,
// so a conversation folds into one prompt and one result.
func (p *FreeCodeBridge) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	model := p.mapModel(req.Model)
	turns := req.Messages
	prompt := ""
	if n := len(turns); n > 0 && turns[n-1].Role == "user" {
		prompt = contentText(turns[n-1].Content)
		turns = turns[:n-1]
	}
	if strings.TrimSpace(prompt) == "" {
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

	if !req.Stream {
		res, err := p.runOnce(ctx, sid, b.String(), nil)
		if err != nil {
			return err
		}
		if res.failed != "" && res.text.Len() == 0 && res.trace.Len() == 0 {
			return fmt.Errorf("freecode agent: %s", res.failed)
		}
		finalText := res.text.String()
		if res.trace.Len() > 0 {
			if finalText != "" {
				finalText = finalText + "\n\n"
			}
			finalText += "Executed inside FreeCode:\n\n" + strings.TrimSpace(res.trace.String())
		}
		content, _ := json.Marshal(finalText)
		resp := types.ChatResponse{
			ID: id, Object: "chat.completion", Created: createdTs, Model: req.Model,
			Choices: []types.Choice{{Index: 0, FinishReason: "stop", Message: types.Message{Role: "assistant", Content: content}}},
			Usage:   &res.usage,
		}
		if bb, err := json.Marshal(resp); err != nil {
			return err
		} else if err := emit(bb); err != nil {
			return err
		}
		return emit([]byte("[DONE]"))
	}

	// Streaming: the service reports tokens and tools as they happen, so the
	// caller sees the run instead of a blank wait followed by one blob. What was
	// already sent live is tracked so the final messages do not repeat it.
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
		bb, err := json.Marshal(c)
		if err != nil {
			return err
		}
		return emit(bb)
	}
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
			if ev.Data.ID != "" {
				toolNames[ev.Data.ID] = ev.Data.Name
			}
		case "session.tool.called":
			// The tool runs inside FreeCode, so this is progress the caller can
			// follow — not a tool_call it should execute again. It goes down the
			// reasoning channel, not the content one.
			name := toolNames[ev.Data.ID]
			if name == "" {
				name = "tool"
			}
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
		return fmt.Errorf("freecode agent: %s", res.failed)
	}

	// The live feed already carried the prose. Re-sending it from the stored
	// messages duplicates the answer — only a run that produced no live text
	// at all needs the stored copy.
	if sentText.Len() == 0 {
		if rest := strings.TrimSpace(res.text.String()); rest != "" {
			if err := chunk(types.Delta{Content: rest}, "", false, nil); err != nil {
				return err
			}
		}
	}
	if res.trace.Len() > 0 {
		if err := chunk(types.Delta{ReasoningContent: "Executed inside FreeCode:\n\n" + strings.TrimSpace(res.trace.String())}, "", false, nil); err != nil {
			return err
		}
	}
	return chunk(types.Delta{}, "stop", true, &res.usage)
}

// eventStream reads the service's event feed and hands each frame to fn.
// FreeCode's /api/event speaks SSE like opencode's.
func (p *FreeCodeBridge) eventStream(ctx context.Context, fn func(serviceEvent)) error {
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
		return fmt.Errorf("freecode event stream unreachable: %w", err)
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
		var ev serviceEvent
		if err := json.Unmarshal([]byte(body), &ev); err != nil {
			continue
		}
		fn(ev)
	}
}

// drainEvents is gone: runOnce drains the feed itself.
