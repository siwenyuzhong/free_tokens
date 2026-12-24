package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
	"freetokens/internal/types"
)

type Server struct {
	st         *store.Store
	pool       *router.Pool
	adminToken string
	listen     string
	desktop    *DesktopDeps
	loginJobs  map[string]*loginJob
	jobsMu     sync.Mutex
}

func New(st *store.Store, pool *router.Pool, adminToken, listen string) *Server {
	return &Server{st: st, pool: pool, adminToken: adminToken, listen: listen,
		loginJobs: map[string]*loginJob{}}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", s.requireKey(s.handleModels))
	mux.HandleFunc("POST /v1/chat/completions", s.requireKey(s.handleChat))
	mux.HandleFunc("POST /v1/messages", s.requireKey(s.handleMessages))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("POST /admin/keys", s.requireAdmin(s.handleCreateKey))
	mux.HandleFunc("GET /admin/keys", s.requireAdmin(s.handleListKeys))
	mux.HandleFunc("DELETE /admin/keys/{id}", s.requireAdmin(s.handleRevokeKey))
	mux.HandleFunc("GET /admin/pool", s.requireAdmin(s.handlePoolStatus))
	if s.desktop != nil {
		s.registerDesktop(mux)
	}
	return corsWrap(mux)
}

// ServeCtx runs the gateway until ctx is cancelled, then drains connections.
func (s *Server) ServeCtx(ctx context.Context) error {
	httpSrv := &http.Server{
		Addr:              s.listen,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		err := httpSrv.ListenAndServe()
		if err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	log.Printf("freetokens gateway listening on http://%s", s.listen)
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(sctx)
		return nil
	}
}

func (s *Server) Serve() error { return s.ServeCtx(context.Background()) }

// ---- middleware ----

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func openaiError(w http.ResponseWriter, code int, msg, errType string) {
	writeJSON(w, code, map[string]any{"error": map[string]any{"message": msg, "type": errType}})
}

func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.adminToken != "" {
			if r.Header.Get("Authorization") != "Bearer "+s.adminToken {
				openaiError(w, http.StatusForbidden, "bad admin token", "auth_error")
				return
			}
		} else {
			// no explicit token: only allow loopback callers
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			if !net.ParseIP(host).IsLoopback() {
				openaiError(w, http.StatusForbidden, "admin requires ADMIN_TOKEN off-loopback", "auth_error")
				return
			}
		}
		h(w, r)
	}
}

type keyCtxKey struct{}

func (s *Server) requireKey(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		secret := strings.TrimPrefix(auth, "Bearer ")
		if secret == auth {
			secret = r.Header.Get("x-api-key") // Anthropic-style clients
		}
		if secret == "" {
			secret = r.Header.Get("x-api-key")
		}
		if secret == "" {
			openaiError(w, http.StatusUnauthorized, "missing api key", "auth_error")
			return
		}
		key, err := s.st.GetKeyBySecret(secret)
		if err != nil || key == nil || key.Disabled {
			openaiError(w, http.StatusUnauthorized, "invalid api key", "auth_error")
			return
		}
		if key.DailyTokenLimit > 0 {
			used, _ := s.st.TokensUsedToday(secret)
			if used >= key.DailyTokenLimit {
				openaiError(w, http.StatusTooManyRequests,
					fmt.Sprintf("daily token budget exhausted (%d/%d)", used, key.DailyTokenLimit),
					"insufficient_quota")
				return
			}
		}
		h(w, r.WithContext(context.WithValue(r.Context(), keyCtxKey{}, key)))
	}
}

// ---- /v1/models ----

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	data := []map[string]any{}
	for _, m := range s.pool.Models() {
		data = append(data, map[string]any{"id": m, "object": "model"})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

// ---- /v1/chat/completions with ordered failover ----

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	key := r.Context().Value(keyCtxKey{}).(*store.APIKey)
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		openaiError(w, http.StatusBadRequest, "read body: "+err.Error(), "invalid_request_error")
		return
	}
	req, err := types.ParseEnvelope(body)
	if err != nil {
		openaiError(w, http.StatusBadRequest, "invalid json: "+err.Error(), "invalid_request_error")
		return
	}
	req.RawBody = body
	req.SessionSeed = req.ComputeSessionSeed()

	candidates := s.pool.Pick(req.Model, req.SessionSeed)
	if len(candidates) == 0 {
		openaiError(w, http.StatusNotFound,
			fmt.Sprintf("model %q not served by any active account", req.Model), "model_not_found")
		return
	}

	if req.Stream {
		s.serveStream(r, w, key, req, candidates)
		return
	}
	s.serveJSON(r, w, key, req, candidates)
}

