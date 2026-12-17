package router

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"freetokens/internal/provider"
)

// A quota error carrying the upstream's own resetAt must park the target only
// until that moment (min 1 minute), not the blanket 6 hours; without a reset
// time the blanket quota penalty stays. Each scenario uses a fresh pool
// because cooldowns only ever extend, never shrink (by design).
func TestReportQuotaCooldownRespectsUpstreamResetAt(t *testing.T) {
	t.Run("resetAt about an hour ahead shrinks 6h to that window", func(t *testing.T) {
		p, target := poolWithOneTarget(t)
		// workbuddy-style 429: "will reset at 10:37" — about an hour ahead.
		p.Report(target, resetErr(time.Now().Add(70*time.Minute)))
		d := time.Until(cooldownOf(p, "wb"))
		if d > 71*time.Minute || d < 69*time.Minute {
			t.Fatalf("cooldown ≈ %.1fmin, want ≈70min (the upstream reset window)", d.Minutes())
		}
	})

	t.Run("reset far beyond 6h still caps at the blanket 6h penalty", func(t *testing.T) {
		p, target := poolWithOneTarget(t)
		p.Report(target, resetErr(time.Now().Add(12*time.Hour)))
		if until := cooldownOf(p, "wb"); until.Before(time.Now().Add(5 * time.Hour)) {
			t.Fatalf("cooldown = %s, want the 6h cap when resetAt is far away", until.Format(time.RFC3339))
		}
	})

	t.Run("quota without resetAt keeps the 6h penalty", func(t *testing.T) {
		p, target := poolWithOneTarget(t)
		p.Report(target, fmt.Errorf("%w: upstream 429: no reset info", provider.ErrQuota))
		if until := cooldownOf(p, "wb"); until.Before(time.Now().Add(5 * time.Hour)) {
			t.Fatalf("cooldown = %s, want ≈6h for quota without resetAt", until.Format(time.RFC3339))
		}
	})

	t.Run("auth errors keep 72h", func(t *testing.T) {
		p, target := poolWithOneTarget(t)
		p.Report(target, provider.ClassifyHTTPError(&http.Response{StatusCode: http.StatusUnauthorized}, []byte(`{}`)))
		if until := cooldownOf(p, "wb"); until.Before(time.Now().Add(71 * time.Hour)) {
			t.Fatalf("cooldown = %s, want ≈72h for auth errors", until.Format(time.RFC3339))
		}
	})

	t.Run("transient errors stay at 3 minutes", func(t *testing.T) {
		p, target := poolWithOneTarget(t)
		p.Report(target, fmt.Errorf("read: connection reset"))
		if d := time.Until(cooldownOf(p, "wb")); d > 3*time.Minute+5*time.Second || d < time.Minute {
			t.Fatalf("cooldown ≈ %.1fs, want ≈3min for transient errors", d.Seconds())
		}
	})

	t.Run("reset window under a minute clamps to 1 minute", func(t *testing.T) {
		p, target := poolWithOneTarget(t)
		p.Report(target, resetErr(time.Now().Add(10*time.Second)))
		d := time.Until(cooldownOf(p, "wb"))
		if d > time.Minute+5*time.Second || d < 30*time.Second {
			t.Fatalf("cooldown ≈ %.1fs, want ≈1min (clamped so a lifting window is not re-hit instantly)", d.Seconds())
		}
	})
}

func poolWithOneTarget(t *testing.T) (*Pool, Target) {
	t.Helper()
	p := New()
	wb := &fakeProv{id: "wb"}
	acc := []*provider.Account{{Name: "me"}}
	p.AddProvider(wb, acc, []string{"m"})
	return p, Target{Provider: wb, Account: acc[0]}
}

func resetErr(reset time.Time) error {
	body := fmt.Sprintf(`{"code":6004,"msg":"频率限制","resetAt":%d}`, reset.Unix())
	return provider.ClassifyHTTPError(&http.Response{StatusCode: http.StatusTooManyRequests}, []byte(body))
}

func cooldownOf(p *Pool, providerID string) time.Time {
	for _, row := range p.Status() {
		if row["provider"] == providerID {
			if s, ok := row["cooldown_until"].(string); ok {
				tm, err := time.Parse(time.RFC3339, s)
				if err != nil {
					panic(err)
				}
				return tm
			}
		}
	}
	return time.Time{}
}
