package provider_test

import (
	"net/http"
	"testing"

	"freetokens/internal/provider"
)

// SCNet answers HTTP 431 "Account Suspension" when the account itself is
// suspended (quota/欠费). That must not be reported as a dead credential:
// re-login cannot fix it, so it needs its own error class.
func TestClassify431AccountSuspension(t *testing.T) {
	err := provider.ClassifyHTTPError(
		&http.Response{StatusCode: http.StatusRequestHeaderFieldsTooLarge},
		[]byte(`{"error":{"message":"Account Suspension (request_id: abc)"}}`))
	if !provider.IsSuspended(err) {
		t.Fatalf("431 Account Suspension classified as %v, want suspended", err)
	}
	if provider.IsAuth(err) {
		t.Fatal("suspension must not be treated as an expired credential")
	}
}
