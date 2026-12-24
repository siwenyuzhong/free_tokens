package provider_test

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"freetokens/internal/config"
	"freetokens/internal/provider"
	"freetokens/internal/types"
)

// writeCherryDB creates a minimal cherrystudio.sqlite with the preference rows
// the gateway reads, values JSON-encoded exactly like Cherry Studio stores them.
func writeCherryDB(t *testing.T, enabled bool, host, key string, port int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cherrystudio.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer db.Close()
	if _, err := db.Exec(`create table preference (key text primary key, value text)`); err != nil {
		t.Fatalf("create table: %v", err)
	}
	rows := map[string]string{
		"feature.api_gateway.enabled":          fmt.Sprintf("%t", enabled),
		"feature.api_gateway.host":             `"` + host + `"`,
		"feature.api_gateway.port":             strconv.Itoa(port),
		"feature.api_gateway.api_key":          `"` + key + `"`,
		"feature.api_gateway.lan_http_enabled": "false",
		"unrelated.preference":                 "1",
	}
	for k, v := range rows {
		if _, err := db.Exec(`insert into preference(key, value) values (?, ?)`, k, v); err != nil {
			t.Fatalf("insert %s: %v", k, err)
		}
	}
	return path
}

// gatewayServer fakes Cherry Studio's /v1/models and /v1/chat/completions and
// asserts the Bearer key on every request.
func gatewayServer(t *testing.T, wantKey string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantKey {
			t.Errorf("auth header = %q, want Bearer %s", got, wantKey)
		}
		switch r.URL.Path {
		case "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"openai/gpt-4o-mini"},{"id":"cherryin:deepseek/deepseek-v3.2(free)"}]}`)
		case "/v1/chat/completions":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func portOf(t *testing.T, raw string) int {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parse url %q: %v", raw, err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse port %q: %v", u.Port(), err)
	}
	return port
}

func TestCherryReadsGatewayFromLocalSettings(t *testing.T) {
	srv := gatewayServer(t, "cs-sk-from-cherry")
	db := writeCherryDB(t, true, "127.0.0.1", "cs-sk-from-cherry", portOf(t, srv.URL))

	ch := provider.NewCherry(provider.CherryConfig{ID: "cherry", DBPath: db})
	if ch.Kind() != "cherry" {
		t.Fatalf("kind = %q", ch.Kind())
	}
	models, err := ch.Models(context.Background(), &provider.Account{Name: "local"})
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
	if len(models) != 2 || models[0] != "openai/gpt-4o-mini" {
		t.Fatalf("models = %v", models)
	}
}

func TestCherryModelsDetailedMarksFree(t *testing.T) {
	srv := gatewayServer(t, "cs-sk-from-cherry")
	db := writeCherryDB(t, true, "127.0.0.1", "cs-sk-from-cherry", portOf(t, srv.URL))
	ch := provider.NewCherry(provider.CherryConfig{ID: "cherry", DBPath: db})
	descs, err := ch.ModelsDetailed(context.Background(), &provider.Account{Name: "local"})
	if err != nil {
		t.Fatalf("ModelsDetailed: %v", err)
	}
	if len(descs) != 2 || descs[0].Free || !descs[1].Free || descs[1].DisplayName != "deepseek/deepseek-v3.2(free)" {
		t.Fatalf("descs = %+v", descs)
	}
}

func TestCherryChatStreamViaBridge(t *testing.T) {
	srv := gatewayServer(t, "cs-sk-from-cherry")
	db := writeCherryDB(t, true, "127.0.0.1", "cs-sk-from-cherry", portOf(t, srv.URL))
	ch := provider.NewCherry(provider.CherryConfig{ID: "cherry", DBPath: db})

	req := &types.ChatRequest{
		Model:   "openai/gpt-4o-mini",
		Stream:  true,
		RawBody: []byte(`{"model":"openai/gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hi"}]}`),
	}
	var got []string
	err := ch.ChatStream(context.Background(), &provider.Account{Name: "local"}, req, func(data []byte) error {
		got = append(got, string(data))
		return nil
	})
	if err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
	if joined := strings.Join(got, ""); !strings.Contains(joined, "hi") {
		t.Fatalf("stream payloads = %v", got)
	}
}

func TestCherryDisabledGatewayIsAuthError(t *testing.T) {
	db := writeCherryDB(t, false, "127.0.0.1", "cs-sk-x", 23333)
	ch := provider.NewCherry(provider.CherryConfig{ID: "cherry", DBPath: db})
	_, err := ch.Models(context.Background(), &provider.Account{Name: "local"})
	if err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("err = %v, want disabled", err)
	}
}

func TestCherryExplicitConfigWins(t *testing.T) {
	srv := gatewayServer(t, "cs-sk-explicit")
	// an unreadable DB must not matter when base_url + key come from config
	db := filepath.Join(t.TempDir(), "missing.sqlite")
	ch := provider.NewCherry(provider.CherryConfig{ID: "cherry", BaseURL: srv.URL + "/v1", DBPath: db})
	_, err := ch.Models(context.Background(), &provider.Account{Name: "local", APIKey: "cs-sk-explicit"})
	if err != nil {
		t.Fatalf("Models: %v", err)
	}
}

func TestProviderToCherry(t *testing.T) {
	p := &config.Provider{
		ID: "cherry", Kind: "cherry", BaseURL: "http://127.0.0.1:23333/v1", DBPath: "/tmp/x.sqlite",
		ModelMap: map[string]string{"cherry/a": "a"},
	}
	c := p.ToCherry()
	if c.ID != "cherry" || c.BaseURL != p.BaseURL || c.DBPath != p.DBPath || c.ModelMap["cherry/a"] != "a" {
		t.Fatalf("ToCherry = %+v", c)
	}
}
