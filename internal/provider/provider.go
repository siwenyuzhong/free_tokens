package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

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

// ClassifyHTTPError maps an upstream response to a routing error class.
func ClassifyHTTPError(resp *http.Response, body []byte) error {
	switch {
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("%w: upstream %d: %s", ErrAuth, resp.StatusCode, snippet(body))
	case resp.StatusCode == http.StatusPaymentRequired || resp.StatusCode == http.StatusTooManyRequests:
		return fmt.Errorf("%w: upstream %d: %s", ErrQuota, resp.StatusCode, snippet(body))
	case resp.StatusCode >= 500:
		return fmt.Errorf("provider server error %d: %s", resp.StatusCode, snippet(body))
	default:
		return fmt.Errorf("provider error %d: %s", resp.StatusCode, snippet(body))
	}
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

func EncodeJSON(v any) ([]byte, error) { return json.Marshal(v) }
