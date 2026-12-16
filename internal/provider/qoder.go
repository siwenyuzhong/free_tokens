package provider

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"freetokens/internal/types"
)

// Qoder serves its models behind a private protocol: a COSY signed envelope,
// an obfuscated body codec and an agent_chat_generation SSE whose frames wrap
// OpenAI-style chunks in an envelope. This adapter is a Go port of that
// protocol, signed in from a Personal Access Token (qoder.com or qoder.cn ->
// account/integrations).
type QoderConfig struct {
	ID       string            `json:"id"`
	Site     string            `json:"site"` // qoder | qoder-cn
	OpenAPI  string            `json:"openapi"`
	API      string            `json:"api"`
	ModelMap map[string]string `json:"model_map"` // exposed alias -> qoder model key
}

const (
	qoderChatPath   = "/algo/api/v2/service/pro/sse/agent_chat_generation?FetchKeys=llm_model_result&AgentId=agent_common&Encode=1"
	qoderModelsPath = "/algo/api/v2/model/list?Encode=1"
	qoderCosyVer    = "1.1.69"
	qoderSysPrompt  = "You are a Qoder agent. Use the instructions below and the tools available to you to assist the user."
)

var qoderSites = map[string]struct{ openapi, api string }{
	"qoder":    {openapi: "https://openapi.qoder.sh", api: "https://api3.qoder.sh"},
	"qoder-cn": {openapi: "https://openapi.qoder.com.cn", api: "https://gateway.qoder.com.cn"},
}

const qoderRSAPEM = `-----BEGIN PUBLIC KEY-----
MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDA8iMH5c02LilrsERw9t6Pv5Nc
4k6Pz1EaDicBMpdpxKduSZu5OANqUq8er4GM95omAGIOPOh+Nx0spthYA2BqGz+l
6HRkPJ7S236FZz73In/KVuLnwI8JJ2CbuJap8kvheCCZpmAWpb/cPx/3Vr/J6I17
XcW+ML9FoCI6AOvOzwIDAQAB
-----END PUBLIC KEY-----`

// qoderAlphabet is the client's shuffled base64 alphabet ("$" pads).
const qoderAlphabet = "_doRTgHZBKcGVjlvpC,@aFSx#DPuNJme&i*MzLOEn)sUrthbf%Y^w.(kIQyXqWA!"

var qoderRSAKey = func() *rsa.PublicKey {
	blk, _ := pem.Decode([]byte(qoderRSAPEM))
	pub, err := x509.ParsePKIXPublicKey(blk.Bytes)
	if err != nil {
		panic("qoder rsa key: " + err.Error())
	}
	return pub.(*rsa.PublicKey)
}()

// ---- body codec ----

func qoderSwapThirds(s string) string {
	t := len(s) / 3
	if t == 0 {
		return s
	}
	return s[len(s)-t:] + s[t:len(s)-t] + s[:t]
}

func qoderEncodeBody(text string) string {
	var sb strings.Builder
	acc, nb := 0, 0
	for _, b := range []byte(text) {
		acc = (acc<<8 | int(b)) & 0xffffff
		nb += 8
		for nb >= 6 {
			nb -= 6
			sb.WriteByte(qoderAlphabet[(acc>>nb)&63])
		}
	}
	if nb > 0 {
		sb.WriteByte(qoderAlphabet[(acc<<(6-nb))&63])
	}
	s := sb.String()
	for len(s)%4 != 0 {
		s += "$"
	}
	return qoderSwapThirds(s)
}

func qoderDecodeBody(wire string) string {
	s := qoderSwapThirds(wire)
	var out []byte
	for g := 0; g+4 <= len(s); g += 4 {
		vals := []int{}
		for _, c := range s[g : g+4] {
			if c == '$' {
				continue
			}
			i := strings.IndexByte(qoderAlphabet, byte(c))
			if i < 0 {
				continue
			}
			vals = append(vals, i)
		}
		x := 0
		for _, v := range vals {
			x = x*64 + v
		}
		n := 6 * len(vals) / 8
		for k := 0; k < n; k++ {
			out = append(out, byte(x>>uint(6*len(vals)-8*(k+1))&255))
		}
	}
	return string(out)
}

// ---- credentials ----

type qoderCred struct {
	access    string // job token
	refresh   string
	expires   time.Time
	uid       string
	email     string
	name      string
	machineID string
}

type Qoder struct {
	cfg       QoderConfig
	http      *http.Client
	openapi   string
	api       string
	credStore CredStore

	mu       sync.Mutex
	creds    map[*Account]*qoderCred
	cached   []qoderModel
	cachedAt time.Time
}

// CredStore persists sign-in results across processes so every CLI run
// or server restart does not mint a fresh Qoder session (the backend
// caps concurrent sessions and refuses the newest one with code 105).
type CredStore interface {
	GetCred(key string) (string, bool)
	SetCred(key, value string)
}

func (p *Qoder) SetCredStore(cs CredStore) { p.credStore = cs }

func (p *Qoder) credKey(acc *Account) string {
	h := md5.Sum([]byte(p.cfg.ID + "\x00" + acc.Name + "\x00" + p.pat(acc)))
	return "qoder:" + p.cfg.ID + ":" + acc.Name + ":" + hex.EncodeToString(h[:6])
}

