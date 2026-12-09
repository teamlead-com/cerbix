package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/store"
)

// emailLookupStore is the fake store with the account lookup counted, refusing a text PostgreSQL's
// text cannot hold as the database does (a NUL is SQLSTATE 22021 there): an email that reaches it
// was not checked at the door.
type emailLookupStore struct {
	*fakeStore
	mu      sync.Mutex
	lookups int
}

func (s *emailLookupStore) LocalCredentialByEmail(ctx context.Context, email string) (store.LocalCredential, error) {
	s.mu.Lock()
	s.lookups++
	s.mu.Unlock()
	if strings.ContainsRune(email, 0) {
		return store.LocalCredential{}, errors.New(`ERROR: invalid byte sequence for encoding "UTF8": 0x00 (SQLSTATE 22021)`)
	}
	return s.fakeStore.LocalCredentialByEmail(ctx, email)
}

func (s *emailLookupStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lookups
}

// iter-0232 round 4 (P2-1): an email with a NUL character on the local sign-in and the reset
// request is the request's fault — 400 with the API's sentence, answered before the account is
// looked up, with no ERROR in the log. It was looked up, the database refused it, and the sign-in
// answered 500 with ERROR local_credential_lookup_failed; the reset request answered its 200 with
// ERROR reset_lookup_failed.
func TestAnUnstorableEmailIsRefusedBeforeTheAccountIsLookedUp(t *testing.T) {
	const sentence = "a text value contains a NUL character or is not valid UTF-8"
	for _, c := range []struct{ name, path, body string }{
		{"sign-in", "/auth/local/login", `{"username":"a\u0000b@example.com","password":"pw12345678"}`},
		{"reset request", "/auth/local/reset/request", `{"email":"a\u0000b@example.com"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs := &emailLookupStore{fakeStore: newFakeStore()}
			var logs bytes.Buffer
			cfg := &config.Config{
				Local:   config.LocalAuthConfig{Enabled: true, MinPasswordLength: 8, LoginRateLimitPerMinute: 10},
				Session: config.SessionConfig{CookieName: "cerbix_session", TTL: config.Duration(time.Hour)},
			}
			a, err := New(context.Background(), cfg, fs, slog.New(slog.NewTextHandler(&logs, nil)))
			if err != nil {
				t.Fatal(err)
			}
			// With mail, so the reset request reaches its lookup (it does nothing without).
			a.WithMailer(mailer.New("127.0.0.1", 1, "", "", "noreply@x", "http://localhost:8080"))
			mux := http.NewServeMux()
			a.Routes(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, jsonPost(c.path, strings.NewReader(c.body)))
			var got struct {
				Error string `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &got)
			if rec.Code != http.StatusBadRequest || got.Error != sentence {
				t.Errorf("%s = %d %s, want 400 {\"error\":%q}", c.path, rec.Code, strings.TrimSpace(rec.Body.String()), sentence)
			}
			if n := fs.count(); n != 0 {
				t.Errorf("%s looked the account up %d time(s): the email is refused before the database is asked", c.path, n)
			}
			if strings.Contains(logs.String(), "level=ERROR") {
				t.Errorf("%s logged an ERROR for a request value: %s", c.path, logs.String())
			}
		})
	}
}
