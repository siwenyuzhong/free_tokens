package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"freetokens/internal/types"
)

// Tabbit bridges the Tabbit Browser desktop app's web chat, which is not
// OpenAI-compatible: a turn is a run created against a room (= chat
// session), then streamed through a signed /join call carrying SSE
// envelopes. Credentials are taken from the app's own Chromium cookie
// database; the AES key lives in the macOS Keychain ("Tabbit Browser Safe
// Storage"). Reading both per call means a re-login in the browser is
// picked up without touching the freetokens config.

const (
	tabbitDefaultBase   = "https://web.tabbit.com"
	tabbitDefaultVer    = "1.24.11.0"
	tabbitSignKeyPath   = "/chat/sign-key"
	tabbitSessionsPath  = "/api/v0/chat/sessions"
	tabbitModelsPath    = "/api/v1/model_config/models"
	tabbitKeychainSvc   = "Tabbit Browser Safe Storage"
	tabbitCookieDBName  = "Cookies"
	tabbitProfileSubdir = "Tabbit Browser"
)

type TabbitConfig struct {
	ID       string            `json:"id"`
	BaseURL  string            `json:"base_url"` // default https://web.tabbit.com
	Ver      string            `json:"ver"`      // client version spoofed in x-req-ctx
	RoomID   string            `json:"room_id"`  // optional fixed chat session id
	Token    string            `json:"token"`    // optional explicit JWT (skips the cookie DB)
	ModelMap map[string]string `json:"model_map"`
	// CookieDB overrides the Chromium cookie database path; empty falls back
	// to the Tabbit Browser profile of the current OS.
	CookieDB string `json:"cookie_db"`
	// SafeStorageKey overrides the Keychain lookup (other platforms).
	SafeStorageKey string `json:"safe_storage_key"`
}

type Tabbit struct {
	cfg  TabbitConfig
	http *http.Client

	mu     sync.Mutex
	sign   string // cached /chat/sign-key value
	signer time.Time
	runMu  sync.Mutex // one active run per account, enforced client-side
}

func NewTabbit(cfg TabbitConfig) *Tabbit {
	if cfg.BaseURL == "" {
		cfg.BaseURL = tabbitDefaultBase
	}
	if cfg.Ver == "" {
		cfg.Ver = tabbitDefaultVer
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	return &Tabbit{cfg: cfg, http: &http.Client{Timeout: 0}}
}

func (p *Tabbit) ID() string   { return p.cfg.ID }
func (p *Tabbit) Kind() string { return "tabbit" }

// ---- credentials -------------------------------------------------------

// defaultTabbitCookieDB is the Chromium cookie store of the Tabbit Browser
// desktop app.
func defaultTabbitCookieDB() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", tabbitProfileSubdir, "Default", tabbitCookieDBName)
	case "windows":
		if appdata := os.Getenv("APPDATA"); appdata != "" {
			return filepath.Join(appdata, tabbitProfileSubdir, "Default", tabbitCookieDBName)
		}
	}
	return filepath.Join(home, ".config", tabbitProfileSubdir, "Default", tabbitCookieDBName)
}