type qoderCredSnap struct {
	Access    string
	Refresh   string
	Expires   time.Time
	UID       string
	Email     string
	Name      string
	MachineID string
}

func (p *Qoder) saveCred(acc *Account, c *qoderCred) {
	if p.credStore == nil {
		return
	}
	b, err := json.Marshal(qoderCredSnap{c.access, c.refresh, c.expires, c.uid, c.email, c.name, c.machineID})
	if err == nil {
		p.credStore.SetCred(p.credKey(acc), string(b))
	}
}

func (p *Qoder) loadCred(acc *Account) *qoderCred {
	if p.credStore == nil {
		return nil
	}
	s, ok := p.credStore.GetCred(p.credKey(acc))
	if !ok {
		return nil
	}
	var snap qoderCredSnap
	if json.Unmarshal([]byte(s), &snap) != nil || snap.Access == "" {
		return nil
	}
	return &qoderCred{access: snap.Access, refresh: snap.Refresh, expires: snap.Expires,
		uid: snap.UID, email: snap.Email, name: snap.Name, machineID: snap.MachineID}
}

// stableMachineID keeps one device identity per (provider, account, PAT):
// Qoder keys sessions by machine, and random ids multiply sessions per process start.
func (p *Qoder) stableMachineID(acc *Account) string {
	h := md5.Sum([]byte(p.cfg.ID + "\x00" + acc.Name + "\x00" + p.pat(acc)))
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

func NewQoder(cfg QoderConfig) *Qoder {
	site, ok := qoderSites[cfg.Site]
	if !ok {
		site = qoderSites["qoder"]
	}
	p := &Qoder{
		cfg:     cfg,
		http:    &http.Client{Timeout: 0},
		openapi: cfg.OpenAPI,
		api:     cfg.API,
		creds:   map[*Account]*qoderCred{},
	}
	if p.openapi == "" {
		p.openapi = site.openapi
	}
	if p.api == "" {
		p.api = site.api
	}
	return p
}

func (p *Qoder) ID() string   { return p.cfg.ID }
func (p *Qoder) Kind() string { return "qoder" }

func uuidDashed() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// ---- sign-in / refresh ----

func (p *Qoder) pat(acc *Account) string {
	if acc.Token != "" {
		return acc.Token
	}
	return acc.APIKey
}

func (p *Qoder) openapiCall(ctx context.Context, path, method, token string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, p.openapi+path, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, nil
}

func qoderExpiry(j map[string]any) time.Time {
	if v, ok := j["expire_time"]; ok {
		if t := parseQoderTime(v); !t.IsZero() {
			return t
		}
	}
	if v, ok := j["expires_at"]; ok {
		if t := parseQoderTime(v); !t.IsZero() {
			return t
		}
	}
	if v, ok := j["expires_in"]; ok {
		if f, ok2 := v.(float64); ok2 && f > 0 {
			return time.Now().Add(time.Duration(f) * time.Millisecond)
		}
	}
	return time.Now().Add(24 * time.Hour)
}

func parseQoderTime(v any) time.Time {
	switch t := v.(type) {
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil && n > 0 {
			return epochTo(n)
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if parsed, err := time.Parse(layout, t); err == nil {
				return parsed
			}
		}
	case float64:
		if t > 0 {
			return epochTo(int64(t))
		}
	}
	return time.Time{}
}

func epochTo(n int64) time.Time {
	if n > 1e12 {
		return time.UnixMilli(n)
	}
	return time.Unix(n, 0)
}

func (p *Qoder) signIn(ctx context.Context, acc *Account) (*qoderCred, error) {
	status, body, err := p.openapiCall(ctx, "/api/v1/jobToken/exchange", http.MethodPost, "",
		map[string]string{"personal_token": p.pat(acc)})
	if err != nil {
		return nil, err
	}
	if status != 200 {
		if status == 400 || status == 401 || status == 403 {
			return nil, fmt.Errorf("%w: qoder refused the PAT (%d): %s", ErrAuth, status, snippet(body))
		}
		return nil, fmt.Errorf("qoder PAT exchange: status %d: %s", status, snippet(body))
	}
	var j map[string]any
	_ = json.Unmarshal(body, &j)
	job := firstString(j, "token", "device_token", "access_token")
	if job == "" {
		return nil, fmt.Errorf("qoder PAT exchange: empty token")
	}
	cred := &qoderCred{access: job, refresh: firstString(j, "refresh_token", "refreshToken"),
		expires: qoderExpiry(j), machineID: p.stableMachineID(acc)}
	uid, email, name := "", "", ""
	if uiStatus, uiBody, err := p.openapiCall(ctx, "/api/v1/userinfo", http.MethodGet, job, nil); err == nil && uiStatus < 300 {
		var ui map[string]any
		_ = json.Unmarshal(uiBody, &ui)
		uid = firstString(ui, "id", "user_id", "uid")
		email, name = firstString(ui, "email"), firstString(ui, "name")
	}
	if uid == "" {
		return nil, fmt.Errorf("qoder PAT sign-in: could not determine user id")
	}
	cred.uid, cred.email, cred.name = uid, email, name

	p.mu.Lock()
	p.creds[acc] = cred
	p.mu.Unlock()
	p.saveCred(acc, cred)
	return cred, nil
}

func firstString(j map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := j[k]; ok {
			if s, ok2 := v.(string); ok2 && s != "" {
				return s
			}
		}
	}
	return ""
}

