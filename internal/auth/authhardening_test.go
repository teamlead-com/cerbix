package auth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// TestCallbackAllowlistFailsClosed proves an enforced email allowlist rejects a
// login with a missing or unverified email (the enumeration/bypass fix), and
// accepts only a verified, permitted one.
func TestCallbackAllowlistFailsClosed(t *testing.T) {
	run := func(t *testing.T, email string, verified bool, wantCode int) {
		t.Helper()
		fs := newFakeStore()
		mock := newMockOIDC(t, "cerbix")
		a := testAuthenticator(t, fs, mock)
		a.WithSettings(fakePolicy{p: domain.AuthPolicy{AllowedEmailDomains: []string{"x.com"}}})

		_ = fs.CreateAuthFlow(context.Background(), store.AuthFlow{
			State: "s1", Nonce: "n1", PKCEVerifier: "verifier-123456789012345678901234567890123456789012",
			RedirectTo: "/dash", ExpiresAt: time.Now().Add(time.Minute),
		})
		mock.sub, mock.email, mock.name, mock.nn = "kc-sub", email, "N", "n1"
		mock.emailVerified = verified

		rec := httptest.NewRecorder()
		a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state=s1&code=abc", nil))
		if rec.Code != wantCode {
			t.Fatalf("email=%q verified=%v: code = %d, want %d (%s)", email, verified, rec.Code, wantCode, rec.Body.String())
		}
	}
	// Allowlist enforced:
	run(t, "", true, http.StatusForbidden)               // no email → blocked (was the bypass)
	run(t, "admin@x.com", false, http.StatusForbidden)   // unverified → blocked
	run(t, "admin@evil.com", true, http.StatusForbidden) // wrong domain → blocked
	run(t, "admin@x.com", true, http.StatusFound)        // verified + permitted → allowed
}

// TestLoginTOTPPolicyFailsClosed proves that when TOTP is mandatory but the user record cannot be
// loaded to evaluate the policy, no session is issued (fail closed), and that the answer says which
// of two things happened (iter-0232 round 7, owner decision on round-6 default 23):
//   - the person was deleted between the credential read and the policy's user read (ErrNotFound):
//     there is no one to sign in — 401 {"error":"unauthorized"}, the answer an unknown account gets;
//   - the read failed (a database error): 500, the server's failure.
func TestLoginTOTPPolicyFailsClosed(t *testing.T) {
	cases := []struct {
		name     string
		readErr  func(fs *fakeStore, userID string)
		wantCode int
		wantBody string
	}{
		{"deleted meanwhile", func(fs *fakeStore, userID string) { delete(fs.usersByID, userID) },
			http.StatusUnauthorized, `{"error":"unauthorized"}`},
		{"database read error", func(fs *fakeStore, _ string) {
			fs.fail = map[string]error{"GetUser": errors.New("store: get user: connection reset")}
		}, http.StatusInternalServerError, `{"error":"internal error"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeStore()
			a := localAuthenticator(t, fs, "", "")
			a.WithSettings(fakePolicy{p: domain.AuthPolicy{MinPasswordLen: 8, RequireTOTP: domain.TOTPAll}})
			hash, _ := HashPassword("pw12345678")
			u, err := fs.CreateLocalUser(context.Background(), "u@x", "U", hash, false)
			if err != nil {
				t.Fatalf("seed: %v", err)
			}
			tc.readErr(fs, u.ID)

			rec := httptest.NewRecorder()
			a.LocalLoginHandler(rec, jsonPost("/auth/local/login",
				strings.NewReader(`{"username":"u@x","password":"pw12345678"}`)))
			if rec.Code != tc.wantCode || strings.TrimSpace(rec.Body.String()) != tc.wantBody {
				t.Fatalf("code = %d %q, want %d %s (fail-closed, no MFA-less session)", rec.Code, rec.Body.String(), tc.wantCode, tc.wantBody)
			}
			if len(fs.sessions) != 0 {
				t.Fatalf("no session must be issued on the fail-closed path, got %d", len(fs.sessions))
			}
		})
	}
}

// iter-0232 round 6, item 10: the person signing in through the identity provider is deleted between
// their provisioning and the session's insert, whose foreign key meets them gone (ErrNotFound from
// the store). There is no one to sign in: 401, no session — never a 500.
func TestCallbackOfAPersonDeletedMeanwhileIs401(t *testing.T) {
	fs := newFakeStore()
	mock := newMockOIDC(t, "cerbix")
	a := testAuthenticator(t, fs, mock)
	_ = fs.CreateAuthFlow(context.Background(), store.AuthFlow{
		State: "s1", Nonce: "n1", PKCEVerifier: "verifier-123456789012345678901234567890123456789012",
		RedirectTo: "/dash", ExpiresAt: time.Now().Add(time.Minute),
	})
	mock.sub, mock.email, mock.name, mock.nn = "kc-sub", "leaving@x.com", "N", "n1"
	mock.emailVerified = true
	fs.sessionErr = store.ErrNotFound
	rec := httptest.NewRecorder()
	a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state=s1&code=abc", nil))
	if rec.Code != http.StatusUnauthorized || strings.TrimSpace(rec.Body.String()) != "unauthorized" {
		t.Fatalf("callback of a person deleted meanwhile = %d %q, want 401 \"unauthorized\"", rec.Code, rec.Body.String())
	}
	if len(fs.sessions) != 0 {
		t.Fatalf("a session was stored for a person deleted meanwhile: %d", len(fs.sessions))
	}
}
