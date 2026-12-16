package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"freetokens/internal/checkin"
	"freetokens/internal/config"
	"freetokens/internal/provider"
	"freetokens/internal/router"
	"freetokens/internal/store"
)

// DesktopDeps wires the /admin/* control-plane endpoints the Tauri app uses.
// It is only set by `freetokens serve` when a desktop host asks for it;
// plain CLI serves keep the exact same behaviour without it.
type DesktopDeps struct {
	CfgPath    string
	Runner     *checkin.Runner
	Providers  map[string]provider.Provider // every provider, even ones skipped by model discovery
	Accounts   map[string][]*provider.Account
	OnShutdown func()
}

func (s *Server) SetDesktop(d *DesktopDeps) { s.desktop = d }

type modelRow struct {
	Model       string `json:"model"`
	Provider    string `json:"provider"`
	DisplayName string `json:"display_name,omitempty"`
	Free        bool   `json:"free,omitempty"`
}

type checkinRow struct {
	Provider string `json:"provider"`
	Account  string `json:"account"`
	Status   string `json:"status"`
	Detail   string `json:"detail"`
}

type loginStatus struct {
	State        string `json:"state"` // idle | pending | success | error | expired
	AuthURL      string `json:"auth_url,omitempty"`
	Detail       string `json:"detail,omitempty"`
	AccountIndex int    `json:"account_index"`
	AccountTotal int    `json:"account_total"`
}

type keyUsageRow struct {
	ID        int64  `json:"id"`
	Secret    string `json:"secret"`
	Name      string `json:"name"`
	Daily     int64  `json:"daily_token_limit"`
	Disabled  bool   `json:"disabled"`
	UsedToday int64  `json:"used_today"`
}

type loginJob struct {
	mu        sync.Mutex
	state     string
	authURL   string
	detail    string
	idx       int
	total     int
	cancel    context.CancelFunc
	provider  string
	cancelled bool
}

func (j *loginJob) edit(f func(*loginJob)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	f(j)
}

func (j *loginJob) snapshot() loginStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	return loginStatus{State: j.state, AuthURL: j.authURL, Detail: j.detail, AccountIndex: j.idx, AccountTotal: j.total}
}

func (s *Server) registerDesktop(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/models", s.requireAdmin(s.handleDesktopModels))
	mux.HandleFunc("GET /admin/models/stream", s.requireAdmin(s.handleDesktopModelsStream))
	mux.HandleFunc("POST /admin/checkin", s.requireAdmin(s.handleDesktopCheckin))
	mux.HandleFunc("POST /admin/login", s.requireAdmin(s.handleLoginStart))
	mux.HandleFunc("GET /admin/login/status", s.requireAdmin(s.handleLoginStatus))
	mux.HandleFunc("POST /admin/login/cancel", s.requireAdmin(s.handleLoginCancel))
	mux.HandleFunc("GET /admin/usage", s.requireAdmin(s.handleUsage))
	mux.HandleFunc("GET /admin/logs", s.requireAdmin(s.handleLogs))
	mux.HandleFunc("GET /admin/config", s.requireAdmin(s.handleGetConfig))
	mux.HandleFunc("PUT /admin/config", s.requireAdmin(s.handlePutConfig))
	mux.HandleFunc("POST /admin/shutdown", s.requireAdmin(s.handleShutdown))
	mux.HandleFunc("GET /admin/ledger", s.requireAdmin(s.handleLedgerList))
	mux.HandleFunc("POST /admin/ledger", s.requireAdmin(s.handleLedgerCreate))
	mux.HandleFunc("PUT /admin/ledger/{id}", s.requireAdmin(s.handleLedgerUpdate))
	mux.HandleFunc("DELETE /admin/ledger/{id}", s.requireAdmin(s.handleLedgerDelete))
	mux.HandleFunc("GET /admin/balance", s.requireAdmin(s.handleBalance))
	mux.HandleFunc("GET /admin/balance/stream", s.requireAdmin(s.handleBalanceStream))
}

func (s *Server) handleDesktopModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	rows := []modelRow{}
	for _, mi := range s.pool.Describe(ctx) {
		rows = append(rows, modelRow{Model: mi.Model, Provider: mi.Provider, DisplayName: mi.DisplayName, Free: mi.Free})
	}
	writeJSON(w, http.StatusOK, rows)
}