func (p *Qoder) cred(ctx context.Context, acc *Account) (*qoderCred, error) {
	p.mu.Lock()
	c := p.creds[acc]
	p.mu.Unlock()
	if c == nil {
		if c = p.loadCred(acc); c != nil {
			p.mu.Lock()
			p.creds[acc] = c
			p.mu.Unlock()
		} else {
			return p.signIn(ctx, acc)
		}
	}
	if time.Until(c.expires) > 10*time.Minute {
		return c, nil
	}
	// renew: spend the refresh once; fall back to re-exchanging the PAT
	if c.refresh != "" {
		status, body, err := p.openapiCall(ctx, "/api/v1/jobToken/refresh", http.MethodPost, "",
			map[string]string{"refresh_token": c.refresh})
		if err != nil {
			return nil, err
		}
		switch status {
		case 200:
			var j map[string]any
			_ = json.Unmarshal(body, &j)
			nc := &qoderCred{access: firstString(j, "token"), expires: qoderExpiry(j),
				uid: c.uid, email: c.email, name: c.name, machineID: c.machineID}
			if r, ok := j["refresh_token"].(string); ok {
				nc.refresh = r
			}
			if nc.access == "" || nc.refresh == "" {
				return nil, fmt.Errorf("qoder job token refresh: incomplete pair")
			}
			p.mu.Lock()
			p.creds[acc] = nc
			p.mu.Unlock()
			p.saveCred(acc, nc)
			return nc, nil
		case 401, 403:
			return p.signIn(ctx, acc) // PAT stays valid: re-exchange instead of lapsing
		default:
			return nil, fmt.Errorf("qoder job token refresh: status %d", status)
		}
	}
	return p.signIn(ctx, acc)
}

// ---- COSY envelope ----

func qoderUserBlob(c *qoderCred) (info, wrappedKey string) {
	raw, _ := json.Marshal(map[string]any{
		"uid": c.uid, "aid": "", "name": c.name, "email": c.email, "security_oauth_token": c.access,
	})
	key := []byte(strings.ReplaceAll(uuidDashed(), "-", "")[:16])
	block, _ := aes.NewCipher(key)
	padded := pkcs7Pad(raw, aes.BlockSize)
	enc := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, key).CryptBlocks(enc, padded)
	info = base64.StdEncoding.EncodeToString(enc)
	wrapped, err := rsa.EncryptPKCS1v15(rand.Reader, qoderRSAKey, key)
	if err != nil {
		panic("qoder wrap: " + err.Error())
	}
	return info, base64.StdEncoding.EncodeToString(wrapped)
}

func pkcs7Pad(data []byte, size int) []byte {
	pad := size - len(data)%size
	out := make([]byte, 0, len(data)+pad)
	out = append(out, data...)
	for i := 0; i < pad; i++ {
		out = append(out, byte(pad))
	}
	return out
}

// cosySign builds the Authorization + Cosy-* headers for a call to fullURL
// whose wire body is wireBody (empty string when there is none).
func (p *Qoder) cosySign(fullURL string, c *qoderCred, wireBody string, chat bool, modelKey, modelSource string) http.Header {
	info, wrappedKey := qoderUserBlob(c)
	ts := time.Now().Unix()
	payloadJSON, _ := json.Marshal(map[string]any{
		"version": "v1", "requestId": uuidDashed(), "info": info,
		"cosyVersion": qoderCosyVer, "ideVersion": "",
	})
	payload := base64.StdEncoding.EncodeToString(payloadJSON)
	u, _ := url.Parse(fullURL)
	path := strings.TrimPrefix(u.Path, "/algo")
	sig := fmt.Sprintf("%x", md5.Sum([]byte(payload+"\n"+wrappedKey+"\n"+strconv.FormatInt(ts, 10)+"\n"+wireBody+"\n"+path)))

	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Accept-Encoding", "identity")
	h.Set("Content-Type", "application/json")
	h.Set("Authorization", "Bearer COSY."+payload+"."+sig)
	h.Set("Cosy-Business-Product", "app")
	h.Set("Cosy-Business-Type", "agent")
	h.Set("Cosy-ClientType", "10")
	h.Set("Cosy-Data-Policy", "disagree")
	h.Set("Cosy-Date", strconv.FormatInt(ts, 10))
	h.Set("Cosy-Key", wrappedKey)
	h.Set("Cosy-MachineId", c.machineID)
	h.Set("Cosy-MachineToken", c.machineID)
	h.Set("Cosy-MachineType", "5")
	h.Set("Cosy-Scene", "app")
	h.Set("Cosy-User", c.uid)
	h.Set("Cosy-Version", qoderCosyVer)
	h.Set("Login-Version", "v2")
	if !chat {
		h.Set("Cosy-ClientIp", c.machineID)
	} else {
		h.Del("Cosy-ClientIp")
		h.Del("Cosy-MachineToken")
		h.Del("Cosy-MachineType")
		h.Set("Accept", "text/event-stream")
		h.Set("Cache-Control", "no-cache")
		h.Set("X-Model-Key", modelKey)
		h.Set("X-Model-Source", modelSource)
	}
	return h
}

