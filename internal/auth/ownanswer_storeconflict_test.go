package auth

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/store"
)

// ownAnswerDoor is a place of this package where a store error meets a door that answers on its
// own: the operation its log names, the fake's method that fails, and the request that meets it.
type ownAnswerDoor struct {
	name, op, method string
	// prepare builds the authenticator, its log captured into logs, and the state the request needs.
	prepare func(t *testing.T, fs *fakeStore, logs *bytes.Buffer) *Authenticator
	send    func(a *Authenticator) *httptest.ResponseRecorder
	// check holds the answer and the store after the request, for each kind of store error.
	check func(t *testing.T, kind string, fs *fakeStore, rec *httptest.ResponseRecorder)
}

func ownAnswerDoors() []ownAnswerDoor {
	const sessionToken = "own-answer-session"
	withLogs := func(a *Authenticator, logs *bytes.Buffer) *Authenticator {
		a.logger = slog.New(slog.NewTextHandler(logs, nil))
		return a
	}
	resetUser := func(t *testing.T, fs *fakeStore, logs *bytes.Buffer) *Authenticator {
		t.Helper()
		if _, err := fs.CreateLocalUser(context.Background(), "user@x", "User", "x", false); err != nil {
			t.Fatal(err)
		}
		return withLogs(resetAuthenticator(t, fs, true), logs)
	}
	resetRequest := func(a *Authenticator) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		a.ResetRequestHandler(rec, jsonPost("/auth/local/reset/request", strings.NewReader(`{"email":"user@x"}`)))
		return rec
	}
	resetAnswer := func(t *testing.T, _ string, _ *fakeStore, rec *httptest.ResponseRecorder) {
		t.Helper()
		if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != `{"ok":true}` {
			t.Fatalf("answer = %d %s, want the designed 200 {\"ok\":true}", rec.Code, strings.TrimSpace(rec.Body.String()))
		}
	}
	return []ownAnswerDoor{
		{name: "sign-out", op: "session_delete", method: "DeleteSession",
			prepare: func(t *testing.T, fs *fakeStore, logs *bytes.Buffer) *Authenticator {
				t.Helper()
				a := withLogs(testAuthenticator(t, fs, newMockOIDC(t, "cerbix")), logs)
				u, err := fs.CreateLocalUser(context.Background(), "s@x", "S", "x", false)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := fs.CreateSession(context.Background(), u.ID, sessionToken, time.Now().Add(time.Hour)); err != nil {
					t.Fatal(err)
				}
				return a
			},
			send: func(a *Authenticator) *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, "/auth/logout", nil)
				req.AddCookie(&http.Cookie{Name: "cerbix_session", Value: sessionToken})
				rec := httptest.NewRecorder()
				a.LogoutHandler(rec, req)
				return rec
			},
			check: func(t *testing.T, kind string, fs *fakeStore, rec *httptest.ResponseRecorder) {
				t.Helper()
				body := strings.TrimSpace(rec.Body.String())
				cleared := false
				for _, c := range rec.Result().Cookies() {
					cleared = cleared || (c.Name == "cerbix_session" && c.MaxAge < 0)
				}
				if _, err := fs.SessionByToken(context.Background(), sessionToken); err != nil {
					t.Fatalf("the session is gone after a refused delete: %v", err)
				}
				if kind == "deadlock" {
					// The session stands, so the person is still signed in: say so, and keep the cookie.
					want := `{"error":"` + DeadlockSentence + `"}`
					if rec.Code != http.StatusServiceUnavailable || body != want || rec.Header().Get("Retry-After") != "1" ||
						rec.Header().Get("Content-Type") != "application/json" {
						t.Fatalf("answer = %d %s %s Retry-After %q, want 503 application/json %s Retry-After \"1\"", rec.Code,
							rec.Header().Get("Content-Type"), body, rec.Header().Get("Retry-After"), want)
					}
					if len(rec.Result().Cookies()) != 0 {
						t.Fatalf("a sign-out whose session stands set a cookie: %v", rec.Header().Values("Set-Cookie"))
					}
					return
				}
				// A reference gone and a real failure keep the sign-out's answer: 200, the cookie cleared.
				if rec.Code != http.StatusOK || body != `{"redirect_to":"/"}` || !cleared || rec.Header().Get("Retry-After") != "" {
					t.Fatalf("answer = %d %s cleared %v Retry-After %q, want 200 {\"redirect_to\":\"/\"} with the cookie cleared",
						rec.Code, body, cleared, rec.Header().Get("Retry-After"))
				}
			}},
		{name: "reset request, the token", op: "reset_token_store", method: "CreatePasswordResetToken",
			prepare: resetUser, send: resetRequest, check: resetAnswer},
		{name: "reset request, the lookup", op: "reset_lookup", method: "LocalCredentialByEmail",
			prepare: resetUser, send: resetRequest, check: resetAnswer},
		{name: "first administrator", op: "bootstrap_admin", method: "SetGlobalAdmin",
			prepare: func(t *testing.T, fs *fakeStore, logs *bytes.Buffer) *Authenticator {
				t.Helper()
				mock := newMockOIDC(t, "cerbix")
				a := withLogs(testAuthenticator(t, fs, mock, "admin@x.com"), logs)
				_ = fs.CreateAuthFlow(context.Background(), store.AuthFlow{State: "s1", Nonce: "n1",
					PKCEVerifier: "verifier-123456789012345678901234567890123456789012", RedirectTo: "/dash", ExpiresAt: time.Now().Add(time.Minute)})
				mock.sub, mock.email, mock.name, mock.nn = "kc-admin", "admin@x.com", "Admin", "n1"
				return a
			},
			send: func(a *Authenticator) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state=s1&code=abc", nil))
				return rec
			},
			check: func(t *testing.T, _ string, fs *fakeStore, rec *httptest.ResponseRecorder) {
				t.Helper()
				// The sign-in goes on without the grant, which the person's next sign-in tries again.
				if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/dash" || !hasCookie(rec, "cerbix_session") {
					t.Fatalf("callback = %d %q (%s), want 302 to /dash with a session", rec.Code, rec.Header().Get("Location"),
						strings.TrimSpace(rec.Body.String()))
				}
				fs.mu.Lock()
				defer fs.mu.Unlock()
				if u := fs.usersBySub["kc-admin"]; u.IsGlobalAdmin {
					t.Fatalf("a refused grant made %s a global administrator", u.Email)
				}
			}},
	}
}

