package provider

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"freetokens/internal/types"
)

// Scnet bridges the SCNet 计算服务 desktop app (com.sugon.sacp) to its
// OpenAI-compatible model API. The app keeps its login session encrypted in
// config.json under desktopActiveSession; reading it per call means re-login
// in the 计算服务 app is picked up without touching the freetokens config.
// Chat translation is delegated to OpenAIApp, which already handles the
// Bearer API key the API expects.
type ScnetConfig struct {
	ID       string            `json:"id"`
	BaseURL  string            `json:"base_url"` // default https://api.scnet.cn/api/llm/v1
	ModelMap map[string]string `json:"model_map"`
	// SessionFile is the app's config.json path; default per-OS app data dir.
	SessionFile string `json:"session_file"`
}

type Scnet struct {
	cfg ScnetConfig
}

func NewScnet(cfg ScnetConfig) *Scnet {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.scnet.cn/api/llm/v1"
	}
	if cfg.SessionFile == "" {
		cfg.SessionFile = defaultScnetSessionFile()
	}
	return &Scnet{cfg: cfg}
}

func (p *Scnet) ID() string   { return p.cfg.ID }
func (p *Scnet) Kind() string { return "scnet" }

// defaultScnetSessionFile locates the 计算服务 app's config.json inside its
// user-data directory.
func defaultScnetSessionFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "scnet-client", "config.json")
	case "windows":
		if appdata := os.Getenv("APPDATA"); appdata != "" {
			return filepath.Join(appdata, "scnet-client", "config.json")
		}
		return filepath.Join(home, "AppData", "Roaming", "scnet-client", "config.json")
	default:
		return filepath.Join(home, ".config", "scnet-client", "config.json")
	}
}

// resolveAccount prefers an explicitly configured key, then reads the live
// 计算服务 login session on this machine and exchanges it for the activity
// API key the model API expects (Bearer).
func (p *Scnet) resolveAccount(acc *Account) (*Account, error) {
	if acc.APIKey != "" || acc.Token != "" {
		return acc, nil
	}
	session, err := readScnetSession(p.cfg.SessionFile)
	if err != nil {
		return nil, err
	}
	key, err := p.activityKey(session)
	if err != nil {
		return nil, err
	}
	cp := *acc
	cp.APIKey = key
	return &cp, nil
}

