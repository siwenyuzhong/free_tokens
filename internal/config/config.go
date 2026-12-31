package config

import (
	"encoding/json"
	"os"
	"path/filepath"

	"freetokens/internal/provider"
)

type Account struct {
	Name    string            `json:"name"`
	Token   string            `json:"token"`
	APIKey  string            `json:"api_key"`
	Headers map[string]string `json:"headers"`
}

type Provider struct {
	ID            string            `json:"id"`
	Kind          string            `json:"kind"` // openaiapp | anthropic
	BaseURL       string            `json:"base_url"`
	ChatPath      string            `json:"chat_path"`
	Headers       map[string]string `json:"headers"`
	TokenTemplate string            `json:"token_template"`

	CheckinURL  string `json:"checkin_url"`
	CheckinBody string `json:"checkin_body"`
	StreamOnly  bool   `json:"stream_only"`

	ModelsPath    string            `json:"models_path"`
	ModelMap      map[string]string `json:"model_map"`
	FallbackModel string            `json:"fallback_model"`
	MaxTokens     int               `json:"max_tokens"`

	Site    string `json:"site"`    // qoder: qoder | qoder-cn (kind=qoder only)
	OpenAPI string `json:"openapi"` // override site default openapi host
	API     string `json:"api"`     // override site default api host

	Endpoint string `json:"endpoint"` // workbuddy: default https://copilot.tencent.com; deveco: serve address
	Platform string `json:"platform"` // workbuddy: default workbuddy
	Password string `json:"password"` // deveco: DEVECO_SERVER_PASSWORD of the serve process

	ServiceDir string `json:"service_dir"` // opencode/deveco: dir holding service.json (default ~/.config/<kind>)
	Directory  string `json:"directory"`   // opencode/deveco: session working directory

	SessionFile string `json:"session_file"` // loomy/scnet: app session file path (default: app's own location)
	DBPath      string `json:"db_path"`      // cherry: cherrystudio.sqlite path (default: Cherry Studio app data dir)

	RoomID         string `json:"room_id"`          // tabbit: fixed chat session id (default: newest existing session)
	Ver            string `json:"ver"`              // tabbit: client version spoofed in x-req-ctx (default 1.24.11.0)
	CookieDB       string `json:"cookie_db"`        // tabbit: Chromium cookie store path (default: Tabbit Browser profile)
	SafeStorageKey string `json:"safe_storage_key"` // tabbit: cookie AES key (default: macOS Keychain)

	Accounts []Account `json:"accounts"`
}

type Config struct {
	Listen     string              `json:"listen"` // default 127.0.0.1:3456
	DBPath     string              `json:"db_path"`
	AdminToken string              `json:"admin_token"` // required for /admin/*; empty = localhost-only
	Providers  []Provider          `json:"providers"`
	Groups     map[string][]string `json:"groups"` // group name -> ordered provider ids

	AutoCheckin *bool `json:"auto_checkin"` // nil = enabled; false = manual check-in only
}

func (c *Config) AutoCheckinEnabled() bool {
	return c.AutoCheckin == nil || *c.AutoCheckin
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:3456"
	}
	if c.DBPath == "" {
		c.DBPath = "freetokens.db"
	}
	// a packaged app runs with CWD=/, so a relative db_path must anchor to
	// the config file's directory instead
	if abs, err := filepath.Abs(path); err == nil {
		if !filepath.IsAbs(c.DBPath) {
			c.DBPath = filepath.Join(filepath.Dir(abs), c.DBPath)
		}
	}
	if v := os.Getenv("FREETOKENS_ADMIN_TOKEN"); v != "" {
		c.AdminToken = v
	}
	return &c, nil
}

