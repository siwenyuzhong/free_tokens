package provider

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestClassifyHTTPError429CarriesUpstreamResetAt(t *testing.T) {
	// workbuddy 429 code 6004: resetAt unix seconds, also nested under extra.
	// Use a future timestamp: parseResetAt ignores a past window (that is a
	// stale test value, and treating it as valid would park a target forever).
	reset := time.Now().Add(time.Hour).Unix()
	body := []byte(`{"code":6004,"msg":"您的使用量已超出频率限制","resetAt":` + strconv.FormatInt(reset, 10) + `,"extra":{"resetAt":` + strconv.FormatInt(reset, 10) + `}}`)
	resp := &http.Response{StatusCode: http.StatusTooManyRequests}

	err := ClassifyHTTPError(resp, body)

	if !IsQuota(err) {
		t.Fatalf("429 must classify as quota: %v", err)
	}
	got := QuotaResetAt(err)
	if got.IsZero() {
		t.Fatalf("resetAt must be extracted from the body: %v", err)
	}
	if !got.Equal(time.Unix(reset, 0)) {
		t.Fatalf("resetAt = %v, want %v", got, time.Unix(reset, 0))
	}
	if !strings.Contains(err.Error(), "6004") {
		t.Fatalf("error text must keep the upstream snippet: %v", err)
	}
}

func TestClassifyHTTPErrorNoResetAt(t *testing.T) {
	// No parseable reset time in the body: plain quota error, zero reset.
	err := ClassifyHTTPError(&http.Response{StatusCode: http.StatusTooManyRequests}, []byte(`{"code":1,"msg":"limited"}`))
	if !IsQuota(err) || !QuotaResetAt(err).IsZero() {
		t.Fatalf("plain 429 must stay ErrQuota with no reset: %v", err)
	}

	// A non-quota status never carries a reset either.
	authErr := ClassifyHTTPError(&http.Response{StatusCode: http.StatusUnauthorized}, []byte(`{"resetAt":1797475023}`))
	if !IsAuth(authErr) || !QuotaResetAt(authErr).IsZero() {
		t.Fatalf("401 must stay ErrAuth without reset: %v", authErr)
	}
}

func TestParseResetAtShapes(t *testing.T) {
	future := time.Now().Add(2 * time.Hour)
	futureUnix := strconv.FormatInt(future.Unix(), 10)
	futureRFC := future.UTC().Format(time.RFC3339)

	cases := []struct {
		name string
		body string
		want bool
	}{
		{"top-level unix seconds", `{"resetAt":` + futureUnix + `}`, true},
		{"nested under extra", `{"extra":{"resetAt":"` + futureUnix + `"}}`, true},
		{"numeric string", `{"resetAt":"` + futureUnix + `"}`, true},
		{"rfc3339", `{"resetAt":"` + futureRFC + `"}`, true},
		{"past unix seconds", `{"resetAt":1000}`, false},
		{"absent", `{"msg":"limited"}`, false},
		{"not json", `not json at all`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseResetAt([]byte(tc.body))
			if ok != tc.want {
				t.Fatalf("ok = %v, want %v (got %v)", ok, tc.want, got)
			}
			if ok && !got.After(time.Now()) {
				t.Fatalf("reset %v must be in the future", got)
			}
		})
	}
}