// ---- model listing ----

type qoderModel struct {
	key, source, name string
	config            map[string]any
	isVL              bool
	thinks            bool
	efforts           []string
	defaultEffort     string
	defaultWindow     int
	windows           []int
	context           int
	free              bool
	raw               map[string]any
}

func (p *Qoder) listing(ctx context.Context, c *qoderCred) ([]qoderModel, error) {
	p.mu.Lock()
	cached := p.cached
	fresh := p.cachedAt.After(time.Now().Add(-10 * time.Minute))
	p.mu.Unlock()
	if fresh && len(cached) > 0 {
		return cached, nil
	}
	full := p.api + qoderModelsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, err
	}
	for k, vs := range p.cosySign(full, c, "", false, "", "") {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, ClassifyHTTPError(resp, body)
	}
	var listing map[string]json.RawMessage
	if err := json.Unmarshal(body, &listing); err != nil {
		return nil, fmt.Errorf("qoder model list: %w", err)
	}
	var out []qoderModel
	seen := map[string]bool{}
	for _, scene := range []string{"app", "chat"} {
		var entries []map[string]any
		if json.Unmarshal(listing[scene], &entries) != nil {
			continue
		}
		for _, raw := range entries {
			key, _ := raw["key"].(string)
			key = strings.TrimSpace(key)
			if key == "" || key == "auto" || key == "default" || seen[key] {
				continue
			}
			en, _ := raw["enable"].(bool)
			if !en {
				continue
			}
			m := qoderModel{key: key, config: raw, raw: raw}
			m.source, _ = raw["source"].(string)
			m.name, _ = raw["display_name"].(string)
			if m.name == "" {
				m.name = key
			}
			m.isVL, _ = raw["is_vl"].(bool)
			m.thinks, _ = raw["is_reasoning"].(bool)
			if tc, ok := raw["thinking_config"].(map[string]any); ok {
				if en2, has := tc["enabled"]; has {
					m.thinks = en2 != nil
					if em, ok2 := en2.(map[string]any); ok2 {
						if efforts, ok3 := em["efforts"].(map[string]any); ok3 {
							for name, e := range efforts {
								m.efforts = append(m.efforts, name)
								if em2, ok4 := e.(map[string]any); ok4 {
									if d, _ := em2["is_default"].(bool); d {
										m.defaultEffort = name
									}
								}
							}
							sortQoderEfforts(m.efforts)
						}
					}
				}
			}
			if w, ok := raw["max_input_tokens"].(float64); ok {
				m.defaultWindow = int(w)
			}
			if cc, ok := raw["context_config"].(map[string]any); ok {
				if ws, ok2 := cc["windows"].([]any); ok2 {
					for _, w := range ws {
						if f, ok3 := w.(float64); ok3 {
							m.windows = append(m.windows, int(f))
						}
					}
				}
			}
			m.context = m.defaultWindow
			if len(m.windows) > 0 {
				m.context = m.windows[len(m.windows)-1]
			}
			out = append(out, m)
			seen[key] = true
		}
	}
	p.mu.Lock()
	p.cached, p.cachedAt = out, time.Now()
	p.mu.Unlock()
	return out, nil
}

var qoderEffortRank = []string{"minimal", "low", "medium", "high", "xhigh", "max"}

func sortQoderEfforts(xs []string) {
	rank := func(s string) int {
		for i, r := range qoderEffortRank {
			if r == s {
				return i
			}
		}
		return len(qoderEffortRank)
	}
	sort.Slice(xs, func(i, j int) bool {
		ri, rj := rank(xs[i]), rank(xs[j])
		if ri != rj {
			return ri < rj
		}
		return xs[i] < xs[j]
	})
}

func (p *Qoder) Models(ctx context.Context, acc *Account) ([]string, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return nil, err
	}
	list, err := p.listing(ctx, c)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, m := range list {
		out = append(out, m.key)
	}
	return out, nil
}

// ModelsDetailed reports each exposed name with Qoder's display label.
// When model_map pins aliases, the alias is the exposed name.
func (p *Qoder) ModelsDetailed(ctx context.Context, acc *Account) ([]ModelDesc, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return nil, err
	}
	list, err := p.listing(ctx, c)
	if err != nil {
		return nil, err
	}
	exposed := map[string]string{} // real key -> alias when model_map set
	for alias, real := range p.cfg.ModelMap {
		exposed[real] = alias
	}
	var out []ModelDesc
	for _, m := range list {
		name := m.key
		if a, ok := exposed[m.key]; ok {
			name = a
		}
		out = append(out, ModelDesc{Name: name, DisplayName: m.name})
	}
	return out, nil
}

// ---- check-in (daily credits campaign) ----