// activityKey exchanges the app login session for the activity API key the
// model API expects (Authorization: Bearer). The key is minted by calling the
// SCNet console with the session's cookies.
func (p *Scnet) activityKey(session *scnetSession) (string, error) {
	cookies := ""
	for _, c := range session.Cookies {
		if len(c) != 2 {
			continue
		}
		if c[0] == "Token" || c[0] == "jsessionid" {
			val := c[1]
			val = strings.TrimPrefix(val, c[0]+"=")
			if cookies != "" {
				cookies += "; "
			}
			cookies += c[0] + "=" + val
		}
	}
	if cookies == "" {
		return "", fmt.Errorf("%w: 计算服务 app session has no cookies; re-login in the 计算服务 app", ErrAuth)
	}
	body, _ := json.Marshal(map[string]any{})
	req, err := http.NewRequest(http.MethodPost, activityKeyURL, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cookie", cookies)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: activity key request failed: %v", ErrAuth, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: activity key returned HTTP %d: %s", ErrAuth, resp.StatusCode, truncate(raw, 200))
	}
	var doc struct {
		Data struct {
			APIKey string `json:"apiKey"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("%w: activity key response malformed: %v", ErrAuth, err)
	}
	if doc.Data.APIKey == "" {
		return "", fmt.Errorf("%w: activity key response has no apiKey", ErrAuth)
	}
	return doc.Data.APIKey, nil
}

var activityKeyURL = "https://www.scnet.cn/acx/llm/api-key/createActivityApiKey"

// SetActivityKeyURL overrides the activity-key endpoint (tests).
func SetActivityKeyURL(u string) string {
	old := activityKeyURL
	activityKeyURL = u
	return old
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "..."
}

func (p *Scnet) Models(ctx context.Context, acc *Account) ([]string, error) {
	resolved, err := p.resolveAccount(acc)
	if err != nil {
		return nil, err
	}
	return NewOpenAIApp(OpenAIAppConfig{ID: p.cfg.ID, BaseURL: p.cfg.BaseURL, ModelMap: p.cfg.ModelMap}).Models(ctx, resolved)
}

func (p *Scnet) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	resolved, err := p.resolveAccount(acc)
	if err != nil {
		return err
	}
	return NewOpenAIApp(OpenAIAppConfig{ID: p.cfg.ID, BaseURL: p.cfg.BaseURL, ModelMap: p.cfg.ModelMap}).ChatStream(ctx, resolved, req, emit)
}

// ---- session decryption ----

// readScnetSession decrypts the 计算服务 app's stored login session.
// The app encrypts with AES-256-GCM under a key derived from its userData
// path, so re-login in the app is picked up on the next call.
func readScnetSession(sessionFile string) (*scnetSession, error) {
	if sessionFile == "" {
		return nil, fmt.Errorf("%w: cannot locate 计算服务 app config; set session_file in config", ErrAuth)
	}
	b, err := os.ReadFile(sessionFile)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read 计算服务 app config (%s); open the app and log in first", ErrAuth, sessionFile)
	}
	var doc struct {
		DesktopActiveSession *struct {
			BaseURL   string `json:"baseUrl"`
			UserID    string `json:"userId"`
			Encrypted string `json:"encrypted"`
		} `json:"desktopActiveSession"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%w: 计算服务 app config unreadable: %v", ErrAuth, err)
	}
	s := doc.DesktopActiveSession
	if s == nil || s.Encrypted == "" {
		return nil, fmt.Errorf("%w: 计算服务 app is not logged in (desktopActiveSession missing); log in to the 计算服务 app first", ErrAuth)
	}
	plain, err := decryptScnetSession(s.Encrypted, filepath.Dir(sessionFile), s.BaseURL, s.UserID)
	if err != nil {
		return nil, fmt.Errorf("%w: 计算服务 app session unreadable: %v", ErrAuth, err)
	}
	var sess scnetSession
	if err := json.Unmarshal(plain, &sess); err != nil {
		return nil, fmt.Errorf("%w: 计算服务 app session malformed: %v", ErrAuth, err)
	}
	if sess.AccessToken == "" {
		return nil, fmt.Errorf("%w: 计算服务 app session has no access token; re-login in the 计算服务 app", ErrAuth)
	}
	return &sess, nil
}

// scnetSession is the decrypted desktopActiveSession payload.
type scnetSession struct {
	AccessToken string     `json:"accessToken"`
	Cookies     [][]string `json:"cookies"`
}

// decryptScnetSession decodes the app's "local:" / "local-v1:" base64 blob:
// nonce(12) || authTag(16) || ciphertext, keyed by sha256 over the app's
// userData directory joined with baseUrl and userId.
func decryptScnetSession(blob, sessionFile, baseURL, userID string) ([]byte, error) {
	s := blob
	if strings.HasPrefix(s, "local:") {
		s = s[len("local:"):]
	} else if strings.HasPrefix(s, "local-v1:") {
		s = s[len("local-v1:"):]
	}
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	if len(raw) < 28 {
		return nil, fmt.Errorf("session blob too short")
	}
	key := scnetSessionKey(sessionFile, baseURL, userID)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	// the app stores nonce(12) || authTag(16) || ciphertext, so reassemble
	// the tag and ciphertext for Open.
	plain, err := gcm.Open(nil, raw[:gcm.NonceSize()], append(raw[12+16:], raw[12:12+16]...), nil)
	if err != nil {
		return nil, err
	}
	return plain, nil
}

// scnetSessionKey derives the AES key exactly as the app does: sha256 over
// JSON.stringify(['desktop-account/local-v1', userDataPath, baseUrl, userId]).
func scnetSessionKey(sessionFile, baseURL, userID string) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte(`["desktop-account/local-v1",`))
	_, _ = h.Write([]byte(jsonString(sessionFile)))
	_, _ = h.Write([]byte(`,`))
	_, _ = h.Write([]byte(jsonString(baseURL)))
	_, _ = h.Write([]byte(`,`))
	_, _ = h.Write([]byte(jsonString(userID)))
	_, _ = h.Write([]byte(`]`))
	return h.Sum(nil)
}

// jsonString renders s as a JSON string literal, matching JavaScript's
// JSON.stringify for ordinary strings (no control characters, no quotes).
func jsonString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				b.WriteString(fmt.Sprintf(`\u%04x`, r))
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}
