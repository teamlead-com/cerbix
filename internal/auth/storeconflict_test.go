package auth

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// conflictSecret is in the message and the detail of every injected database error: neither the
// answer nor the log may carry it.
const conflictSecret = "conflict-secret-value-5e1d"

// storeErrorKinds are the three store errors every sign-in door is driven with, each wrapped as the
// store wraps one: a deadlock victim, a foreign key that met its row deleted meanwhile, and a real
// failure, which stays the server's.
func storeErrorKinds() map[string]error {
	return map[string]error{
		"deadlock": fmt.Errorf("store: write: %w", &pgconn.PgError{Code: "40P01",
			Message: "deadlock detected " + conflictSecret, Detail: "Process 1 waits for " + conflictSecret}),
		"reference gone": fmt.Errorf("store: write: %w", &pgconn.PgError{Code: "23503", ConstraintName: "sessions_user_id_fkey",
			Message: "insert violates foreign key " + conflictSecret, Detail: "Key (user_id)=(" + conflictSecret + ") is not present"}),
		"failure": errors.New("store: write: connection reset " + conflictSecret),
	}
}

// conflictFixture is an authenticator with local sign-in, the mock identity provider and a machine
// client, its log captured.
type conflictFixture struct {
	fs   *fakeStore
	mock *mockOIDC
	a    *Authenticator
	logs *bytes.Buffer
}

func newConflictFixture(t *testing.T) *conflictFixture {
	t.Helper()
	f := &conflictFixture{fs: newFakeStore(), mock: newMockOIDC(t, "cerbix"), logs: &bytes.Buffer{}}
	f.a = testAuthenticatorWith(t, f.fs, f.mock, func(c *config.Config) {
		c.Local = config.LocalAuthConfig{Enabled: true, MinPasswordLength: 8}
		c.OIDC.MachineClients = []string{"svc"}
	})
	f.a.logger = slog.New(slog.NewTextHandler(f.logs, nil))
	return f
}

// signInDoor is one place of this package where a store error reaches a response: the operation
// its log names, the fake's method that fails, and the request that meets it.
type signInDoor struct {
	op, method string
	// text marks a door whose 500 is the plain text `internal error` (the identity provider's).
	text bool
	// prepare readies the fixture so the request reaches the failing method; send sends it.
	prepare func(t *testing.T, f *conflictFixture)
	send    func(t *testing.T, f *conflictFixture) *httptest.ResponseRecorder
}