// tabbitSafeStorageKey reads the AES key Chromium uses for its cookie store.
// The Keychain value is used verbatim as the PBKDF2 password — decoding it as
// base64 yields a key that decrypts nothing.
func tabbitSafeStorageKey() (string, error) {
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("no safe-storage key lookup for %s; set safe_storage_key in the provider config", runtime.GOOS)
	}
	out, err := exec.Command("security", "find-generic-password", "-s", tabbitKeychainSvc, "-w").Output()
	if err != nil {
		return "", fmt.Errorf("keychain lookup failed (%v); pass safe_storage_key in the provider config", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// pbkdf2SHA1 is RFC 2898 PBKDF2 with HMAC-SHA1, matching Chromium's
// os_crypt key derivation (1003 iterations on macOS).
func pbkdf2SHA1(password, salt []byte, iter, keyLen int) []byte {
	var out []byte
	for block := 1; len(out) < keyLen; block++ {
		mac := hmac.New(sha1.New, password)
		mac.Write(salt)
		mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		u := mac.Sum(nil)
		acc := append([]byte(nil), u...)
		for i := 1; i < iter; i++ {
			mac = hmac.New(sha1.New, password)
			mac.Write(u)
			u = mac.Sum(nil)
			for j := range acc {
				acc[j] ^= u[j]
			}
		}
		out = append(out, acc...)
	}
	return out[:keyLen]
}

// tabbitDecryptCookie unwraps one Chromium v10/v11 AES-128-CBC cookie blob.
// Chrome 130+ prefixes the plaintext with sha256(host_key).
func tabbitDecryptCookie(blob []byte, host, key string) (string, error) {
	if len(blob) < 3 {
		return "", fmt.Errorf("cookie blob too short")
	}
	iv := bytes.Repeat([]byte{' '}, 16)
	body := blob
	if blob[0] == 'v' && (blob[1] == '1' && (blob[2] == '0' || blob[2] == '1')) {
		body = blob[3:]
	}
	if len(body) == 0 || len(body)%aes.BlockSize != 0 {
		return "", fmt.Errorf("cookie blob is not a whole number of AES blocks")
	}
	block, err := aes.NewCipher(pbkdf2SHA1([]byte(key), []byte("saltysalt"), 1003, 16))
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, body)
	if n := int(plain[len(plain)-1]); n > 0 && n <= aes.BlockSize && n <= len(plain) {
		plain = plain[:len(plain)-n]
	}
	if len(plain) > sha256.Size {
		sum := sha256.Sum256([]byte(host))
		if bytes.Equal(plain[:sha256.Size], sum[:]) {
			plain = plain[sha256.Size:]
		}
	}
	return string(plain), nil
}

// tabbitCookieToken pulls the web JWT out of the app's cookie store. The DB
// is copied first because Chromium keeps it open (WAL) while the app runs.
func tabbitCookieToken(dbPath, key string) (string, error) {
	tmp, err := os.CreateTemp("", "tabbit-cookies-*.db")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	tmp.Close()
	defer os.Remove(tmpName)
	src, err := os.Open(dbPath)
	if err != nil {
		return "", fmt.Errorf("%w: cannot read Tabbit cookies (%s): log in to the Tabbit Browser app first", ErrAuth, dbPath)
	}
	defer src.Close()
	dst, err := os.Create(tmpName)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return "", err
	}
	dst.Close()
	// Chromium may have the newest rows in the sidecar WAL
	for _, suffix := range []string{"-wal", "-shm"} {
		if b, err := os.ReadFile(dbPath + suffix); err == nil {
			_ = os.WriteFile(tmpName+suffix, b, 0o600)
		}
		defer os.Remove(tmpName + suffix)
	}
	rows, err := readSQLiteCookies(tmpName, "web.tabbit.com", "token")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("%w: no web.tabbit.com token cookie; log in to the Tabbit Browser app", ErrAuth)
	}
	var lastErr error
	for _, blob := range rows {
		tok, err := tabbitDecryptCookie(blob, "web.tabbit.com", key)
		if err == nil && strings.HasPrefix(tok, "eyJ") {
			return tok, nil
		}
		lastErr = err
	}
	return "", fmt.Errorf("%w: Tabbit cookie token unreadable (%v); the safe-storage key may have changed", ErrAuth, lastErr)
}

// readSQLiteCookies returns the encrypted_value blobs stored for one
// (host, name) pair.
func readSQLiteCookies(dbPath, host, name string) ([][]byte, error) {
	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query(`select encrypted_value from cookies where host_key = ? and name = ? and length(encrypted_value) > 0`, host, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][]byte
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return nil, err
		}
		out = append(out, blob)
	}
	return out, rows.Err()
}

// newUUID returns a random RFC 4122 v4 identifier.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d", time.Now().UnixNano(), os.Getpid())
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// resolveToken prefers an explicit config token, then the live browser login.
func (p *Tabbit) resolveToken(acc *Account) (string, error) {
	if acc != nil && acc.Token != "" {
		return acc.Token, nil
	}
	if p.cfg.Token != "" {
		return p.cfg.Token, nil
	}
	key := p.cfg.SafeStorageKey
	if key == "" {
		var err error
		if key, err = tabbitSafeStorageKey(); err != nil {
			return "", fmt.Errorf("%w: %v", ErrAuth, err)
		}
	}
	db := p.cfg.CookieDB
	if db == "" {
		db = defaultTabbitCookieDB()
	}
	return tabbitCookieToken(db, key)
}

// ---- HTTP plumbing -----------------------------------------------------

func (p *Tabbit) reqCtx() string { return base64.StdEncoding.EncodeToString([]byte(p.cfg.Ver)) }

