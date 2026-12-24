package provider_test

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"freetokens/internal/provider"
	"freetokens/internal/types"
)

const testScnetToken = "scnet-test-token"

// fakeScnetServer fakes api.scnet.cn's /v1/models, /v1/chat/completions and the
// activity-key mint endpoint, asserting the right token on each.
func fakeScnetServer(t *testing.T, wantKey string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/acx/llm/api-key/createActivityApiKey", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Cookie"); !strings.Contains(got, "Token="+testScnetToken) {
			t.Errorf("activity key cookie = %q, want Token", got)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"code":"0","data":{"apiKey":"`+wantKey+`"}}`)
	})
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantKey {
			t.Errorf("auth header = %q, want Bearer %s", got, wantKey)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"object":"list","data":[{"id":"DeepSeek-V4.1-Flash"},{"id":"MiniMax-M4"}]}`)
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer "+wantKey {
			t.Errorf("auth header = %q, want Bearer %s", got, wantKey)
		}
		w.Header().Set("Content-Type", "text/event-stream")
	})
	return httptest.NewServer(mux)
}

// writeScnetSession writes a 计算服务 app config.json carrying an
// AES-256-GCM encrypted desktopActiveSession exactly like the app stores it.
func writeScnetSession(t *testing.T, serverURL, userID, accessToken string) string {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	doc := struct {
		AccessToken string     `json:"accessToken"`
		Cookies     [][]string `json:"cookies"`
	}{AccessToken: "scnet-access-token", Cookies: [][]string{
		{"jsessionid", "jsessionid=test-jsessionid"},
		{"Token", "Token="+testScnetToken},
	}}
	docJSON, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal session: %v", err)
	}
	blob := encryptScnetSession(docJSON, dir, serverURL, userID)
	raw := `{"desktopActiveSession":{"baseUrl":"` + serverURL + `","userId":"` + userID + `","encrypted":"` + blob + `"}}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

// encryptScnetSession mirrors the 计算服务 app's session encryption so tests
// can build a config.json the bridge can decrypt.
func encryptScnetSession(plain []byte, userDataPath, baseURL, userID string) string {
	block, _ := aes.NewCipher(scnetKey(userDataPath, baseURL, userID))
	gcm, _ := cipher.NewGCM(block)
	nonce := make([]byte, gcm.NonceSize())
	sealed := gcm.Seal(nil, nonce, plain, nil)
	tag := sealed[len(sealed)-16:]
	ct := sealed[:len(sealed)-16]
	return "local:" + base64.StdEncoding.EncodeToString(append(append(nonce, tag...), ct...))
}

func scnetKey(userDataPath, baseURL, userID string) []byte {
	h := sha256.New()
	raw, _ := json.Marshal([]string{"desktop-account/local-v1", userDataPath, baseURL, userID})
	h.Write(raw)
	return h.Sum(nil)
}

func TestScnetReadsSessionFromAppConfig(t *testing.T) {
	srv := fakeScnetServer(t, "scnet-session-token")
	defer srv.Close()
	old := provider.SetActivityKeyURL(srv.URL + "/acx/llm/api-key/createActivityApiKey")
	defer provider.SetActivityKeyURL(old)
	cfgPath := writeScnetSession(t, srv.URL, "21231938278", "scnet-access-token")

	sc := provider.NewScnet(provider.ScnetConfig{ID: "scnet", BaseURL: srv.URL + "/v1", SessionFile: cfgPath})
	if sc.Kind() != "scnet" {
		t.Fatalf("kind = %q", sc.Kind())
	}
	acc := &provider.Account{Name: "me"}
	if _, err := sc.Models(context.Background(), acc); err != nil {
		t.Fatalf("Models: %v", err)
	}
}

func TestScnetChatStreamViaBridge(t *testing.T) {
	srv := fakeScnetServer(t, "scnet-session-token")
	defer srv.Close()
	old := provider.SetActivityKeyURL(srv.URL + "/acx/llm/api-key/createActivityApiKey")
	defer provider.SetActivityKeyURL(old)
	cfgPath := writeScnetSession(t, srv.URL, "21231938278", "scnet-access-token")

	sc := provider.NewScnet(provider.ScnetConfig{ID: "scnet", BaseURL: srv.URL + "/v1", SessionFile: cfgPath})
	acc := &provider.Account{Name: "me"}
	var got []byte
	if err := sc.ChatStream(context.Background(), acc, &types.ChatRequest{
		Model:    "DeepSeek-V4.1-Flash",
		Messages: []types.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	}, func(b []byte) error { got = append(got, b...); return nil }); err != nil {
		t.Fatalf("ChatStream: %v", err)
	}
}

func TestScnetMissingSessionFails(t *testing.T) {
	provider.SetActivityKeyURL("https://www.scnet.cn/acx/llm/api-key/createActivityApiKey")
	sc := provider.NewScnet(provider.ScnetConfig{ID: "scnet", BaseURL: "http://127.0.0.1:1/v1"})
	acc := &provider.Account{Name: "me"}
	if _, err := sc.Models(context.Background(), acc); err == nil {
		t.Fatal("Models: want error when session file is missing")
	}
}