func (p *Qoder) CheckIn(ctx context.Context, acc *Account) (string, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return "", err
	}
	status, body, err := p.campaignCall(ctx, http.MethodGet, "/sash/api/v1/me/campaigns", c, nil)
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", ClassifyHTTPError(statusOf(status), body)
	}
	var j struct {
		Campaigns []struct {
			CampaignID  string `json:"campaignId"`
			ActionType  string `json:"actionType"`
			ClaimStatus string `json:"claimStatus"`
			StartAt     int64  `json:"startAt"`
			EndAt       int64  `json:"endAt"`
		} `json:"campaigns"`
	}
	_ = json.Unmarshal(body, &j)
	var claimable, done string
	var doneStart, doneEnd int64
	var states []string
	for _, x := range j.Campaigns {
		if x.ActionType != "CLAIM_BENEFIT" {
			continue
		}
		states = append(states, x.CampaignID+"="+x.ClaimStatus)
		switch x.ClaimStatus {
		case "CLAIMABLE":
			if claimable == "" {
				claimable = x.CampaignID
			}
		case "CLAIMED":
			if done == "" || x.StartAt > doneStart {
				done, doneStart, doneEnd = x.CampaignID, x.StartAt, x.EndAt
			}
		}
	}
	if claimable == "" {
		detail := strings.Join(states, ", ")
		if detail == "" {
			detail = snippet(body)
		}
		if done != "" {
			// the daily cycle runs 10:00 -> 09:59 next day (UTC+8): a CLAIMED
			// cycle that started before today's midnight is yesterday's claim,
			// so stay retryable until today's window opens instead of reporting
			// "already claimed today" (which would dedupe the whole day away)
			cst := time.FixedZone("UTC+8", 8*3600)
			now := time.Now().In(cst)
			midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, cst)
			if doneStart < midnight.Unix() {
				next := time.Unix(doneEnd+60, 0).In(cst).Format("01-02 15:04")
				return "", fmt.Errorf("qoder check-in: 上一轮已领取，今日份额 %s（UTC+8）开放，届时自动重试", next)
			}
			return "already claimed today (" + detail + ")", nil
		}
		return "", fmt.Errorf("qoder check-in: 上游暂未开放今日领取项（%s），30 分钟自动重试", detail)
	}
	status, body, err = p.campaignCall(ctx, http.MethodPost, "/sash/api/v1/me/campaigns/"+claimable+"/claim", c, strings.NewReader("{}"))
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", fmt.Errorf("qoder claim: status %d: %s", status, snippet(body))
	}
	return "claimed " + snippet(body), nil
}

func (p *Qoder) campaignCall(ctx context.Context, method, path string, c *qoderCred, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.openapi+path, body)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.access)
	req.Header.Set("Cosy-ClientType", "10")
	req.Header.Set("User-Agent", "Qoder")
	// upstream hides the daily claim campaign from clients lacking version/OS headers
	req.Header.Set("Cosy-Version", "1.1.79-hotfix.19")
	req.Header.Set("Cosy-MachineOS", qoderMachineOS())
	resp, err := p.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, out, nil
}

func qoderMachineOS() string {
	arch := runtime.GOARCH
	switch arch {
	case "arm64":
		arch = "aarch64"
	case "amd64":
		arch = "x86_64"
	}
	return arch + "_" + runtime.GOOS
}

// Usage reports remaining credits from the account usage endpoint
// (/sash/api/v2/me/usage): plan quota plus claimed add-on (daily campaign) quota.
func (p *Qoder) Usage(ctx context.Context, acc *Account) (*UsageInfo, error) {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return nil, err
	}
	status, body, err := p.campaignCall(ctx, http.MethodGet, "/sash/api/v2/me/usage", c, nil)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, ClassifyHTTPError(statusOf(status), body)
	}
	var j struct {
		QoderUsage struct {
			UsageType            string  `json:"usageType"`
			TotalUsagePercentage float64 `json:"totalUsagePercentage"`
			IsQuotaExceeded      bool    `json:"isQuotaExceeded"`
			UserQuota            struct {
				Total     float64 `json:"total"`
				Used      float64 `json:"used"`
				Remaining float64 `json:"remaining"`
				Unit      string  `json:"unit"`
			} `json:"userQuota"`
			AddOnQuota struct {
				Total     float64 `json:"total"`
				Used      float64 `json:"used"`
				Remaining float64 `json:"remaining"`
				Unit      string  `json:"unit"`
			} `json:"addOnQuota"`
		} `json:"qoderUsage"`
	}
	if err := json.Unmarshal(body, &j); err != nil {
		return nil, fmt.Errorf("qoder usage: unparseable: %s", snippet(body))
	}
	u := j.QoderUsage
	unit := u.UserQuota.Unit
	if unit == "" {
		unit = u.AddOnQuota.Unit
	}
	if unit == "" {
		unit = "credits"
	}
	info := &UsageInfo{
		Used:  u.UserQuota.Used + u.AddOnQuota.Used,
		Quota: u.UserQuota.Total + u.AddOnQuota.Total,
		Unit:  unit,
	}
	if u.IsQuotaExceeded {
		info.ResetText = "额度已用尽"
	}
	return info, nil
}

// statusOf adapts an int status to the http.Response shape ClassifyHTTPError wants.
func statusOf(code int) *http.Response { return &http.Response{StatusCode: code} }

// ---- chat ----

// error classes from Qoder's codes (ported from the plugin's failure()).
var qoderQuotaCodes = map[string]bool{"110": true, "112": true, "113": true, "114": true, "115": true,
	"116": true, "117": true, "118": true, "119": true, "122": true}