func (p *Tabbit) newRequest(ctx context.Context, method, path, token string, body []byte) (*http.Request, error) {
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.cfg.BaseURL+path, rdr)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-req-ctx", p.reqCtx())
	req.Header.Set("X-Tabbit-Device-Class", "macos")
	req.Header.Set("X-Tabbit-OS-Family", "macos")
	req.Header.Set("X-Tabbit-Client-Surface", "web")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/157.0.0.0 Safari/537.36")
	if token != "" {
		req.AddCookie(&http.Cookie{Name: "token", Value: token})
	}
	return req, nil
}

func (p *Tabbit) do(ctx context.Context, method, path, token string, body []byte) ([]byte, error) {
	req, err := p.newRequest(ctx, method, path, token, body)
	if err != nil {
		return nil, err
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, ClassifyHTTPError(resp, data)
	}
	return data, nil
}

// signKey returns the HMAC secret used for /join. It needs no login, so it is
// fetched lazily and cached for an hour.
func (p *Tabbit) signKey(ctx context.Context, token string) (string, error) {
	p.mu.Lock()
	if p.sign != "" && time.Since(p.signer) < time.Hour {
		k := p.sign
		p.mu.Unlock()
		return k, nil
	}
	p.mu.Unlock()

	data, err := p.do(ctx, http.MethodGet, tabbitSignKeyPath, token, nil)
	if err != nil {
		return "", err
	}
	key := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if key == "" {
		return "", fmt.Errorf("tabbit: empty sign key")
	}
	p.mu.Lock()
	p.sign, p.signer = key, time.Now()
	p.mu.Unlock()
	return key, nil
}

// signBody reproduces the client's per-request signature: ts.nonce.sha256(body)
// is HMAC-SHA256'd with the sign key, and the three parts travel with it.
func tabbitSign(key, body string) (ts, nonce, sig string) {
	ts = fmt.Sprintf("%d", time.Now().UnixMilli())
	sig = strings.ReplaceAll(newUUID(), "-", "")
	sum := sha256.Sum256([]byte(body))
	d := ts + "." + sig + "." + hex.EncodeToString(sum[:])
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(d))
	return ts, hex.EncodeToString(mac.Sum(nil)), sig
}

// ---- room (chat session) ----------------------------------------------

type tabbitSession struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

// canonicalSessionList asks for the most recent sessions; used only when the
// config pins a room by name rather than by id.
func (p *Tabbit) latestSession(ctx context.Context, token string) (string, error) {
	data, err := p.do(ctx, http.MethodGet, tabbitSessionsPath+"?limit=1", token, nil)
	if err != nil {
		return "", err
	}
	var doc struct {
		Sessions []tabbitSession `json:"chat_sessions"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("tabbit: session list unreadable: %v", err)
	}
	for _, s := range doc.Sessions {
		if s.ID != "" {
			return s.ID, nil
		}
	}
	return "", nil
}

// roomID resolves the chat session a run is posted to. Tabbit allows only one
// active run per room, so sharing a room serialises (and 409s) concurrent
// callers: unless the config pins a room, every request gets its own fresh
// session, which is what the app itself does per conversation.
func (p *Tabbit) roomID(ctx context.Context, token string) (string, error) {
	if p.cfg.RoomID != "" {
		return p.cfg.RoomID, nil
	}
	return p.newSession(ctx, token)
}

// newSession opens a chat session and returns its id. A fresh room also means
// Tabbit's server-side history starts empty, so the prompt is self-contained.
func (p *Tabbit) newSession(ctx context.Context, token string) (string, error) {
	data, err := p.do(ctx, http.MethodPost, tabbitSessionsPath, token, []byte("{}"))
	if err != nil {
		return "", err
	}
	var doc struct {
		ChatSessionID string `json:"chat_session_id"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("tabbit: session create unreadable: %v", err)
	}
	if doc.ChatSessionID == "" {
		return "", fmt.Errorf("tabbit: session not created: %s", snippet(data))
	}
	return doc.ChatSessionID, nil
}

// ---- Provider ----------------------------------------------------------

