package provider_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"freetokens/internal/provider"
	"freetokens/internal/types"
)

// devecoServer mimics the subset of deveco serve's v1 session protocol that
// DevEcoBridge drives: Basic auth, session create/message/wait, /event SSE and
// the bare-array message history.
func devecoServer(t *testing.T, wantUser, wantPass string) *httptest.Server {
	t.Helper()
	const sid = "ses_test123"
	mux := http.NewServeMux()
	checkAuth := func(w http.ResponseWriter, r *http.Request) bool {
		expected := "Basic " + base64.StdEncoding.EncodeToString([]byte(wantUser+":"+wantPass))
		if r.Header.Get("Authorization") != expected {
			w.Header().Set("WWW-Authenticate", `Basic realm="Secure Area"`)
			w.WriteHeader(http.StatusUnauthorized)
			return false
		}
		return true
	}
	mux.HandleFunc("/config/providers", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		fmt.Fprint(w, `{"providers":[{"id":"deveco","models":{"DeepSeek-V4.1-Flash-1017":{},"GLM-5.3":{}}}]}`)
	})
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		var in struct {
			Model struct {
				ProviderID string `json:"providerID"`
			} `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in)
		if in.Model.ProviderID != "deveco" {
			t.Errorf("session providerID = %q, want deveco", in.Model.ProviderID)
		}
		fmt.Fprintf(w, `{"id":%q}`, sid)
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"type\":\"server.connected\",\"properties\":{}}\n\n")
		flusher, _ := w.(http.Flusher)
		if flusher != nil {
			flusher.Flush()
		}
		<-r.Context().Done()
	})
	mux.HandleFunc("/session/"+sid+"/message", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		if r.Method == http.MethodPost {
			var in struct {
				Parts []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"parts"`
			}
			_ = json.NewDecoder(r.Body).Decode(&in)
			if len(in.Parts) != 1 || in.Parts[0].Type != "text" {
				t.Errorf("message parts = %+v", in.Parts)
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		fmt.Fprintf(w, `[{"info":{"role":"user"},"parts":[{"type":"text","text":"hi"}]},`+
			`{"info":{"role":"assistant","tokens":{"input":10,"output":4}},"parts":[{"type":"text","text":"OK"}]}]`)
	})
	mux.HandleFunc("/session/"+sid+"/wait", func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/session/"+sid, func(w http.ResponseWriter, r *http.Request) {
		if !checkAuth(w, r) {
			return
		}
		fmt.Fprint(w, "true")
	})
	return httptest.NewServer(mux)
}

// newDevECOWithService writes a service.json pointing at srv and returns a
// bridge configured to read it.
func newDevECOWithService(t *testing.T, srv *httptest.Server) *provider.DevEcoBridge {
	t.Helper()
	dir := t.TempDir()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(u.Port())
	pass := "testpass"
	desc := fmt.Sprintf(`{"port":%d,"password":%q}`, port, pass)
	if err := os.WriteFile(filepath.Join(dir, "service.json"), []byte(desc), 0o600); err != nil {
		t.Fatal(err)
	}
	return provider.NewDevEcoBridge(provider.DevEcoBridgeConfig{ID: "deveco", ServiceDir: dir})
}

func TestDevECOModels(t *testing.T) {
	srv := devecoServer(t, "deveco", "testpass")
	defer srv.Close()
	p := newDevECOWithService(t, srv)
	models, err := p.Models(context.Background(), &provider.Account{})
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != 2 || models[0] != "DeepSeek-V4.1-Flash-1017" || models[1] != "GLM-5.3" {
		t.Fatalf("models = %v", models)
	}
}

func TestDevECOChatStreamNonStreaming(t *testing.T) {
	srv := devecoServer(t, "deveco", "testpass")
	defer srv.Close()
	p := newDevECOWithService(t, srv)
	req := &types.ChatRequest{
		Model: "DeepSeek-V4.1-Flash-1017",
		Messages: []types.Message{{
			Role: "user", Content: json.RawMessage(`"hi"`),
		}},
	}
	var chunks [][]byte
	err := p.ChatStream(context.Background(), &provider.Account{}, req, func(d []byte) error {
		chunks = append(chunks, d)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 2 || string(chunks[1]) != "[DONE]" {
		t.Fatalf("chunks = %d: %q", len(chunks), chunks)
	}
	var out types.ChatResponse
	if err := json.Unmarshal(chunks[0], &out); err != nil {
		t.Fatalf("aggregate not JSON: %v", err)
	}
	if len(out.Choices) != 1 || out.Choices[0].FinishReason != "stop" {
		t.Fatalf("choices = %+v", out.Choices)
	}
	var text string
	_ = json.Unmarshal(out.Choices[0].Message.Content, &text)
	if !strings.Contains(text, "OK") {
		t.Errorf("text = %q", text)
	}
	if out.Usage == nil || out.Usage.PromptTokens != 10 || out.Usage.CompletionTokens != 4 {
		t.Errorf("usage = %+v", out.Usage)
	}
}