type qoderFailure struct {
	Status  int
	Message string
	Quota   bool
	Lapsed  bool
	Queued  bool
	Retry   int
}

func qoderParseFailure(status int, text string) *qoderFailure {
	msg := strings.TrimSpace(text)
	code := ""
	var queue map[string]any
	if j := json.Unmarshal([]byte(msg), new(any)); j == nil {
		var v map[string]any
		_ = json.Unmarshal([]byte(msg), &v)
		if c, ok := v["code"]; ok {
			code = fmt.Sprint(c)
			if f, ok2 := c.(float64); ok2 {
				code = strconv.FormatInt(int64(f), 10)
			}
		}
		if m, ok := v["message"].(string); ok && m != "" {
			msg = m
		}
		if q, ok := v["queue"].(map[string]any); ok {
			queue = q
		}
	}
	if code == "10605" || queue != nil {
		wait := 30
		if queue != nil {
			if n, ok := queue["retryAfterSeconds"].(float64); ok && n > 0 {
				wait = int(n)
			}
		}
		return &qoderFailure{Status: 503, Message: "qoder is busy/queued: " + msg, Queued: true, Retry: wait}
	}
	if qoderQuotaCodes[code] {
		return &qoderFailure{Status: 429, Message: "usage limit reached: " + msg, Quota: true}
	}
	if status == 401 || status == 403 || code == "105" {
		return &qoderFailure{Status: 401, Message: "the sign-in lapsed: " + msg, Lapsed: true}
	}
	return &qoderFailure{Status: 502, Message: fmt.Sprintf("qoder error %d/%s: %s", status, code, msg)}
}

func (f *qoderFailure) asProviderErr() error { return &qoderFailureBox{f} }

// ErrQoderQueued marks a model-level queue (not the account's fault); the
// router parks the account briefly instead of marking it exhausted.
var ErrQoderQueued = errors.New("qoder model queued")

// qoderFailureBox carries Qoder's classified failure; Unwrap exposes the
// sentinel the router's failover keys on, while the box itself keeps the
// Lapsed flag for the adapter's own re-sign-in retry.
type qoderFailureBox struct{ err *qoderFailure }

func (b *qoderFailureBox) Error() string { return b.err.Message }

func (b *qoderFailureBox) Unwrap() error {
	switch {
	case b.err.Quota:
		return ErrQuota
	case b.err.Lapsed:
		return ErrAuth
	case b.err.Queued:
		return ErrQoderQueued
	default:
		return errors.New(b.err.Message)
	}
}

// ChatStream sends the request as Qoder's agent_chat_generation and
// re-emits the OpenAI-style chunks from inside Qoder's envelope frames.
func (p *Qoder) ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func([]byte) error) error {
	c, err := p.cred(ctx, acc)
	if err != nil {
		return err
	}
	m, err := p.pickModel(ctx, c, p.mapKey(req.Model))
	if err != nil {
		return err
	}

	body := p.buildBody(req, m, c)
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	wire := qoderEncodeBody(string(payload))

	relogged := false
	for {
		full := p.api + qoderChatPath
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, full, strings.NewReader(wire))
		if err != nil {
			return err
		}
		for k, vs := range p.cosySign(full, c, wire, true, m.key, m.source) {
			for _, v := range vs {
				httpReq.Header.Set(k, v)
			}
		}
		resp, err := p.http.Do(httpReq)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			f := qoderParseFailure(resp.StatusCode, string(b))
			if f.Lapsed && !relogged {
				relogged = true
				if c, err = p.signIn(ctx, acc); err != nil {
					return err
				}
				continue
			}
			return f.asProviderErr()
		}
		err = p.readStream(resp.Body, req, emit)
		resp.Body.Close()
		if box, ok := err.(*qoderFailureBox); ok && box.err.Lapsed && !relogged {
			relogged = true
			if _, err := p.signIn(ctx, acc); err != nil {
				return err
			}
			continue
		}
		return err
	}
}

func (p *Qoder) mapKey(alias string) string {
	if real, ok := p.cfg.ModelMap[alias]; ok {
		return real
	}
	return alias
}

func (p *Qoder) pickModel(ctx context.Context, c *qoderCred, key string) (*qoderModel, error) {
	list, err := p.listing(ctx, c)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].key == key {
			return &list[i], nil
		}
	}
	return nil, fmt.Errorf("qoder: unknown or disabled model %q (available: %s)", key, strings.Join(func() []string {
		var ks []string
		for _, m := range list {
			ks = append(ks, m.key)
		}
		return ks
	}(), ", "))
}

