package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	"freetokens/internal/types"
)

// Loomy bridges the iFlytek Loomy desktop app's model gateway. The gateway
// is OpenAI-compatible; auth is the app's login session token, which Loomy
// keeps in auth-session.json. Reading it per call means re-login in the
// Loomy client is picked up without touching freetokens config.
type Loomy struct {
	inner       *OpenAIApp
	sessionFile string
}

func NewLoomy(id, baseURL, sessionFile string) *Loomy {
	if baseURL == "" {
		baseURL = "https://loomyad.xunfei.cn/api/v1"
	}
	if sessionFile == "" {
		sessionFile = defaultLoomySessionFile()
	}
	return &Loomy{
		inner: NewOpenAIApp(OpenAIAppConfig{
			ID:      id,
			BaseURL: baseURL,
			// /models only accepts the bare `token` header; chat accepts
			// Authorization: Bearer (the default template). Send both.
			Headers: map[string]string{"token": "{token}"},
		}),
		sessionFile: sessionFile,
	}
}

func defaultLoomySessionFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support", "loomy", "auth-session.json")
	case "windows":
		if appdata := os.Getenv("APPDATA"); appdata != "" {
			return filepath.Join(appdata, "loomy", "auth-session.json")
		}
		return filepath.Join(home, "AppData", "Roaming", "loomy", "auth-session.json")
	default:
		return filepath.Join(home, ".config", "loomy", "auth-session.json")
	}
}

func (p *Loomy) ID() string   { return p.inner.ID() }
func (p *Loomy) Kind() string { return "loomy" }

// resolveAccount prefers an explicitly configured key, then the live Loomy
// login session on this machine.
func (p *Loomy) resolveAccount(acc *Account) (*Account, error) {
	if acc.APIKey != "" || acc.Token != "" {
		return acc, nil
	}
	b, err := os.ReadFile(p.sessionFile)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read Loomy session (%s); log in to the Loomy desktop app first", ErrAuth, p.sessionFile)
	}
	var s struct {
		Session string `json:"session"`
	}
	if err := json.Unmarshal(b, &s); err != nil || s.Session == "" {
		return nil, fmt.Errorf("%w: Loomy session file has no session; re-login in the Loomy desktop app", ErrAuth)
	}
	cp := *acc
	cp.Token = s.Session
	return &cp, nil
}

func (p *Loomy) Models(ctx context.Context, acc *Account) ([]string, error) {
	resolved, err := p.resolveAccount(acc)
	if err != nil {
		return nil, err
	}
	return p.inner.Models(ctx, resolved)
}

func (p *Loomy) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	resolved, err := p.resolveAccount(acc)
	if err != nil {
		return err
	}
	return p.inner.ChatStream(ctx, resolved, req, emit)
}