func signInDoors() []signInDoor {
	const password = "conflict-password-1"
	localUser := func(t *testing.T, f *conflictFixture) {
		t.Helper()
		hash, err := HashPassword(password)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.fs.CreateLocalUser(context.Background(), "u@example.com", "U", hash, false); err != nil {
			t.Fatal(err)
		}
	}
	localLogin := func(_ *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.a.LocalLoginHandler(rec, jsonPost("/auth/local/login",
			strings.NewReader(`{"username":"u@example.com","password":"`+password+`"}`)))
		return rec
	}
	flow := func(_ *testing.T, f *conflictFixture) {
		_ = f.fs.CreateAuthFlow(context.Background(), store.AuthFlow{State: "s1", Nonce: "n1",
			PKCEVerifier: "verifier-123456789012345678901234567890123456789012", RedirectTo: "/", ExpiresAt: time.Now().Add(time.Minute)})
		f.mock.sub, f.mock.email, f.mock.name, f.mock.nn = "kc-sub", "u@example.com", "U", "n1"
	}
	callback := func(_ *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state=s1&code=abc", nil))
		return rec
	}
	session := func(t *testing.T, f *conflictFixture) {
		t.Helper()
		u, err := f.fs.CreateLocalUser(context.Background(), "s@example.com", "S", "x", false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.fs.CreateSession(context.Background(), u.ID, "cookie-token", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	guarded := func(f *conflictFixture, req *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		f.a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		})).ServeHTTP(rec, req)
		return rec
	}
	withCookie := func(_ *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
		req.AddCookie(&http.Cookie{Name: "cerbix_session", Value: "cookie-token"})
		return guarded(f, req)
	}
	withBearer := func(token func(t *testing.T, f *conflictFixture) string) func(t *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
		return func(t *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
			req.Header.Set("Authorization", "Bearer "+token(t, f))
			return guarded(f, req)
		}
	}
	return []signInDoor{
		{op: "auth_flow_create", method: "CreateAuthFlow", text: true, send: func(_ *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			f.a.LoginHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/login", nil))
			return rec
		}},
		{op: "auth_flow_take", method: "TakeAuthFlow", text: true, prepare: flow, send: callback},
		{op: "user_provision", method: "UpsertHumanUserByOIDCIdentity", text: true, prepare: flow, send: callback},
		{op: "session_create", method: "CreateSession", text: true, prepare: flow, send: callback},
		{op: "local_credential_lookup", method: "LocalCredentialByEmail", prepare: localUser, send: localLogin},
		{op: "totp_policy_user_lookup", method: "GetUser", prepare: func(t *testing.T, f *conflictFixture) {
			localUser(t, f)
			f.a.WithSettings(fakePolicy{p: domain.AuthPolicy{MinPasswordLen: 8, RequireTOTP: domain.TOTPAll}})
		}, send: localLogin},
		{op: "session_create", method: "CreateSession", prepare: localUser, send: localLogin},
		{op: "reset_password", method: "ResetPasswordWithToken", send: func(_ *testing.T, f *conflictFixture) *httptest.ResponseRecorder {
			rec := httptest.NewRecorder()
			f.a.ResetConfirmHandler(rec, jsonPost("/auth/local/reset/confirm",
				strings.NewReader(`{"token":"t","new_password":"`+password+`"}`)))
			return rec
		}},
		{op: "session_lookup", method: "SessionByToken", prepare: session, send: withCookie},
		{op: "principal_load", method: "GetUser", prepare: session, send: withCookie},
		{op: "principal_load", method: "ListMembershipsForUser", prepare: session, send: withCookie},
		{op: "token_lookup", method: "ApiTokenByHash", send: withBearer(func(*testing.T, *conflictFixture) string { return "cbx_token" })},
		{op: "jwt_principal", method: "UpsertMachineUserByOIDCIdentity", send: withBearer(func(t *testing.T, f *conflictFixture) string {
			f.mock.sub, f.mock.email, f.mock.name, f.mock.nn = "svc-sa", "", "", ""
			f.mock.extra = map[string]any{"azp": "svc"}
			return f.mock.mintIDToken(t)
		})},
	}
}

