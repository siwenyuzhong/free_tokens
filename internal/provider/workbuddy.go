package provider

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"freetokens/internal/types"
)

// WorkBuddy (Tencent copilot.tencent.com) adapter. The desktop app logs in
// once via a browser handoff, then lives on an auto-refreshing token pair;
// we replicate that: state -> authUrl (user logs in) -> poll token ->
// persist -> refresh before expiry.

const (
	wbPendingCode   = 11217 // auth/token poll: user has not finished yet
	wbRefreshMargin = 10 * time.Minute
)

type WorkbuddyConfig struct {
	ID       string            `json:"id"`
	Endpoint string            `json:"endpoint"` // default https://copilot.tencent.com
	Platform string            `json:"platform"` // default workbuddy
	ModelMap map[string]string `json:"model_map"`
}

type Workbuddy struct {
	cfg       WorkbuddyConfig
	http      *http.Client
	credStore CredStore
	mu        sync.Mutex
	creds     map[*Account]*wbCred
}

type wbCred struct {
	access  string
	refresh string
	expire  time.Time
	uid     string
}

func NewWorkbuddy(cfg WorkbuddyConfig) *Workbuddy {
	if cfg.Endpoint == "" {
		cfg.Endpoint = "https://www.workbuddy.cn"
	}
	if cfg.Platform == "" {
		cfg.Platform = "workbuddy"
	}
	return &Workbuddy{cfg: cfg, http: &http.Client{Timeout: 0}, creds: map[*Account]*wbCred{}}
}

func (p *Workbuddy) SetCredStore(cs CredStore) { p.credStore = cs }

func (p *Workbuddy) ID() string   { return p.cfg.ID }
func (p *Workbuddy) Kind() string { return "workbuddy" }

func (p *Workbuddy) endpoint() string { return strings.TrimRight(p.cfg.Endpoint, "/") }

// stable device nonce: the desktop sends ww_device_nonce so the web login
// can bind the session back to this device; a deterministic value keeps one
// identity across processes (same lesson as Qoder's session cap).
func (p *Workbuddy) deviceNonce(acc *Account) string {
	h := md5.Sum([]byte(p.cfg.ID + "\x00" + acc.Name + "\x00workbuddy-nonce"))
	return hex.EncodeToString(h[:])
}

func (p *Workbuddy) credKey(acc *Account) string {
	h := md5.Sum([]byte(p.cfg.ID + "\x00" + acc.Name + "\x00" + p.deviceNonce(acc)))
	return "workbuddy:" + p.cfg.ID + ":" + acc.Name + ":" + hex.EncodeToString(h[:6])
}

type wbCredSnap struct {
	Access  string
	Refresh string
	Expires time.Time
	UID     string
}

func (p *Workbuddy) saveCred(acc *Account, c *wbCred) {
	if p.credStore == nil {
		return
	}
	b, err := json.Marshal(wbCredSnap{c.access, c.refresh, c.expire, c.uid})
	if err == nil {
		p.credStore.SetCred(p.credKey(acc), string(b))
	}
}

func (p *Workbuddy) loadCred(acc *Account) *wbCred {
	if p.credStore == nil {
		return nil
	}
	s, ok := p.credStore.GetCred(p.credKey(acc))
	if !ok {
		return nil
	}
	var snap wbCredSnap
	if json.Unmarshal([]byte(s), &snap) != nil || snap.Access == "" {
		return nil
	}
	return &wbCred{access: snap.Access, refresh: snap.Refresh, expire: snap.Expires, uid: snap.UID}
}