// handleDesktopModelsStream is the same list as /admin/models, written as it is
// discovered: one NDJSON line per provider group, in the order the upstreams answer.
//
// Building the whole list first made the page wait for the slowest provider — one
// upstream with a slow /models call held back labels every other provider had already
// given. Here each provider is asked concurrently and its rows are flushed the moment
// it replies, which is what lets the page show whichever answer arrives first.
func (s *Server) handleDesktopModelsStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.handleDesktopModels(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	// DescribeStream runs the callback from each provider's own goroutine; the write and
	// the flush have to be serialised or a line could land inside another one.
	var mu sync.Mutex
	s.pool.DescribeStream(ctx, func(pair router.Pair, descs []provider.ModelDesc) {
		row := modelRow{Model: pair.Model, Provider: pair.Provider}
		for _, d := range descs {
			if d.Name == pair.Model {
				row.DisplayName = d.DisplayName
				row.Free = d.Free
				break
			}
		}
		b, err := json.Marshal(row)
		if err != nil {
			return
		}
		b = append(b, '\n')
		mu.Lock()
		_, _ = w.Write(b)
		flusher.Flush()
		mu.Unlock()
	})
}

func (s *Server) handleDesktopCheckin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Provider string `json:"provider"`
		Force    bool   `json:"force"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	results := s.desktop.Runner.RunFiltered(r.Context(), in.Provider, in.Force)
	rows := []checkinRow{}
	for _, res := range results {
		rows = append(rows, checkinRow{res.Provider, res.Account, res.Status, res.Detail})
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) job(pid string) *loginJob {
	s.jobsMu.Lock()
	defer s.jobsMu.Unlock()
	return s.loginJobs[pid]
}

func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	var in struct{ Provider string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	if in.Provider == "" {
		openaiError(w, http.StatusBadRequest, "provider is required", "invalid_request_error")
		return
	}
	prov, ok := s.desktop.Providers[in.Provider]
	if !ok {
		openaiError(w, http.StatusNotFound, "provider "+in.Provider+" not in config", "invalid_request_error")
		return
	}
	lg, ok := prov.(provider.Loginer)
	if !ok {
		openaiError(w, http.StatusBadRequest, "provider does not support browser login", "invalid_request_error")
		return
	}
	accs := s.desktop.Accounts[in.Provider]
	if len(accs) == 0 {
		openaiError(w, http.StatusBadRequest, "provider has no accounts", "invalid_request_error")
		return
	}
	if j := s.job(in.Provider); j != nil && j.snapshot().State == "pending" {
		openaiError(w, http.StatusConflict, "a login for "+in.Provider+" is already in progress", "conflict")
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	job := &loginJob{state: "pending", total: len(accs), cancel: cancel, provider: in.Provider}
	s.jobsMu.Lock()
	s.loginJobs[in.Provider] = job
	s.jobsMu.Unlock()

	go func() {
		defer cancel()
		for i, acc := range accs {
			job.edit(func(j *loginJob) { j.idx = i + 1 })
			err := lg.Login(ctx, acc, func(u string) {
				job.edit(func(j *loginJob) { j.authURL = u })
			})
			if err != nil {
				job.edit(func(j *loginJob) {
					if j.cancelled {
						return // the cancel handler already recorded the outcome
					}
					state := "error"
					if errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
						state = "expired"
					}
					j.state = state
					j.detail = err.Error()
				})
				return
			}
			job.edit(func(j *loginJob) {
				j.detail = fmt.Sprintf("登录成功: %s/%s（票据已持久化，之后自动续期）", in.Provider, acc.Name)
			})
		}
		job.edit(func(j *loginJob) { j.state = "success" })
	}()
	writeJSON(w, http.StatusAccepted, map[string]any{"started": true, "provider": in.Provider})
}

func (s *Server) handleLoginStatus(w http.ResponseWriter, r *http.Request) {
	pid := r.URL.Query().Get("provider")
	if pid == "" {
		openaiError(w, http.StatusBadRequest, "provider is required", "invalid_request_error")
		return
	}
	j := s.job(pid)
	if j == nil {
		writeJSON(w, http.StatusOK, loginStatus{State: "idle"})
		return
	}
	writeJSON(w, http.StatusOK, j.snapshot())
}

func (s *Server) handleLoginCancel(w http.ResponseWriter, r *http.Request) {
	var in struct{ Provider string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	j := s.job(in.Provider)
	if j == nil || j.snapshot().State != "pending" {
		writeJSON(w, http.StatusOK, map[string]any{"cancelled": false})
		return
	}
	j.edit(func(x *loginJob) { x.cancelled = true; x.state = "error"; x.detail = "已手动取消" })
	j.cancel()
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": true})
}

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	keys, err := s.st.ListKeys()
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	keyRows := []keyUsageRow{}
	for _, k := range keys {
		used, _ := s.st.TokensUsedToday(k.Secret)
		keyRows = append(keyRows, keyUsageRow{k.ID, k.Secret, k.Name, k.DailyTokenLimit, k.Disabled, used})
	}
	daily, err := s.st.DailyTotals(14)
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": keyRows, "daily": daily})
}

func (s *Server) handleLogs(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset < 0 {
		offset = 0
	}
	switch r.URL.Query().Get("kind") {
	case "checkin":
		rows, err := s.st.ListCheckinLogs(limit, offset)
		if err != nil {
			openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
			return
		}
		writeJSON(w, http.StatusOK, rows)
	default:
		rows, err := s.st.ListRequestLogs(limit, offset)
		if err != nil {
			openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
			return
		}
		writeJSON(w, http.StatusOK, rows)
	}
}

func (s *Server) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	b, err := os.ReadFile(s.desktop.CfgPath)
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	mtime := ""
	if fi, err := os.Stat(s.desktop.CfgPath); err == nil {
		mtime = fi.ModTime().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, map[string]any{"raw": string(b), "mtime": mtime, "path": s.desktop.CfgPath})
}

func validateConfigRaw(raw string) error {
	var c config.Config
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return fmt.Errorf("invalid json: %w", err)
	}
	seen := map[string]bool{}
	for _, p := range c.Providers {
		if p.ID == "" || p.Kind == "" {
			return fmt.Errorf("provider with empty id/kind: %q", p.ID)
		}
		if seen[p.ID] {
			return fmt.Errorf("duplicate provider id %q", p.ID)
		}
		seen[p.ID] = true
	}
	return nil
}

func (s *Server) handlePutConfig(w http.ResponseWriter, r *http.Request) {
	var in struct{ Raw string }
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		openaiError(w, http.StatusBadRequest, "body must be {raw: ...}", "invalid_request_error")
		return
	}
	if err := validateConfigRaw(in.Raw); err != nil {
		openaiError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	tmp := s.desktop.CfgPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(in.Raw), 0o600); err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	if err := os.Rename(tmp, s.desktop.CfgPath); err != nil {
		_ = os.Remove(tmp)
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "restart_required": true})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusAccepted, map[string]any{"shutting_down": true})
	go func() {
		time.Sleep(100 * time.Millisecond) // let the response hit the wire first
		s.desktop.OnShutdown()
	}()
}

// ---- token ledger ----

type balanceRow struct {
	Provider  string  `json:"provider"`
	Account   string  `json:"account"`
	State     string  `json:"state"` // ok | unsupported | error
	Remaining float64 `json:"remaining"`
	Total     float64 `json:"total"`
	Used      float64 `json:"used"`
	Unit      string  `json:"unit,omitempty"`
	Detail    string  `json:"detail,omitempty"`
}

// handleBalance reports remaining credits per (provider, account): live via
// provider.Usageer where upstream exposes a quota API, else the latest
// check-in outcome as the best available signal.
func (s *Server) handleBalance(w http.ResponseWriter, r *http.Request) {
	ids := make([]string, 0, len(s.desktop.Providers))
	for id := range s.desktop.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	rows := []balanceRow{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, id := range ids {
		prov := s.desktop.Providers[id]
		for _, acc := range s.desktop.Accounts[id] {
			wg.Add(1)
			go func(prov provider.Provider, acc *provider.Account, id string) {
				defer wg.Done()
				row := s.balanceOf(r.Context(), prov, acc, id)
				mu.Lock()
				rows = append(rows, row)
				mu.Unlock()
			}(prov, acc, id)
		}
	}
	wg.Wait()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Provider != rows[j].Provider {
			return rows[i].Provider < rows[j].Provider
		}
		return rows[i].Account < rows[j].Account
	})
	writeJSON(w, http.StatusOK, rows)
}

// balanceOf queries one (provider, account) pair. Shared by the batch endpoint
// and the streaming endpoint so their results stay identical.
func (s *Server) balanceOf(ctx context.Context, prov provider.Provider, acc *provider.Account, id string) balanceRow {
	row := balanceRow{Provider: id, Account: acc.Name, State: "unsupported"}
	u, ok := prov.(provider.Usageer)
	if ok {
		qctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		info, err := u.Usage(qctx, acc)
		cancel()
		switch {
		case err != nil:
			row.State, row.Detail = "error", err.Error()
		case info == nil:
			// provider implements Usageer but has no live quota API
			row.State = "unsupported"
		default:
			row.State = "ok"
			row.Total, row.Used, row.Unit = info.Quota, info.Used, info.Unit
			row.Remaining = info.Quota - info.Used
			if info.ResetText != "" {
				row.Detail = info.ResetText
			}
		}
	}
	if row.State == "unsupported" {
		if status, _, day, found := s.st.LatestCheckin(id); found {
			if status == "ok" {
				row.Detail = fmt.Sprintf("今日已签到（%s）；该上游未开放余额查询接口", day)
			} else {
				row.Detail = fmt.Sprintf("最近签到失败（%s）；该上游未开放余额查询接口", day)
			}
		} else {
			row.Detail = "该上游未开放余额查询接口"
		}
	}
	return row
}

// handleBalanceStream streams each (provider, account) balance as one NDJSON
// line the moment its query finishes — fast providers show up while slow ones
// are still being queried, instead of the whole batch waiting on the slowest
// upstream. The frontend renders rows as they arrive.
func (s *Server) handleBalanceStream(w http.ResponseWriter, r *http.Request) {
	ids := make([]string, 0, len(s.desktop.Providers))
	for id := range s.desktop.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	flusher, ok := w.(http.Flusher)
	if !ok {
		s.handleBalance(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/x-ndjson; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	var wg sync.WaitGroup
	var mu sync.Mutex
	for _, id := range ids {
		prov := s.desktop.Providers[id]
		for _, acc := range s.desktop.Accounts[id] {
			wg.Add(1)
			go func(prov provider.Provider, acc *provider.Account, id string) {
				defer wg.Done()
				row := s.balanceOf(r.Context(), prov, acc, id)
				b, err := json.Marshal(row)
				if err != nil {
					return
				}
				b = append(b, '\n')
				// One writer at a time: lines must not interleave mid-JSON.
				mu.Lock()
				_, _ = w.Write(b)
				flusher.Flush()
				mu.Unlock()
			}(prov, acc, id)
		}
	}
	wg.Wait()
}

type ledgerInput struct {
	Vendor  string `json:"vendor"`
	BaseURL string `json:"base_url"`
	ModelID string `json:"model_id"`
	APIKey  string `json:"api_key"`
	Note    string `json:"note"`
}

func (in *ledgerInput) validate() error {
	if strings.TrimSpace(in.Vendor) == "" {
		return errors.New("vendor is required")
	}
	if strings.TrimSpace(in.BaseURL) == "" {
		return errors.New("base_url is required")
	}
	if strings.TrimSpace(in.ModelID) == "" {
		return errors.New("model_id is required")
	}
	if strings.TrimSpace(in.APIKey) == "" {
		return errors.New("api_key is required")
	}
	return nil
}

func (s *Server) handleLedgerList(w http.ResponseWriter, r *http.Request) {
	rows, err := s.st.ListLedger()
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	if rows == nil {
		rows = []store.LedgerEntry{}
	}
	writeJSON(w, http.StatusOK, rows)
}

func (s *Server) handleLedgerCreate(w http.ResponseWriter, r *http.Request) {
	var in ledgerInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		openaiError(w, http.StatusBadRequest, "invalid json: "+err.Error(), "invalid_request_error")
		return
	}
	if err := in.validate(); err != nil {
		openaiError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	e, err := s.st.CreateLedger(strings.TrimSpace(in.Vendor), strings.TrimSpace(in.BaseURL),
		strings.TrimSpace(in.ModelID), strings.TrimSpace(in.APIKey), in.Note)
	if err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, e)
}

func (s *Server) handleLedgerUpdate(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		openaiError(w, http.StatusBadRequest, "bad id", "invalid_request_error")
		return
	}
	var in ledgerInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		openaiError(w, http.StatusBadRequest, "invalid json: "+err.Error(), "invalid_request_error")
		return
	}
	if err := in.validate(); err != nil {
		openaiError(w, http.StatusBadRequest, err.Error(), "invalid_request_error")
		return
	}
	if err := s.st.UpdateLedger(id, strings.TrimSpace(in.Vendor), strings.TrimSpace(in.BaseURL),
		strings.TrimSpace(in.ModelID), strings.TrimSpace(in.APIKey), in.Note); err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": id})
}

func (s *Server) handleLedgerDelete(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		openaiError(w, http.StatusBadRequest, "bad id", "invalid_request_error")
		return
	}
	if err := s.st.DeleteLedger(id); err != nil {
		openaiError(w, http.StatusInternalServerError, err.Error(), "internal")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": id})
}
