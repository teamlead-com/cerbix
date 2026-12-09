package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/store"
)

func resetAuthenticator(t *testing.T, fs *fakeStore, withMail bool) *Authenticator {
	t.Helper()
	a := localAuthenticator(t, fs, "", "")
	if withMail {
		// Unreachable SMTP: Send fails fast, but the token is created before sending.
		a.WithMailer(mailer.New("127.0.0.1", 1, "", "", "noreply@x", "http://localhost:8080"))
	}
	return a
}

func TestResetRequestCreatesToken(t *testing.T) {
	fs := newFakeStore()
	hash, _ := HashPassword("pw12345678")
	if _, err := fs.CreateLocalUser(context.Background(), "user@x", "User", hash, false); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	a := resetAuthenticator(t, fs, true)

	// Known local email → 200 and a reset token is created.
	rec := httptest.NewRecorder()
	a.ResetRequestHandler(rec, jsonPost("/auth/local/reset/request",
		strings.NewReader(`{"email":"user@x"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("request code = %d, want 200", rec.Code)
	}
	if len(fs.resetTokens) != 1 {
		t.Fatalf("expected 1 reset token, got %d", len(fs.resetTokens))
	}

	// Unknown email → still 200 (no enumeration) and no new token.
	rec = httptest.NewRecorder()
	a.ResetRequestHandler(rec, jsonPost("/auth/local/reset/request",
		strings.NewReader(`{"email":"ghost@x"}`)))
	if rec.Code != http.StatusOK || len(fs.resetTokens) != 1 {
		t.Fatalf("unknown email: code=%d tokens=%d, want 200/1", rec.Code, len(fs.resetTokens))
	}
}

func TestResetRequestDisabledWithoutMailer(t *testing.T) {
	fs := newFakeStore()
	hash, _ := HashPassword("pw12345678")
	_, _ = fs.CreateLocalUser(context.Background(), "user@x", "User", hash, false)
	a := resetAuthenticator(t, fs, false) // no mailer

	rec := httptest.NewRecorder()
	a.ResetRequestHandler(rec, jsonPost("/auth/local/reset/request",
		strings.NewReader(`{"email":"user@x"}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("request code = %d, want 200", rec.Code)
	}
	if len(fs.resetTokens) != 0 {
		t.Fatal("no token should be created without a mailer")
	}
}

func TestResetConfirm(t *testing.T) {
	fs := newFakeStore()
	oldHash, _ := HashPassword("oldpassword")
	u, _ := fs.CreateLocalUser(context.Background(), "user@x", "User", oldHash, false)
	a := resetAuthenticator(t, fs, true)

	seed := func(raw string, exp time.Time, used bool) {
		fs.mu.Lock()
		if fs.resetTokens == nil {
			fs.resetTokens = map[string]resetTok{}
		}
		fs.resetTokens[store.HashToken(raw)] = resetTok{userID: u.ID, expires: exp, used: used}
		fs.mu.Unlock()
	}

	// Valid token → 204 and the password is updated.
	seed("goodtok", time.Now().Add(time.Hour), false)
	rec := httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"goodtok","new_password":"brandnewpass"}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("confirm code = %d, want 204 (%s)", rec.Code, rec.Body.String())
	}
	if h := fs.passwords[u.ID]; h == "" {
		t.Fatal("password not set after reset")
	} else if ok, _ := VerifyPassword(h, "brandnewpass"); !ok {
		t.Fatal("new password does not verify")
	}

	// Reusing the same token → 400 (single-use).
	rec = httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"goodtok","new_password":"anotherpass1"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("reused token code = %d, want 400", rec.Code)
	}

	// Expired token → 400.
	seed("expiredtok", time.Now().Add(-time.Minute), false)
	rec = httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"expiredtok","new_password":"anotherpass1"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expired token code = %d, want 400", rec.Code)
	}

	// Unknown token → 400.
	rec = httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"nope","new_password":"anotherpass1"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown token code = %d, want 400", rec.Code)
	}

	// Too-short new password → 400 (before touching the token).
	seed("shortpwtok", time.Now().Add(time.Hour), false)
	rec = httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"shortpwtok","new_password":"short"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short password code = %d, want 400", rec.Code)
	}
}

// fakePolicy is a PolicySource returning a fixed live policy.
type fakePolicy struct{ p domain.AuthPolicy }

func (f fakePolicy) AuthPolicy() domain.AuthPolicy { return f.p }

func TestResetConfirmUsesLivePolicyMinLength(t *testing.T) {
	fs := newFakeStore()
	hash, _ := HashPassword("pw12345678")
	u, _ := fs.CreateLocalUser(context.Background(), "user@x", "User", hash, false)
	a := resetAuthenticator(t, fs, true)
	// The instance policy raises the minimum beyond the config default (8).
	a.WithSettings(fakePolicy{p: domain.AuthPolicy{MinPasswordLen: 12, RequireTOTP: domain.TOTPNone}})

	tok := "tok-live-policy"
	_ = fs.CreatePasswordResetToken(context.Background(), u.ID, store.HashToken(tok), time.Now().Add(time.Hour))

	// 10 chars passes the config default but must fail the live policy.
	rec := httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"`+tok+`","new_password":"pw12345678"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short-for-policy password = %d, want 400", rec.Code)
	}
	// 12 chars passes.
	rec = httptest.NewRecorder()
	a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
		strings.NewReader(`{"token":"`+tok+`","new_password":"pw1234567890"}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("policy-length password = %d, want 204 (body: %s)", rec.Code, rec.Body.String())
	}
}

// TestResetRequestForAPersonDeletedMeanwhileIsNoError (iter-0232 round 7, round-6 open defect 3): the
// person whose address asks for a reset is deleted between the credential read and the token's
// insert, which the store answers ErrNotFound (its foreign key on the user). The answer is the
// designed 200 {"ok":true}, and the log says it at INFO — reset_user_deleted_meanwhile with the
// user's id — never the ERROR reset_token_store_failed, which stays for a real store failure.
func TestResetRequestForAPersonDeletedMeanwhileIsNoError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		err      error
		wantLine string
		noLine   string
	}{
		{"deleted meanwhile", store.ErrNotFound, "level=INFO msg=reset_user_deleted_meanwhile user_id=", "level=ERROR"},
		{"store failure", errors.New("store: create password reset token: connection reset"),
			"level=ERROR msg=reset_token_store_failed ", "reset_user_deleted_meanwhile"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeStore()
			if _, err := fs.CreateLocalUser(context.Background(), "user@x", "User", "x", false); err != nil {
				t.Fatal(err)
			}
			a := resetAuthenticator(t, fs, true)
			var logs bytes.Buffer
			a.logger = slog.New(slog.NewTextHandler(&logs, nil))
			fs.fail = map[string]error{"CreatePasswordResetToken": tc.err}
			rec := httptest.NewRecorder()
			a.ResetRequestHandler(rec, jsonPost("/auth/local/reset/request", strings.NewReader(`{"email":"user@x"}`)))
			if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"ok":true}` {
				t.Fatalf("answer = %d %s, want 200 {\"ok\":true}", rec.Code, rec.Body.String())
			}
			if strings.Count(logs.String(), tc.wantLine) != 1 || strings.Contains(logs.String(), tc.noLine) {
				t.Fatalf("the log does not hold %q once without %q:\n%s", tc.wantLine, tc.noLine, logs.String())
			}
		})
	}
}