// request sends one core-api call; returns the unwrapped "data" object.
// The server envelopes every response as {code, msg, data}.
func (p *Workbuddy) request(ctx context.Context, method, path string, body any, hdr map[string]string) (map[string]any, int, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.endpoint()+path, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, ClassifyHTTPError(resp, raw)
	}
	var env struct {
		Code int            `json:"code"`
		Msg  string         `json:"msg"`
		Data map[string]any `json:"data"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return nil, resp.StatusCode, fmt.Errorf("workbuddy: unparseable response: %s", snippet(raw))
	}
	if env.Data == nil && env.Code != 0 {
		return nil, resp.StatusCode, fmt.Errorf("workbuddy: code=%d msg=%s", env.Code, env.Msg)
	}
	return env.Data, resp.StatusCode, nil
}

// applyAuth adds the session headers the app sends with authenticated calls.
func (p *Workbuddy) applyAuth(req map[string]string, c *wbCred) {
	if req == nil {
		return
	}
	req["Authorization"] = "Bearer " + c.access
	if c.uid != "" {
		req["X-User-Id"] = c.uid
	}
}

// Login performs the desktop web handoff: fetch a state, hand back the
// browser URL via onAuthURL, then poll until the user finishes signing in.
func (p *Workbuddy) Login(ctx context.Context, acc *Account, onAuthURL func(string)) error {
	hdr := map[string]string{"X-No-Authorization": "true", "X-Device-Nonce": p.deviceNonce(acc)}
	data, _, err := p.request(ctx, http.MethodPost,
		"/v2/plugin/auth/state?platform="+neturl.QueryEscape(p.cfg.Platform), map[string]any{}, hdr)
	if err != nil {
		return fmt.Errorf("auth state: %w", err)
	}
	state := firstString(data, "state")
	authURL := firstString(data, "authUrl", "auth_url")
	if state == "" || authURL == "" {
		return fmt.Errorf("auth state missing fields: %v", data)
	}
	if !strings.Contains(authURL, "ww_device_nonce") {
		if u, err := neturl.Parse(authURL); err == nil {
			q := u.Query()
			q.Set("ww_device_nonce", p.deviceNonce(acc))
			u.RawQuery = q.Encode()
			authURL = u.String()
		}
	}
	onAuthURL(authURL)

	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		d, _, err := p.request(ctx, http.MethodGet,
			"/v2/plugin/auth/token?state="+neturl.QueryEscape(state), nil,
			map[string]string{"X-No-Authorization": "true"})
		if err != nil {
			if strings.Contains(err.Error(), fmt.Sprintf("code=%d", wbPendingCode)) {
				continue // still waiting on the browser
			}
			return fmt.Errorf("token poll: %w", err)
		}
		if c := parseWBCred(d); c != nil && c.access != "" {
			p.mu.Lock()
			p.creds[acc] = c
			p.mu.Unlock()
			p.saveCred(acc, c)
			return nil
		}
	}
}

func parseWBCred(d map[string]any) *wbCred {
	acc := firstString(d, "accessToken", "access_token")
	if acc == "" {
		return nil
	}
	c := &wbCred{
		access:  acc,
		refresh: firstString(d, "refreshToken", "refresh_token"),
		uid:     firstString(d, "uid", "userId", "user_id"),
		expire:  time.Now().Add(24 * time.Hour),
	}
	if v, ok := d["expiresIn"].(float64); ok && v > 0 {
		c.expire = time.Now().Add(time.Duration(v) * time.Second)
	} else if v, ok := d["expire_at"].(float64); ok && v > 0 {
		c.expire = time.Unix(int64(v), 0)
	}
	if s := firstString(d, "uid", "userId"); s == "" {
		if v, ok := d["uid"].(float64); ok {
			c.uid = fmt.Sprintf("%.0f", v)
		}
	}
	return c
}

// refresh trades the long-lived refresh token for a new session pair,
// exactly what the desktop's scheduleTokenRefresh does before expiry.
func (p *Workbuddy) refresh(ctx context.Context, acc *Account, old *wbCred) (*wbCred, error) {
	if old == nil || old.refresh == "" {
		return nil, fmt.Errorf("%w: no refresh token, run `freetokens login -provider %s`", ErrAuth, p.cfg.ID)
	}
	hdr := map[string]string{"X-Refresh-Token": old.refresh, "X-Auth-Refresh-Source": "gateway"}
	if old.access != "" {
		hdr["Authorization"] = "Bearer " + old.access
	}
	data, _, err := p.request(ctx, http.MethodPost, "/v2/plugin/auth/token/refresh", map[string]any{}, hdr)
	if err != nil {
		if provider401(err) {
			return nil, fmt.Errorf("%w: refresh token rejected; run `freetokens login -provider %s` again", ErrAuth, p.cfg.ID)
		}
		return nil, err
	}
	c := parseWBCred(data)
	if c == nil || c.access == "" {
		return nil, fmt.Errorf("workbuddy: refresh returned no token: %v", data)
	}
	if c.uid == "" {
		c.uid = old.uid
	}
	p.mu.Lock()
	p.creds[acc] = c
	p.mu.Unlock()
	p.saveCred(acc, c)
	return c, nil
}

func provider401(err error) bool { return errors.Is(err, ErrAuth) }

func (p *Workbuddy) cred(ctx context.Context, acc *Account) (*wbCred, error) {
	p.mu.Lock()
	c := p.creds[acc]
	p.mu.Unlock()
	if c == nil {
		if c = p.loadCred(acc); c != nil {
			p.mu.Lock()
			p.creds[acc] = c
			p.mu.Unlock()
		}
	}
	if c == nil {
		return nil, fmt.Errorf("%w: not logged in; run `freetokens login -provider %s`", ErrAuth, p.cfg.ID)
	}
	if time.Now().After(c.expire.Add(-wbRefreshMargin)) {
		nc, err := p.refresh(ctx, acc, c)
		if err != nil {
			return nil, err
		}
		return nc, nil
	}
	return c, nil
}

func (p *Workbuddy) mapModel(m string) string {
	if real, ok := p.cfg.ModelMap[m]; ok {
		return real
	}
	return m
}

func (p *Workbuddy) Models(ctx context.Context, acc *Account) ([]string, error) {
	items, err := p.modelItems(ctx, acc)
	if err != nil {
		return nil, err
	}
	exposed := map[string]string{}
	for alias, real := range p.cfg.ModelMap {
		exposed[real] = alias
	}
	var out []string
	for _, m := range items {
		id := firstString(m, "id")
		if id == "" {
			continue
		}
		if a, ok := exposed[id]; ok {
			id = a
		}
		out = append(out, id)
	}
	return out, nil
}

// ModelsDetailed exposes upstream labels and the credits multiplier:
// "x0.00" marks a free model (e.g. limited-time free flagship + hunyuan).
func (p *Workbuddy) ModelsDetailed(ctx context.Context, acc *Account) ([]ModelDesc, error) {
	items, err := p.modelItems(ctx, acc)
	if err != nil {
		return nil, err
	}
	exposed := map[string]string{}
	for alias, real := range p.cfg.ModelMap {
		exposed[real] = alias
	}
	var out []ModelDesc
	for _, m := range items {
		id := firstString(m, "id")
		if id == "" {
			continue
		}
		name := id
		if a, ok := exposed[id]; ok {
			name = a
		}
		free := strings.HasPrefix(firstString(m, "credits"), "x0.00")
		out = append(out, ModelDesc{Name: name, DisplayName: firstString(m, "name"), Free: free})
	}
	return out, nil
}

func (p *Workbuddy) modelItems(ctx context.Context, acc *Account) ([]map[string]any, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return nil, err
	}
	hdr := map[string]string{}
	p.applyAuth(hdr, c)
	var data map[string]any
	for _, path := range []string{"/v2/plugin/enterprises/personal/models", "/v2/enterprises/personal/models"} {
		data, _, err = p.request(ctx, http.MethodGet, path, nil, hdr)
		if err == nil || !strings.Contains(err.Error(), "404") {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	var list []map[string]any
	if arr, ok := data["models"].([]any); ok {
		for _, it := range arr {
			if m, ok := it.(map[string]any); ok {
				list = append(list, m)
			}
		}
	}
	return list, nil
}

// ChatStream posts to the OpenAI-shaped /v2/chat/completions and re-signs
// once via refresh token if the session lapsed mid-flight.
func (p *Workbuddy) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func(data []byte) error) error {
	relogged := false
	for attempts := 0; attempts < 2; attempts++ {
		c, err := p.cred(ctx, acc)
		if err != nil {
			return err
		}
		payload := req.RawBody
		forcedStream := !req.Stream
		if p.mapModel(req.Model) != req.Model || forcedStream {
			var v map[string]any
			if json.Unmarshal(payload, &v) == nil {
				if p.mapModel(req.Model) != req.Model {
					v["model"] = p.mapModel(req.Model)
				}
				if forcedStream {
					v["stream"] = true
				}
				if b, err := json.Marshal(v); err == nil {
					payload = b
				}
			}
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint()+"/v2/chat/completions", bytes.NewReader(payload))
		if err != nil {
			return err
		}
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream")
		hdr := map[string]string{}
		p.applyAuth(hdr, c)
		for k, v := range hdr {
			httpReq.Header.Set(k, v)
		}
		resp, err := p.http.Do(httpReq)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			err := ClassifyHTTPError(resp, body)
			if IsAuth(err) && !relogged {
				relogged = true
				p.mu.Lock()
				old := p.creds[acc]
				p.mu.Unlock()
				if _, rerr := p.refresh(ctx, acc, old); rerr != nil {
					return err
				}
				log.Printf("workbuddy %s: session lapsed, refreshed", acc.Name)
				continue
			}
			return err
		}
		defer resp.Body.Close()
		return p.consumeStream(resp.Body, req, emit)
	}
	return fmt.Errorf("workbuddy: exhausted chat attempts")
}

func (p *Workbuddy) consumeStream(r io.Reader, req *types.ChatRequest, emit func([]byte) error) error {
	// upstream is stream-only; non-stream clients get a buffered JSON reply
	if !req.Stream {
		return bufferStream(r, req, emit)
	}
	done := false
	err := ParseSSE(r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if data == "" {
			return nil
		}
		if data == "[DONE]" {
			done = true
			return nil
		}
		return emit([]byte(data))
	})
	if err != nil {
		return err
	}
	if !done {
		return emit([]byte("[DONE]"))
	}
	return nil
}

func (p *Workbuddy) CheckIn(ctx context.Context, acc *Account) (string, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return "", err
	}
	hdr := map[string]string{}
	p.applyAuth(hdr, c)
	data, _, err := p.request(ctx, http.MethodPost, "/v2/billing/meter/daily-checkin", map[string]any{}, hdr)
	if err != nil {
		// code 10001: already claimed today - a success outcome, not a failure
		if strings.Contains(err.Error(), "10001") || strings.Contains(err.Error(), "已签到") {
			return "already checked in today", nil
		}
		return "", err
	}
	var parts []string
	for _, k := range []string{"credit", "streak_days", "is_streak_day"} {
		if v, ok := data[k]; ok {
			parts = append(parts, fmt.Sprintf("%s=%v", k, v))
		}
	}
	if len(parts) == 0 {
		parts = append(parts, snippet(mustJSON(data)))
	}
	return strings.Join(parts, " "), nil
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

// Usage sums cycle capacity across credit packages, mirroring the official
// client's billing() via /v2/billing/meter/get-user-resource-summary.
func (p *Workbuddy) Usage(ctx context.Context, acc *Account) (*UsageInfo, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return nil, err
	}
	hdr := map[string]string{}
	p.applyAuth(hdr, c)
	// desktop client: billingPrefix=/v2 but resourcePrefix is empty, so the
	// summary route lives without /v2; keep the prefixed variant as fallback
	var data map[string]any
	for _, path := range []string{"/billing/meter/get-user-resource-summary", "/v2/billing/meter/get-user-resource-summary"} {
		data, _, err = p.request(ctx, http.MethodPost, path, map[string]any{}, hdr)
		if err == nil || !strings.Contains(err.Error(), "404") {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	arr, _ := data["Packages"].([]any)
	if len(arr) == 0 {
		return nil, fmt.Errorf("workbuddy: resource summary has no packages: %s", snippet(mustJSON(data)))
	}
	var total, left float64
	for _, it := range arr {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		total += wbCount(m["CycleTotalCapacity"])
		left += wbCount(m["CycleRemainCapacity"])
	}
	used := total - left
	if used < 0 {
		used = 0
	}
	info := &UsageInfo{Used: used, Quota: total, Unit: "credits"}
	if name := firstString(data, "SubscriptionPackageName"); name != "" {
		info.ResetText = name
	}
	return info, nil
}

// wbCount mirrors the official toCount: capacities may arrive as JSON
// numbers or strings; only finite positive values count.
func wbCount(v any) float64 {
	switch n := v.(type) {
	case float64:
		if n > 0 {
			return n
		}
	case string:
		if f, err := strconv.ParseFloat(n, 64); err == nil && f > 0 {
			return f
		}
	}
	return 0
}
