package appmux

// FR-041b §5.1: the telephony router limits requests that fail verification per CLIENT address, "as the
// existing limiter resolves it behind a proxy" — the resolver of the sign-in limiter, wired by New.
// Behind the configured proxy every request arrives from the proxy's address; two clients behind it
// must be budgeted separately, or one client's failures would refuse the other's (the provider's)
// callbacks.

import (
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/config"
)

func TestTelephonyFailureBudgetIsPerClientBehindTheProxy(t *testing.T) {
	s := newStackConfigured(t, true, nil, func(c *config.Config) { c.Server.TrustedProxyCount = 1 })
	path := "/api/v1/telephony/" + "Rk" + strings.Repeat("a1B2", 5) + "/sms"
	from := func(client string) reqOpt {
		return func(r *http.Request) {
			r.RemoteAddr = "10.0.0.2:44321" // the proxy
			r.Header.Set("X-Forwarded-For", client)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	// Unwired telephony: every request fails verification — 403 until the client's budget is spent.
	for i := 0; i < 30; i++ {
		if rec := s.do(http.MethodPost, path, strings.NewReader("Body=x"), from("198.51.100.7")); rec.Code != http.StatusForbidden {
			t.Fatalf("client A failure %d: %d, want 403", i+1, rec.Code)
		}
	}
	if rec := s.do(http.MethodPost, path, strings.NewReader("Body=x"), from("198.51.100.7")); rec.Code != http.StatusTooManyRequests {
		t.Errorf("client A over its budget: %d, want 429", rec.Code)
	}
	if rec := s.do(http.MethodPost, path, strings.NewReader("Body=x"), from("203.0.113.9")); rec.Code != http.StatusForbidden {
		t.Errorf("client B behind the same proxy: %d, want 403 — its own budget, not client A's", rec.Code)
	}
}
