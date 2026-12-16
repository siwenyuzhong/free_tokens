package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"freetokens/internal/types"
)

// MiniMax bridges the MiniMax Code desktop app's OAuth login to the
// Anthropic-Messages-compatible upstream (agent.minimax.cn). The app
// keeps its access token in a local auth.json; reading it per call means
// a re-login in the MiniMax Code app is picked up without touching the
// freetokens config. Chat translation is delegated to the existing
// Anthropic adapter, which already handles OAuth Bearer + beta headers.

type MiniMaxConfig struct {
	ID          string            `json:"id"`
	BaseURL     string            `json:"base_url"`  // default https://agent.minimax.cn/mavis/api/v1/llm
	ChatPath    string            `json:"chat_path"` // default /v1/messages
	ModelMap    map[string]string `json:"model_map"`
	SessionFile string            `json:"session_file"` // auth.json path; default ~/.minimax/auth/prod/cn/mcode-public/auth.json
	MaxTokens   int               `json:"max_tokens"`
}

type MiniMax struct {
	inner       *Anthropic
	sessionFile string
}

func NewMiniMax(cfg MiniMaxConfig) *MiniMax {
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://agent.minimax.cn/mavis/api/v1/llm"
	}
	if cfg.ChatPath == "" {
		cfg.ChatPath = "/v1/messages"
	}
	if cfg.SessionFile == "" {
		cfg.SessionFile = defaultMiniMaxSessionFile()
	}
	inner := NewAnthropic(AnthropicConfig{
		ID:        cfg.ID,
		BaseURL:   cfg.BaseURL,
		ChatPath:  cfg.ChatPath,
		ModelMap:  cfg.ModelMap,
		MaxTokens: cfg.MaxTokens,
	})
	return &MiniMax{inner: inner, sessionFile: cfg.SessionFile}
}

func defaultMiniMaxSessionFile() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ".minimax/auth/prod/cn/mcode-public/auth.json"
	}
	return filepath.Join(home, ".minimax", "auth", "prod", "cn", "mcode-public", "auth.json")
}

func (p *MiniMax) ID() string   { return p.inner.ID() }
func (p *MiniMax) Kind() string { return "minimax" }

// resolveAccount prefers an explicitly configured token/key, then reads
// the live MiniMax Code login session on this machine.
func (p *MiniMax) resolveAccount(acc *Account) (*Account, error) {
	if acc.Token != "" || acc.APIKey != "" {
		return acc, nil
	}
	b, err := os.ReadFile(p.sessionFile)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read MiniMax auth (%s); log in to the MiniMax Code app first", ErrAuth, p.sessionFile)
	}
	var doc struct {
		Records map[string]struct {
			AccessToken string `json:"accessToken"`
		} `json:"records"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("%w: MiniMax auth.json unreadable: %v", ErrAuth, err)
	}
	for _, rec := range doc.Records {
		if rec.AccessToken != "" {
			cp := *acc
			cp.Token = rec.AccessToken
			return &cp, nil
		}
	}
	return nil, fmt.Errorf("%w: MiniMax auth.json has no access token; re-login in the MiniMax Code app", ErrAuth)
}

func (p *MiniMax) Models(ctx context.Context, acc *Account) ([]string, error) {
	resolved, err := p.resolveAccount(acc)
	if err != nil {
		return nil, err
	}
	return p.inner.Models(ctx, resolved)
}

func (p *MiniMax) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	resolved, err := p.resolveAccount(acc)
	if err != nil {
		return err
	}
	return p.inner.ChatStream(ctx, resolved, req, emit)
}