// TestSignInStoreConflictsAreNotServerErrors (iter-0232 round 7, the owner's rule for every route):
// at every place of this package where a store error reaches the response, a deadlock victim (40P01)
// is 503 {"error":"the request conflicted with another one; try again"} with Retry-After: 1 and one
// WARN api_deadlock naming the operation; a foreign key that met its row deleted meanwhile (23503) is
// 409 {"error":"a record the request refers to was deleted meanwhile; try again"} with one WARN
// api_reference_gone naming the operation and the constraint; any other store error stays 500 with
// the door's ERROR line. Neither the database's message nor its detail reaches the answer or the
// conflict's line. The identity provider's doors (/auth/login, /auth/callback) answer all three in
// plain text, the sentence alone, as every other refusal of theirs (iter-0232 round 8); the others
// in JSON, each with its Content-Type.
func TestSignInStoreConflictsAreNotServerErrors(t *testing.T) {
	for _, door := range signInDoors() {
		for kind, injected := range storeErrorKinds() {
			t.Run(door.op+"/"+door.method+"/"+kind, func(t *testing.T) {
				f := newConflictFixture(t)
				if door.prepare != nil {
					door.prepare(t, f)
				}
				f.fs.mu.Lock()
				f.fs.fail = map[string]error{door.method: injected}
				sessions := len(f.fs.sessions)
				f.fs.mu.Unlock()
				rec := door.send(t, f)
				logs := f.logs.String()
				body := strings.TrimSpace(rec.Body.String())
				ctype := rec.Header().Get("Content-Type")
				// A door's answer is in its own form: the identity provider's are plain text, the sentence
				// alone (iter-0232 round 8), the others JSON {"error": sentence}.
				form := func(sentence string) (string, string) {
					if door.text {
						return sentence, "text/plain; charset=utf-8"
					}
					return `{"error":"` + sentence + `"}`, "application/json"
				}
				switch kind {
				case "deadlock":
					want, wantType := form(DeadlockSentence)
					if rec.Code != http.StatusServiceUnavailable || body != want || ctype != wantType || rec.Header().Get("Retry-After") != "1" {
						t.Fatalf("answer = %d %s %s Retry-After %q, want 503 %s %s Retry-After \"1\"", rec.Code, ctype, body,
							rec.Header().Get("Retry-After"), wantType, want)
					}
					assertOneLine(t, logs, "level=WARN msg=api_deadlock op="+door.op+"\n")
				case "reference gone":
					want, wantType := form(ReferenceGoneSentence)
					if rec.Code != http.StatusConflict || body != want || ctype != wantType || rec.Header().Get("Retry-After") != "" {
						t.Fatalf("answer = %d %s %s Retry-After %q, want 409 %s %s and no Retry-After", rec.Code, ctype, body,
							rec.Header().Get("Retry-After"), wantType, want)
					}
					assertOneLine(t, logs, "level=WARN msg=api_reference_gone op="+door.op+" constraint=sessions_user_id_fkey\n")
				case "failure":
					want, wantType := form("internal error")
					if rec.Code != http.StatusInternalServerError || body != want || ctype != wantType {
						t.Fatalf("answer = %d %s %s, want 500 %s %s", rec.Code, ctype, body, wantType, want)
					}
					if !strings.Contains(logs, "level=ERROR msg="+door.op+"_failed ") {
						t.Fatalf("no ERROR %s_failed in the log:\n%s", door.op, logs)
					}
					return // the ERROR line of a real failure carries its text, as it always did
				}
				if strings.Contains(body, conflictSecret) || strings.Contains(logs, conflictSecret) {
					t.Fatalf("the database's text reached the answer or the log:\n%s\n%s", body, logs)
				}
				if strings.Contains(logs, "level=ERROR") {
					t.Fatalf("a conflict wrote an ERROR:\n%s", logs)
				}
				if len(f.fs.sessions) != sessions {
					t.Fatalf("a refused request changed the sessions: %d, before %d", len(f.fs.sessions), sessions)
				}
			})
		}
	}
}

// assertOneLine asserts that logs hold the conflict's line, want, exactly once, and its message
// nowhere else.
func assertOneLine(t *testing.T, logs, want string) {
	t.Helper()
	msg := strings.Fields(want)[1] // msg=api_…
	if strings.Count(logs, want) != 1 || strings.Count(logs, msg+" ") != 1 {
		t.Fatalf("the log does not hold %q exactly once:\n%s", want, logs)
	}
}

// internalErrorOutsideTheNet are the 500s of this package that answer no store error, so they need
// not go through storeFailed: a random token the operating system could not give, and a password the
// hash could not be computed for. Every other `internal error` of the package is storeFailed's.
var internalErrorOutsideTheNet = map[string]int{
	"LoginHandler":        2, // randToken for the state and the nonce
	"ResetConfirmHandler": 1, // HashPassword
}

// TestSignInStoreErrorsGoThroughTheNet holds the package to its one helper from the source: the text
// `internal error` is written only by storeconflict.go and at internalErrorOutsideTheNet's places, so
// a door added later that answers a store error 500 by hand fails here instead of skipping the net.
func TestSignInStoreErrorsGoThroughTheNet(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	seen := map[string]int{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "storeconflict.go" {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				if v, _ := strconv.Unquote(lit.Value); strings.Contains(v, "internal error") {
					seen[fn.Name.Name]++
					if _, allowed := internalErrorOutsideTheNet[fn.Name.Name]; !allowed {
						t.Errorf("%s: %s writes `internal error` by hand: answer a store error with storeFailed",
							fset.Position(lit.Pos()), fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	for fn, want := range internalErrorOutsideTheNet {
		if seen[fn] != want {
			t.Errorf("%s writes `internal error` %d times, internalErrorOutsideTheNet says %d", fn, seen[fn], want)
		}
	}
}