func (p *Qoder) buildBody(req *types.ChatRequest, m *qoderModel, c *qoderCred) map[string]any {
	var sysText strings.Builder
	sysText.WriteString(qoderSysPrompt)
	for _, msg := range req.Messages {
		if msg.Role == "system" || msg.Role == "developer" {
			if s, _ := rawText(msg.Content); s != "" {
				sysText.WriteString("\n\n")
				sysText.WriteString(s)
			}
		}
	}
	sysBlk := map[string]any{"type": "text", "text": sysText.String()}

	params := map[string]any{"max_tokens": 32000}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		params["max_tokens"] = *req.MaxTokens
	}
	if m.thinks {
		params["enable_thinking"] = true
		if req.ReasoningEffort != "" && containsStr(m.efforts, req.ReasoningEffort) {
			params["reasoning_effort"] = req.ReasoningEffort
		} else if m.defaultEffort != "" {
			params["reasoning_effort"] = m.defaultEffort
		}
	} else {
		params["enable_thinking"] = false
	}
	if w := m.defaultWindow; w > 0 {
		params["context_length"] = w
	}

	session := qoderSessionID(req)
	requestID := uuidDashed()
	now := time.Now().UnixMilli()

	mc := map[string]any{
		"key": m.key, "display_name": m.name, "model": "",
		"format": orStr(m.config["format"], "openai"),
		"is_vl":  m.isVL, "is_reasoning": m.thinks && params["enable_thinking"] == true,
		"api_key": "", "url": "", "source": orStr(m.source, "system"),
		"max_input_tokens": orInt(m.config["max_input_tokens"], 200000),
	}

	out := map[string]any{
		"request_id": requestID, "request_set_id": session, "chat_record_id": requestID,
		"session_id": session, "parameters": params,
		"business": map[string]any{"product": "app", "version": qoderCosyVer, "type": "agent",
			"id": session, "name": "", "begin_at": now, "stage": "start", "model_key": m.key},
		"agent_id": "agent_common", "task_id": "common", "session_type": "app",
		"model_config": mc,
		"system":       []any{sysBlk},
		"messages":     append([]any{map[string]any{"role": "system", "content": []any{sysBlk}}}, qoderMessages(req.Messages)...),
	}
	var tools []any
	for _, t := range req.Tools {
		if t.Type != "function" || t.Function.Name == "" {
			continue
		}
		schema := t.Function.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
			"name": t.Function.Name, "description": t.Function.Description, "parameters": schema,
		}})
	}
	if len(tools) > 0 {
		out["tools"] = tools
	}
	return out
}

func qoderSessionID(req *types.ChatRequest) string {
	var seed strings.Builder
	seed.WriteString("conv\x00")
	for _, m := range req.Messages {
		if m.Role == "system" || m.Role == "user" {
			seed.WriteString(m.Role)
			seed.WriteByte(0)
			seed.Write(m.Content)
			if m.Role == "user" {
				break
			}
		}
	}
	return fmt.Sprintf("%x", md5.Sum([]byte(seed.String())))[:32]
}

// qoderMessages converts OpenAI-style turns to Qoder's shape.
func qoderMessages(msgs []types.Message) []any {
	var out []any
	var pending []any // accumulated user blocks
	var openIDs []string
	flushPending := func() {
		if len(pending) > 0 {
			out = append(out, map[string]any{"role": "user", "content": pending})
			pending = nil
		}
	}
	for _, m := range msgs {
		switch m.Role {
		case "system", "developer":
			continue
		case "tool":
			{
				txt, _ := rawText(m.Content)
				id := m.ToolCallID
				if id == "" && len(openIDs) > 0 {
					id, openIDs = openIDs[0], openIDs[1:]
				} else if id != "" {
					openIDs = removeStr(openIDs, id)
				} else {
					pending = append(pending, map[string]any{"type": "text", "text": txt})
					continue
				}
				flushPending()
				out = append(out, map[string]any{"role": "tool", "tool_call_id": id, "content": txt})
				continue
			}
		case "assistant":
			flushPending()
			txt, _ := rawText(m.Content)
			as := map[string]any{"role": "assistant", "content": txt}
			var calls []any
			for _, tc := range m.ToolCalls {
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				calls = append(calls, map[string]any{"id": tc.ID, "type": "function",
					"function": map[string]any{"name": tc.Function.Name, "arguments": args}})
				openIDs = append(openIDs, tc.ID)
			}
			if len(calls) > 0 {
				as["tool_calls"] = calls
			}
			out = append(out, as)
			continue
		default: // user
			var blocks []any
			if s, ok := rawText(m.Content); ok && s != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": s})
			} else if parts, ok := rawPartsOf(m.Content); ok {
				for _, pt := range parts {
					if pt.Type == "text" && pt.Text != "" {
						blocks = append(blocks, map[string]any{"type": "text", "text": pt.Text})
					}
				}
			}
			if len(blocks) == 0 {
				continue
			}
			if len(pending) > 0 {
				pending = append(pending, blocks...)
			} else {
				pending = blocks
			}
		}
	}
	flushPending()
	// cache_control on the last block of the final user turn, as Qoder's client marks it
	for i := len(out) - 1; i >= 0; i-- {
		m := out[i].(map[string]any)
		if m["role"] != "user" {
			continue
		}
		blocks, _ := m["content"].([]any)
		if len(blocks) == 0 {
			break
		}
		last := blocks[len(blocks)-1].(map[string]any)
		last["cache_control"] = map[string]any{"type": "ephemeral"}
		m["contents"] = blocks
		break
	}
	return out
}

func rawPartsOf(content json.RawMessage) ([]contentPart, bool) {
	var parts []contentPart
	if json.Unmarshal(content, &parts) == nil && len(parts) > 0 {
		return parts, true
	}
	return nil, false
}