// serveJSON tries targets until one succeeds, then writes the OpenAI-format result.
func (s *Server) serveJSON(r *http.Request, w http.ResponseWriter, key *store.APIKey,
	req *types.ChatRequest, candidates []router.Target) {
	var lastErr error
	for _, t := range candidates {
		var final []byte
		err := t.Provider.ChatStream(r.Context(), t.Account, req, func(data []byte) error {
			if string(data) != "[DONE]" {
				final = data
			}
			return nil
		})
		if err != nil {
			lastErr = err
			s.pool.Report(t, err)
			log.Printf("failover: %s/%s: %v", t.Provider.ID(), t.Account.Name, err)
			continue
		}
		s.pool.Bind(req.SessionSeed, t)
		s.logRequest(key, t, req, final, "ok")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(final)
		return
	}
	class := "upstream_error"
	code := http.StatusBadGateway
	if provider.IsQuota(lastErr) {
		code, class = http.StatusTooManyRequests, "insufficient_quota"
	} else if provider.IsAuth(lastErr) {
		code, class = http.StatusServiceUnavailable, "account_unavailable"
	} else if provider.IsSuspended(lastErr) {
		code, class = http.StatusForbidden, "account_suspended"
	}
	openaiError(w, code, "all accounts failed: "+lastErr.Error(), class)
	s.logRequest(key, candidates[0], req, nil, "error")
}

func (s *Server) serveStream(r *http.Request, w http.ResponseWriter, key *store.APIKey,
	req *types.ChatRequest, candidates []router.Target) {
	var lastErr error
	for _, t := range candidates {
		fw := &sseFlusher{w: w}
		usage := &types.Usage{}
		err := t.Provider.ChatStream(r.Context(), t.Account, req, func(data []byte) error {
			if string(data) == "[DONE]" {
				return nil
			}
			var c types.Chunk
			if json.Unmarshal(data, &c) == nil && c.Usage != nil {
				usage = c.Usage
			}
			return fw.send(data)
		})
		if fw.started() {
			// bytes already on the wire: report the failure in-band, can't failover
			if err != nil {
				_ = fw.sendError(err)
			}
			s.pool.Report(t, err)
			s.logRequestUsage(key, t, req, usage, "ok-stream")
			return
		}
		if err != nil {
			lastErr = err
			s.pool.Report(t, err)
			log.Printf("stream failover: %s/%s: %v", t.Provider.ID(), t.Account.Name, err)
			continue
		}
		// provider errored before emitting: nothing written, keep trying
		if lastErr == nil {
			lastErr = fmt.Errorf("%s/%s returned no data", t.Provider.ID(), t.Account.Name)
		}
	}
	class, code := "upstream_error", http.StatusBadGateway
	if provider.IsQuota(lastErr) {
		class, code = "insufficient_quota", http.StatusTooManyRequests
	} else if provider.IsAuth(lastErr) {
		class, code = "account_unavailable", http.StatusServiceUnavailable
	} else if provider.IsSuspended(lastErr) {
		class, code = "account_suspended", http.StatusForbidden
	}
	openaiError(w, code, "all accounts failed: "+lastErr.Error(), class)
	s.logRequest(key, candidates[0], req, nil, "error")
}

// ---- admin ----

func (s *Server) handleCreateKey(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name            string `json:"name"`
		DailyTokenLimit int64  `json:"daily_token_limit"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Name == "" {
		in.Name = "unnamed"
	}
	k, err := s.st.CreateKey(in.Name, in.DailyTokenLimit)
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, k)
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.st.ListKeys()
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, keys)
}

func (s *Server) handleRevokeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var n int64
	fmt.Sscanf(id, "%d", &n)
	if err := s.st.RevokeKey(n); err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"revoked": n})
}

func (s *Server) handlePoolStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.pool.Status())
}

// ---- helpers ----

func (s *Server) logRequest(key *store.APIKey, t router.Target, req *types.ChatRequest, respBody []byte, status string) {
	u := extractUsage(respBody)
	s.logRequestUsage(key, t, req, u, status)
}

func (s *Server) logRequestUsage(key *store.APIKey, t router.Target, req *types.ChatRequest, u *types.Usage, status string) {
	if u == nil {
		u = &types.Usage{}
	}
	if u.PromptTokens == 0 && u.CompletionTokens == 0 {
		u = estimate(req)
	}
	s.st.LogRequest(store.RequestLog{
		KeySecret: key.Secret, Provider: t.Provider.ID(), Account: t.Account.Name,
		Model: req.Model, Status: status, PromptTokens: u.PromptTokens, CompletionTokens: u.CompletionTokens,
	})
}

func extractUsage(body []byte) *types.Usage {
	var v struct {
		Usage types.Usage `json:"usage"`
	}
	if json.Unmarshal(body, &v) == nil && (v.Usage.PromptTokens > 0 || v.Usage.CompletionTokens > 0) {
		return &v.Usage
	}
	return nil
}

func estimate(req *types.ChatRequest) *types.Usage {
	var chars int
	for _, m := range req.Messages {
		chars += len(m.Role) + len(m.Content)
		for _, tc := range m.ToolCalls {
			chars += len(tc.Function.Arguments) + len(tc.Function.Name)
		}
	}
	return &types.Usage{PromptTokens: chars / 4, TotalTokens: chars / 4}
}