// TestDoorsWithTheirOwnAnswerLogTheRule (iter-0232 round 8): a door that answers a store error on
// its own — the sign-out, the reset request, the first administrator's grant during an identity
// provider's sign-in — still logs a deadlock victim (40P01) as the one WARN api_deadlock and a
// reference deleted meanwhile (23503) as the one WARN api_reference_gone with the constraint, with
// none of the database's text and no ERROR; a real failure keeps the door's ERROR `<op>_failed`.
// The answers stay the doors' own, but for the sign-out whose session a deadlock kept: 503 with
// Retry-After: 1, the cookie not cleared.
func TestDoorsWithTheirOwnAnswerLogTheRule(t *testing.T) {
	for _, door := range ownAnswerDoors() {
		for kind, injected := range storeErrorKinds() {
			t.Run(door.name+"/"+kind, func(t *testing.T) {
				fs := newFakeStore()
				var logs bytes.Buffer
				a := door.prepare(t, fs, &logs)
				fs.mu.Lock()
				fs.fail = map[string]error{door.method: injected}
				fs.mu.Unlock()
				rec := door.send(a)
				door.check(t, kind, fs, rec)
				log := logs.String()
				switch kind {
				case "deadlock":
					assertOneLine(t, log, "level=WARN msg=api_deadlock op="+door.op+"\n")
				case "reference gone":
					assertOneLine(t, log, "level=WARN msg=api_reference_gone op="+door.op+" constraint=sessions_user_id_fkey\n")
				case "failure":
					if strings.Count(log, "level=ERROR msg="+door.op+"_failed ") != 1 {
						t.Fatalf("the log does not hold the ERROR %s_failed once:\n%s", door.op, log)
					}
					return // the ERROR line of a real failure carries its text, as it always did
				}
				if strings.Contains(rec.Body.String(), conflictSecret) || strings.Contains(log, conflictSecret) {
					t.Fatalf("the database's text reached the answer or the log:\n%s\n%s", rec.Body.String(), log)
				}
				if strings.Contains(log, "level=ERROR") {
					t.Fatalf("a conflict wrote an ERROR:\n%s", log)
				}
			})
		}
	}
}