func removeStr(xs []string, v string) []string {
	out := xs[:0]
	for _, x := range xs {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

func containsStr(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func orStr(v any, def string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return def
}

func orInt(v any, def int) int {
	if f, ok := v.(float64); ok && f > 0 {
		return int(f)
	}
	return def
}

// readStream unwraps Qoder's envelope frames and forwards the OpenAI-style
// chunks; for non-stream clients everything is buffered into one response.
func (p *Qoder) readStream(r io.Reader, req *types.ChatRequest, emit func([]byte) error) error {
	var (
		id      = "chatcmpl-" + strings.ReplaceAll(uuidDashed(), "-", "")
		created = time.Now().Unix()
		content strings.Builder
		calls   []types.ToolCall
		finish  string
		usage   *types.Usage
		fwdErr  error
	)
	handle := func(data string) {
		if fwdErr != nil {
			return
		}
		var env map[string]any
		if json.Unmarshal([]byte(data), &env) != nil {
			return
		}
		if v, ok := env["statusCodeValue"]; ok {
			if code, ok2 := v.(float64); ok2 && code != 200 {
				inner, _ := env["body"].(string)
				fwdErr = qoderParseFailure(int(code), inner).asProviderErr()
				return
			}
		}
		inner, _ := env["body"].(string)
		trimmed := strings.TrimSpace(inner)
		if trimmed == "" {
			return
		}
		if trimmed == "[DONE]" {
			fwdErr = errQoderDone
			return
		}
		if !req.Stream {
			var chunk types.Chunk
			if json.Unmarshal([]byte(trimmed), &chunk) != nil {
				return
			}
			if chunk.Usage != nil {
				u := *chunk.Usage
				usage = &u
			}
			if len(chunk.Choices) == 0 {
				return
			}
			ch := chunk.Choices[0]
			content.WriteString(ch.Delta.Content)
			for _, tc := range ch.Delta.ToolCalls {
				idx := 0
				if tc.Index != nil {
					idx = *tc.Index
				}
				for len(calls) <= idx {
					calls = append(calls, types.ToolCall{})
				}
				if tc.ID != "" {
					calls[idx].ID = tc.ID
				}
				if tc.Type != "" {
					calls[idx].Type = tc.Type
				}
				if tc.Function.Name != "" {
					calls[idx].Function.Name = tc.Function.Name
				}
				calls[idx].Function.Arguments += tc.Function.Arguments
			}
			if ch.FinishReason != "" {
				finish = ch.FinishReason
			}
			return
		}
		// streaming: forward the inner OpenAI-shaped chunk verbatim
		if err := emit([]byte(trimmed)); err != nil {
			fwdErr = err
			return
		}
		var chunk types.Chunk
		if json.Unmarshal([]byte(trimmed), &chunk) == nil && len(chunk.Choices) > 0 {
			if chunk.Choices[0].FinishReason != "" {
				finish = chunk.Choices[0].FinishReason
			}
			if chunk.Usage != nil {
				usage = chunk.Usage
			}
		}
	}

	err := ParseSSE(r, func(ev SSEEvent) error {
		data := strings.TrimSpace(ev.Data)
		if strings.HasPrefix(data, "data:") {
			data = strings.TrimSpace(strings.TrimPrefix(data, "data:"))
		}
		if data == "" {
			return nil
		}
		handle(data)
		return fwdErr
	})
	if err != nil && !errors.Is(err, errQoderDone) {
		return err
	}
	if fwdErr != nil && !errors.Is(fwdErr, errQoderDone) {
		return fwdErr
	}

	if req.Stream {
		if finish == "" {
			finish = "stop"
		}
		finishChunk := fmt.Sprintf(`{"id":%q,"object":"chat.completion.chunk","created":%d,"choices":[{"index":0,"delta":{},"finish_reason":%q}]%s}`,
			id, created, finish, usageFragment(usage))
		if err := emit([]byte(finishChunk)); err != nil {
			return err
		}
		return emit([]byte("[DONE]"))
	}

	msg := types.Message{Role: "assistant", ToolCalls: dropEmptyCalls(calls)}
	if s := content.String(); s != "" {
		msg.Content, _ = json.Marshal(s)
	}
	if finish == "" {
		finish = "stop"
	}
	resp := types.ChatResponse{ID: id, Object: "chat.completion", Created: created, Model: req.Model,
		Choices: []types.Choice{{FinishReason: finish, Message: msg}}, Usage: usage}
	b, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if err := emit(b); err != nil {
		return err
	}
	return emit([]byte("[DONE]"))
}

func usageFragment(u *types.Usage) string {
	if u == nil {
		return ""
	}
	b, _ := json.Marshal(u)
	return `,"usage":` + string(b)
}

func dropEmptyCalls(cs []types.ToolCall) []types.ToolCall {
	var out []types.ToolCall
	for _, c := range cs {
		if c.ID == "" && c.Function.Name == "" && c.Function.Arguments == "" {
			continue
		}
		if c.Type == "" {
			c.Type = "function"
		}
		if c.ID == "" {
			c.ID = "call_" + strings.ReplaceAll(uuidDashed(), "-", "")[:24]
		}
		out = append(out, c)
	}
	return out
}

var errQoderDone = errors.New("qoder stream done")
