package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"freetokens/internal/types"
)

// Account is one logged-in upstream identity (token/cookie/API key).
type Account struct {
	Name    string            `json:"name"`
	Token   string            `json:"token"`
	APIKey  string            `json:"api_key"`
	Headers map[string]string `json:"headers"`
	Extra   map[string]any    `json:"extra"`
}

// UsageInfo describes what an account has left.
type UsageInfo struct {
	Used      float64
	Quota     float64
	Unit      string // tokens | credits | requests
	ResetText string
}

// ErrQuota means the account is exhausted today / rate limited by design.
var ErrQuota = errors.New("provider quota exhausted")

// ErrAuth means the account credential is dead (expired/revoked/banned).
var ErrAuth = errors.New("provider auth failed")

// ErrAccountSuspended means the upstream account itself is suspended by the
// vendor (e.g. SCNet returns HTTP 431 "Account Suspension"). Not a credential
// problem: the session is still valid, so re-login cannot fix it.
var ErrAccountSuspended = errors.New("provider account suspended")

// Provider talks to one third-party app or API vendor.
type Provider interface {
	ID() string
	Kind() string
	Models(ctx context.Context, acc *Account) ([]string, error)
	// ChatStream forwards a normalized request; emit receives serialized
	// OpenAI-style SSE data payloads, the provider must emit "[DONE]" last.
	ChatStream(ctx context.Context, acc *Account, req *types.ChatRequest, emit func(data []byte) error) error
}

// CheckIner is implemented by providers with a daily free-credit sign-in.
// Providers without it never block scheduling.
type CheckIner interface {
	CheckIn(ctx context.Context, acc *Account) (string, error)
}

// Usageer is implemented by providers that can report account quota.
type Usageer interface {
	Usage(ctx context.Context, acc *Account) (*UsageInfo, error)
}

// Loginer is implemented by providers whose first credential must be
// obtained through an interactive browser handoff (e.g. workbuddy).
type Loginer interface {
	// Login blocks until the user finishes the sign-in at the URL passed
	// to onAuthURL, then the provider persists the resulting session.
	Login(ctx context.Context, acc *Account, onAuthURL func(string)) error
}

// ModelDesc pairs an exposed model name with its human-readable upstream name.
type ModelDesc struct {
	Name        string // name clients pass to the gateway
	DisplayName string // upstream's pretty label ("" if unknown)
	Free        bool   // upstream marks it as zero-cost
}

// ModelDescriber is implemented by providers whose upstream labels models
// with names different from the routing keys (e.g. qoder).
type ModelDescriber interface {
	ModelsDetailed(ctx context.Context, acc *Account) ([]ModelDesc, error)
}

// Cleaner is implemented by providers that own a subprocess (e.g. freecode's
// spawned serve). Called once at gateway shutdown so the subprocess does
// not outlive the gateway as an orphan. A provider that did not spawn the
// subprocess leaves it alone.
type Cleaner interface {
	Stop()
}

// ClassifyHTTPError maps an upstream response to a routing error class.
func ClassifyHTTPError(resp *http.Response, body []byte) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: upstream %d: %s", ErrAuth, resp.StatusCode, snippet(body))
	case resp.StatusCode == http.StatusRequestHeaderFieldsTooLarge && bytes.Contains(body, []byte("Account Suspension")):
		// SCNet only: HTTP 431 means the account itself is suspended
		// (quota/欠费), not a broken credential — keep it out of the
		// re-login path so the desktop shows the real cause.
		return fmt.Errorf("%w: upstream 431 Account Suspension", ErrAccountSuspended)
	case resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusTooManyRequests:
		return quotaErrWithReset(resp.StatusCode, body)
	case resp.StatusCode >= 500:
		return fmt.Errorf("provider server error %d: %s", resp.StatusCode, snippet(body))
	default:
		return fmt.Errorf("provider error %d: %s", resp.StatusCode, snippet(body))
	}
}

// quotaResetError is an ErrQuota that carries the reset time the upstream
// announced (e.g. workbuddy 429 code 6004 "将在 …重置", resetAt unix seconds).
type quotaResetError struct {
	err     error
	resetAt time.Time
}

func (e *quotaResetError) Error() string { return e.err.Error() }
func (e *quotaResetError) Unwrap() error { return e.err }

// QuotaResetAt returns when a quota error clears, as declared by the upstream
// itself; zero when the error is not quota or carried no reset time.
func QuotaResetAt(err error) time.Time {
	var qe *quotaResetError
	if errors.As(err, &qe) {
		return qe.resetAt
	}
	return time.Time{}
}

// quotaErrWithReset wraps the body as ErrQuota, attaching the upstream's own
// reset time when the JSON declares one, so the router can park the target
// only until the window actually lifts instead of the blanket quota penalty.
func quotaErrWithReset(status int, body []byte) error {
	wrapped := fmt.Errorf("%w: upstream %d: %s", ErrQuota, status, snippet(body))
	if reset, ok := parseResetAt(body); ok {
		return &quotaResetError{err: wrapped, resetAt: reset}
	}
	return wrapped
}

// parseResetAt best-effort reads `resetAt` from a JSON error body: unix
// seconds as a number or numeric string, or RFC3339. Looks at the top level
// and one level down (workbuddy nests it under "extra"). A past value is
// reported as absent — the caller keeps its default penalty for that case.
func parseResetAt(body []byte) (time.Time, bool) {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return time.Time{}, false
	}
	candidates := []any{m["resetAt"]}
	if extra, ok := m["extra"].(map[string]any); ok {
		candidates = append(candidates, extra["resetAt"])
	}
	for _, c := range candidates {
		var t time.Time
		switch v := c.(type) {
		case float64:
			t = time.Unix(int64(v), 0)
		case string:
			s := strings.TrimSpace(v)
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				t = time.Unix(n, 0)
			} else if parsed, err := time.Parse(time.RFC3339, s); err == nil {
				t = parsed
			}
		}
		if t.After(time.Now()) {
			return t, true
		}
	}
	return time.Time{}, false
}

func snippet(b []byte) string {
	const max = 300
	if len(b) > max {
		return string(b[:max]) + "..."
	}
	return string(b)
}

// IsQuota / IsAuth helpers for the router's failover decision.
func IsQuota(err error) bool { return errors.Is(err, ErrQuota) }
func IsAuth(err error) bool  { return errors.Is(err, ErrAuth) }
func IsSuspended(err error) bool {
	return errors.Is(err, ErrAccountSuspended)
}

func EncodeJSON(v any) ([]byte, error) { return json.Marshal(v) }