func (p *Provider) ToOpenAIApp() provider.OpenAIAppConfig {
	return provider.OpenAIAppConfig{
		ID: p.ID, BaseURL: p.BaseURL, ChatPath: p.ChatPath, ModelsPath: p.ModelsPath,
		CheckinURL: p.CheckinURL, CheckinBody: p.CheckinBody, StreamOnly: p.StreamOnly,
		Headers: p.Headers, TokenTemplate: p.TokenTemplate, ModelMap: p.ModelMap, FallbackModel: p.FallbackModel,
	}
}

func (p *Provider) ToTabbit() provider.TabbitConfig {
	return provider.TabbitConfig{
		ID: p.ID, BaseURL: p.BaseURL, Ver: p.Ver, RoomID: p.RoomID,
		ModelMap: p.ModelMap, CookieDB: p.CookieDB, SafeStorageKey: p.SafeStorageKey,
	}
}

func (p *Provider) ToAnthropic() provider.AnthropicConfig {
	return provider.AnthropicConfig{
		ID: p.ID, BaseURL: p.BaseURL, ChatPath: p.ChatPath,
		Headers: p.Headers, ModelMap: p.ModelMap, MaxTokens: p.MaxTokens,
	}
}

func (p *Provider) ToQoder() provider.QoderConfig {
	return provider.QoderConfig{
		ID: p.ID, Site: p.Site, OpenAPI: p.OpenAPI, API: p.API, ModelMap: p.ModelMap,
	}
}

func (p *Provider) ToWorkbuddy() provider.WorkbuddyConfig {
	return provider.WorkbuddyConfig{
		ID: p.ID, Endpoint: p.Endpoint, Platform: p.Platform, ModelMap: p.ModelMap,
	}
}

func (p *Provider) ToMiniMax() provider.MiniMaxConfig {
	return provider.MiniMaxConfig{
		ID: p.ID, BaseURL: p.BaseURL, ChatPath: p.ChatPath,
		ModelMap: p.ModelMap, SessionFile: p.SessionFile, MaxTokens: p.MaxTokens,
	}
}

func (p *Provider) ToCherry() provider.CherryConfig {
	return provider.CherryConfig{
		ID: p.ID, BaseURL: p.BaseURL, ModelMap: p.ModelMap, DBPath: p.DBPath,
	}
}

func (p *Provider) ToOpenCodeBridge() provider.OpenCodeBridgeConfig {
	return provider.OpenCodeBridgeConfig{
		ID: p.ID, ServiceDir: p.ServiceDir, ModelMap: p.ModelMap, Directory: p.Directory,
	}
}

func (p *Provider) ToDevEcoBridge() provider.DevEcoBridgeConfig {
	return provider.DevEcoBridgeConfig{
		ID: p.ID, Endpoint: p.Endpoint, Password: p.Password,
		ServiceDir: p.ServiceDir, ModelMap: p.ModelMap, Directory: p.Directory,
	}
}

func (p *Provider) ToPhanthyBridge() provider.PhanthyBridgeConfig {
	return provider.PhanthyBridgeConfig{
		ID: p.ID, Endpoint: p.Endpoint, Password: p.Password,
		ServiceDir: p.ServiceDir, ModelMap: p.ModelMap, Directory: p.Directory,
	}
}

func (p *Provider) ToFreeCodeBridge() provider.FreeCodeBridgeConfig {
	return provider.FreeCodeBridgeConfig{
		ID: p.ID, Endpoint: p.Endpoint, Password: p.Password,
		ServiceDir: p.ServiceDir, ModelMap: p.ModelMap, Directory: p.Directory,
	}
}

func (p *Provider) ToScnet() provider.ScnetConfig {
	return provider.ScnetConfig{
		ID: p.ID, BaseURL: p.BaseURL, ModelMap: p.ModelMap, SessionFile: p.SessionFile,
	}
}

func (p *Provider) ToAccounts() []*provider.Account {
	var out []*provider.Account
	for _, a := range p.Accounts {
		out = append(out, &provider.Account{Name: a.Name, Token: a.Token, APIKey: a.APIKey, Headers: a.Headers})
	}
	return out
}