func (p *Tabbit) Models(ctx context.Context, acc *Account) ([]string, error) {
	token, err := p.resolveToken(acc)
	if err != nil {
		return nil, err
	}
	data, err := p.do(ctx, http.MethodGet, tabbitModelsPath, token, nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Models []struct {
			Key         string `json:"model_key"`
			DisplayName string `json:"display_name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("tabbit: model list unreadable: %v", err)
	}
	out := make([]string, 0, len(doc.Models))
	for _, m := range doc.Models {
		if m.Key != "" {
			out = append(out, m.Key)
		}
	}
	return out, nil
}

func (p *Tabbit) mapModel(m string) string {
	if m == "" {
		return ""
	}
	if real, ok := p.cfg.ModelMap[m]; ok {
		return real
	}
	return m
}

// tabbitInputPayload mirrors the client's run input: a flat content string
// plus the selected model key.
type tabbitInputPayload struct {
	Content       string `json:"content"`
	SelectedModel string `json:"selectedModel,omitempty"`
}

// prompt flattens the OpenAI message list into one prompt. Tabbit owns the
// conversation history server-side (the room), so the whole transcript is
// sent as a single turn; system messages lead it.
func tabbitPrompt(msgs []types.Message) string {
	var sys, rest []string
	for _, m := range msgs {
		text := strings.TrimSpace(contentText(m.Content))
		if text == "" {
			continue
		}
		switch m.Role {
		case "system", "developer":
			sys = append(sys, text)
		case "assistant":
			rest = append(rest, "Assistant: "+text)
		default:
			rest = append(rest, text)
		}
	}
	body := strings.Join(rest, "\n\n")
	if len(sys) > 0 {
		if body != "" {
			return strings.Join(sys, "\n") + "\n\n" + body
		}
		return strings.Join(sys, "\n")
	}
	return body
}

func (p *Tabbit) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func(data []byte) error) error {
	// Tabbit allows one active run per user, regardless of room: a second
	// concurrent run is rejected with 409 and the room stays locked for a
	// while after the first finishes. Serialise here so a parallel client
	// queues behind the current turn instead of failing.
	p.runMu.Lock()
	defer p.runMu.Unlock()

	token, err := p.resolveToken(acc)
	if err != nil {
		return err
	}
	key, err := p.signKey(ctx, token)
	if err != nil {
		return err
	}
	room, err := p.roomID(ctx, token)
	if err != nil {
		return err
	}
	runID, err := p.createRun(ctx, token, room, req)
	if err != nil {
		return err
	}
	err = p.joinRun(ctx, token, key, room, runID, req, emit)
	// a finished run does not free the account immediately; give the server a
	// moment before the next caller posts its own run
	select {
	case <-ctx.Done():
	case <-time.After(500 * time.Millisecond):
	}
	return err
}

// createRun opens a turn and returns its run id.
func (p *Tabbit) createRun(ctx context.Context, token, room string, req *types.ChatRequest) (string, error) {
	payload := struct {
		ClientRunID     string             `json:"client_run_id"`
		ClientMessageID string             `json:"client_message_id"`
		AgentPlanMode   bool               `json:"agent_plan_mode_enabled"`
		Input           tabbitInputPayload `json:"input_payload"`
	}{
		ClientRunID:     newUUID(),
		ClientMessageID: newUUID(),
		AgentPlanMode:   false,
		Input: tabbitInputPayload{
			Content:       tabbitPrompt(req.Messages),
			SelectedModel: p.mapModel(req.Model),
		},
	}
	// only a pinned room can still be busy: a per-request room never is
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			d := time.Duration(attempt) * 700 * time.Millisecond
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(d):
			}
		}
		data, err := p.do(ctx, http.MethodPost, "/api/v3/chat/rooms/"+room+"/runs", token, body)
		if err != nil {
			if isConflict(err) || isOverloaded(err) {
				lastErr = err
				continue
			}
			return "", err
		}
		var doc struct {
			RunID  string `json:"run_id"`
			RoomID string `json:"room_id"`
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			return "", fmt.Errorf("tabbit: run response unreadable: %v", err)
		}
		if doc.RunID == "" {
			return "", fmt.Errorf("tabbit: run not created: %s", snippet(data))
		}
		return doc.RunID, nil
	}
	return "", lastErr
}

// isConflict reports the 409 Tabbit returns when a room already has a run.
// ClassifyHTTPError flattens the status into the message, so match on it.
func isConflict(err error) bool {
	return err != nil && strings.Contains(err.Error(), "provider error 409")
}

// isOverloaded reports a transient 5xx worth one retry.
func isOverloaded(err error) bool {
	return err != nil && strings.Contains(err.Error(), "provider server error")
}

// joinRun streams the run. The signature travels inside the JSON body (the
// client signs the body without it and then embeds the three parts).
func (p *Tabbit) joinRun(ctx context.Context, token, key, room, runID string, req *types.ChatRequest, emit func([]byte) error) error {
	meta := map[string]any{"supports_run_retry": true, "run_id": runID}
	raw, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	ts, nonce, sig := tabbitSign(key, string(raw))
	meta["x-timestamp"] = ts
	meta["x-nonce"] = nonce
	meta["x-signature"] = sig
	body, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	httpReq, err := p.newRequest(ctx, http.MethodPost, "/api/v3/chat/rooms/"+room+"/join", token, body)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	resp, err := p.http.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		return ClassifyHTTPError(resp, data)
	}
	if !req.Stream {
		return p.bufferJoin(resp.Body, req, emit)
	}
	return p.streamJoin(resp.Body, req, emit)
}

// tabbitEnvelope is one SSE data frame of the room stream.
type tabbitEnvelope struct {
	EventType string `json:"event_type"`
	Payload   struct {
		Delta         string `json:"delta"`
		ChunkType     string `json:"chunk_type"`
		Status        string `json:"status"`
		Error         string `json:"error"`
		ReasoningText string `json:"reasoning_content"`
	} `json:"payload"`
}

func (p *Tabbit) readJoin(r io.Reader, onDelta func(delta string, reasoning bool) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	var data strings.Builder
	flush := func() error {
		payload := strings.TrimSpace(data.String())
		data = strings.Builder{}
		if payload == "" {
			return nil
		}
		var env tabbitEnvelope
		if json.Unmarshal([]byte(payload), &env) != nil {
			return nil
		}
		switch env.EventType {
		case "assistant_message_delta":
			if env.Payload.Delta != "" {
				return onDelta(env.Payload.Delta, false)
			}
		case "run_completed":
			if env.Payload.Status != "" && env.Payload.Status != "COMPLETED" {
				return fmt.Errorf("tabbit: run ended %s", env.Payload.Status)
			}
			return io.EOF
		case "run_failed", "run_error":
			msg := env.Payload.Error
			if msg == "" {
				msg = snippet([]byte(payload))
			}
			return fmt.Errorf("tabbit: %s: %s", env.EventType, msg)
		}
		return nil
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				if err == io.EOF {
					return nil
				}
				return err
			}
		case strings.HasPrefix(line, ":"):
			// heartbeat
		case strings.HasPrefix(line, "event:"):
			// the event name repeats event_type inside the payload
		case strings.HasPrefix(line, "data:"):
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	return flush()
}

func (p *Tabbit) streamJoin(r io.Reader, req *types.ChatRequest, emit func([]byte) error) error {
	id := newUUID()
	created := time.Now().Unix()
	send := func(d types.Delta, finish string) error {
		chunk := types.Chunk{ID: id, Object: "chat.completion.chunk", Created: created, Model: req.Model}
		chunk.Choices = append(chunk.Choices, struct {
			Index        int         `json:"index"`
			Delta        types.Delta `json:"delta"`
			FinishReason string      `json:"finish_reason,omitempty"`
		}{0, d, finish})
		b, err := json.Marshal(chunk)
		if err != nil {
			return err
		}
		return emit(b)
	}
	// Tabbit's first token can take several seconds (the run is queued, then the
	// model starts). Emitting the role frame up front gives the client a byte on
	// the wire immediately instead of an apparent stall.
	if err := send(types.Delta{Role: "assistant"}, ""); err != nil {
		return err
	}
	err := p.readJoin(r, func(delta string, _ bool) error {
		return send(types.Delta{Content: delta}, "")
	})
	if err != nil {
		return err
	}
	if err := send(types.Delta{}, "stop"); err != nil {
		return err
	}
	return emit([]byte("[DONE]"))
}

// bufferJoin collapses the stream into one completion for non-stream clients.
func (p *Tabbit) bufferJoin(r io.Reader, req *types.ChatRequest, emit func([]byte) error) error {
	var b strings.Builder
	if err := p.readJoin(r, func(delta string, _ bool) error {
		b.WriteString(delta)
		return nil
	}); err != nil {
		return err
	}
	resp := types.ChatResponse{
		ID:      newUUID(),
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   req.Model,
		Choices: []types.Choice{{
			Index:        0,
			Message:      types.Message{Role: "assistant", Content: mustJSON(b.String())},
			FinishReason: "stop",
		}},
	}
	out, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	return emit(out)
}
