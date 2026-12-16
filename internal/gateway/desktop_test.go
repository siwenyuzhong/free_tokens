package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"freetokens/internal/checkin"
	"freetokens/internal/gateway"
	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
	"freetokens/internal/types"
)

type fakeDesktopProv struct {
	id      string
	url     string
	release chan struct{} // Login blocks until closed
	checkin atomic.Int32
}

func (p *fakeDesktopProv) ID() string   { return p.id }
func (p *fakeDesktopProv) Kind() string { return "fake" }
func (p *fakeDesktopProv) Models(context.Context, *provider.Account) ([]string, error) {
	return []string{"m1"}, nil
}
func (p *fakeDesktopProv) ChatStream(context.Context, *provider.Account, *types.ChatRequest, func([]byte) error) error {
	return nil
}
func (p *fakeDesktopProv) Login(ctx context.Context, _ *provider.Account, onAuthURL func(string)) error {
	onAuthURL(p.url)
	select {
	case <-p.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (p *fakeDesktopProv) CheckIn(context.Context, *provider.Account) (string, error) {
	p.checkin.Add(1)
	return "credit=10", nil
}

func newDesktopTest(t *testing.T) (*httptest.Server, *store.Store, *fakeDesktopProv, *gateway.DesktopDeps, *atomic.Bool) {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	fp := &fakeDesktopProv{id: "fake", url: "https://example.test/login?state=abc", release: make(chan struct{})}
	accs := []*provider.Account{{Name: "me"}}
	pool := router.New()
	pool.AddProvider(fp, accs, []string{"m1"})

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"listen":"127.0.0.1:0","providers":[{"id":"fake","kind":"fake","accounts":[{"name":"me"}]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	down := &atomic.Bool{}
	deps := &gateway.DesktopDeps{
		CfgPath:    cfgPath,
		Runner:     checkin.New(st, pool),
		Providers:  map[string]provider.Provider{"fake": fp},
		Accounts:   map[string][]*provider.Account{"fake": accs},
		OnShutdown: func() { down.Store(true) },
	}
	srv := gateway.New(st, pool, "", "test")
	srv.SetDesktop(deps)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, st, fp, deps, down
}

func adminCall(t *testing.T, method, url string, body any) *http.Response {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestDesktopLoginStateMachine(t *testing.T) {
	ts, _, fp, _, _ := newDesktopTest(t)

	resp := adminCall(t, "POST", ts.URL+"/admin/login", map[string]any{"provider": "fake"})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("start login: %d", resp.StatusCode)
	}
	defer resp.Body.Close()

	// pending with the auth URL surfaced
	var st struct {
		State   string `json:"state"`
		AuthURL string `json:"auth_url"`
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		r := adminCall(t, "GET", ts.URL+"/admin/login/status?provider=fake", nil)
		_ = json.NewDecoder(r.Body).Decode(&st)
		r.Body.Close()
		if st.AuthURL != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("auth_url never surfaced")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.State != "pending" || st.AuthURL != fp.url {
		t.Fatalf("want pending+url, got %+v", st)
	}

	// duplicate start while pending -> 409
	if r := adminCall(t, "POST", ts.URL+"/admin/login", map[string]any{"provider": "fake"}); r.StatusCode != http.StatusConflict {
		t.Fatalf("want 409, got %d", r.StatusCode)
	}
	r := adminCall(t, "POST", ts.URL+"/admin/login", map[string]any{"provider": "nope"})
	if r.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown provider: want 404, got %d", r.StatusCode)
	}

	close(fp.release)
	deadline = time.Now().Add(2 * time.Second)
	for {
		r = adminCall(t, "GET", ts.URL+"/admin/login/status?provider=fake", nil)
		_ = json.NewDecoder(r.Body).Decode(&st)
		r.Body.Close()
		if st.State == "success" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("never reached success: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestDesktopLoginCancel(t *testing.T) {
	ts, _, _, _, _ := newDesktopTest(t)
	if r := adminCall(t, "POST", ts.URL+"/admin/login", map[string]any{"provider": "fake"}); r.StatusCode != http.StatusAccepted {
		t.Fatal("start failed")
	}
	r := adminCall(t, "POST", ts.URL+"/admin/login/cancel", map[string]any{"provider": "fake"})
	var out map[string]any
	_ = json.NewDecoder(r.Body).Decode(&out)
	r.Body.Close()
	if out["cancelled"] != true {
		t.Fatalf("want cancelled, got %v", out)
	}
	r = adminCall(t, "GET", ts.URL+"/admin/login/status?provider=fake", nil)
	var st struct{ State string }
	_ = json.NewDecoder(r.Body).Decode(&st)
	r.Body.Close()
	if st.State != "error" {
		t.Fatalf("want error after cancel, got %q", st.State)
	}
}

func TestDesktopCheckinUsageLogs(t *testing.T) {
	ts, st, fp, _, _ := newDesktopTest(t)

	r := adminCall(t, "POST", ts.URL+"/admin/checkin", map[string]any{})
	var rows []struct{ Status, Detail string }
	_ = json.NewDecoder(r.Body).Decode(&rows)
	r.Body.Close()
	if len(rows) != 1 || rows[0].Status != "ok" || rows[0].Detail != "credit=10" {
		t.Fatalf("checkin rows: %+v", rows)
	}
	if fp.checkin.Load() != 1 {
		t.Fatalf("provider called %d times", fp.checkin.Load())
	}

	// dedupe: second non-force run skips
	r = adminCall(t, "POST", ts.URL+"/admin/checkin", map[string]any{})
	_ = json.NewDecoder(r.Body).Decode(&rows)
	r.Body.Close()
	if len(rows) != 1 || rows[0].Status != "skip" {
		t.Fatalf("want skip, got %+v", rows)
	}
	if fp.checkin.Load() != 1 {
		t.Fatal("deduped checkin still hit the provider")
	}

	// force bypasses the dedupe
	r = adminCall(t, "POST", ts.URL+"/admin/checkin", map[string]any{"force": true})
	_ = json.NewDecoder(r.Body).Decode(&rows)
	r.Body.Close()
	if fp.checkin.Load() != 2 {
		t.Fatalf("force did not re-run: %d", fp.checkin.Load())
	}

	// usage + logs react to a logged request
	st.LogRequest(store.RequestLog{KeySecret: "sk-ft-x", Provider: "fake", Account: "me", Model: "m1", Status: "ok", PromptTokens: 5, CompletionTokens: 5})
	r = adminCall(t, "GET", ts.URL+"/admin/usage", nil)
	var usage struct {
		Keys  []map[string]any `json:"keys"`
		Daily []struct {
			Day    string `json:"day"`
			Reqs   int64  `json:"reqs"`
			Tokens int64  `json:"tokens"`
		} `json:"daily"`
	}
	_ = json.NewDecoder(r.Body).Decode(&usage)
	r.Body.Close()
	if len(usage.Daily) != 14 || usage.Daily[13].Tokens != 10 {
		t.Fatalf("daily: %+v", usage.Daily)
	}
	r = adminCall(t, "GET", ts.URL+"/admin/logs?kind=request&limit=10", nil)
	var logs []map[string]any
	_ = json.NewDecoder(r.Body).Decode(&logs)
	r.Body.Close()
	if len(logs) != 1 || logs[0]["model"] != "m1" {
		t.Fatalf("logs: %+v", logs)
	}
}

func TestDesktopConfigEndpoints(t *testing.T) {
	ts, _, _, deps, _ := newDesktopTest(t)

	r := adminCall(t, "GET", ts.URL+"/admin/config", nil)
	var got struct {
		Raw  string `json:"raw"`
		Path string `json:"path"`
	}
	_ = json.NewDecoder(r.Body).Decode(&got)
	r.Body.Close()
	if got.Path != deps.CfgPath || got.Raw == "" {
		t.Fatalf("get config: %+v", got)
	}

	// invalid json must be rejected without touching the file
	if r = adminCall(t, "PUT", ts.URL+"/admin/config", map[string]any{"raw": `{"providers":`}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad json: want 400, got %d", r.StatusCode)
	}
	r.Body.Close()
	// duplicate provider ids rejected too
	dup := `{"listen":"127.0.0.1:3456","providers":[{"id":"a","kind":"openaiapp","base_url":"x","accounts":[]},{"id":"a","kind":"openaiapp","base_url":"y","accounts":[]}]}`
	if r = adminCall(t, "PUT", ts.URL+"/admin/config", map[string]any{"raw": dup}); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("dup id: want 400, got %d", r.StatusCode)
	}
	r.Body.Close()
	orig, _ := os.ReadFile(deps.CfgPath)
	if string(orig) != got.Raw {
		t.Fatal("rejected PUT damaged the file")
	}

	good := `{"listen":"127.0.0.1:3456","providers":[{"id":"fake","kind":"openaiapp","base_url":"https://x.test","accounts":[{"name":"me","api_key":"k"}]}]}`
	r = adminCall(t, "PUT", ts.URL+"/admin/config", map[string]any{"raw": good})
	var out map[string]any
	_ = json.NewDecoder(r.Body).Decode(&out)
	r.Body.Close()
	if r.StatusCode != http.StatusOK || out["restart_required"] != true {
		t.Fatalf("put ok: %d %v", r.StatusCode, out)
	}
	now, _ := os.ReadFile(deps.CfgPath)
	if string(now) != good {
		t.Fatal("config not written")
	}
}

func TestDesktopShutdown(t *testing.T) {
	ts, _, _, _, down := newDesktopTest(t)
	r := adminCall(t, "POST", ts.URL+"/admin/shutdown", nil)
	r.Body.Close()
	if r.StatusCode != http.StatusAccepted {
		t.Fatalf("shutdown: %d", r.StatusCode)
	}
	deadline := time.Now().Add(2 * time.Second)
	for !down.Load() {
		if time.Now().After(deadline) {
			t.Fatal("OnShutdown never fired")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestDesktopCORS(t *testing.T) {
	ts, _, _, _, _ := newDesktopTest(t)

	req, _ := http.NewRequest(http.MethodOptions, ts.URL+"/admin/checkin", nil)
	req.Header.Set("Origin", "tauri://localhost")
	req.Header.Set("Access-Control-Request-Method", "POST")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("preflight: want 204, got %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "tauri://localhost" {
		t.Fatalf("origin not echoed: %q", got)
	}

	req, _ = http.NewRequest(http.MethodOptions, ts.URL+"/admin/checkin", nil)
	req.Header.Set("Origin", "https://evil.example.com")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("foreign origin got CORS headers")
	}

	// dev-mode origin (localhost with port) is whitelisted
	req, _ = http.NewRequest(http.MethodGet, ts.URL+"/admin/models", nil)
	req.Header.Set("Origin", "http://localhost:1420")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != "http://localhost:1420" {
		t.Fatalf("dev origin not echoed: %q", got)
	}
}
