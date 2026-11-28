package auth

// FR-046 / NFR-039 (func-field-bounds.md §3 D5; §5 I2, I5): a first sign-in whose OIDC subject
// cannot be stored is refused as a sign-in, on the interactive callback and on the client-credentials
// bearer path, over the REAL store in a database of its own; a user already stored under a longer
// subject still signs in; no log line holds the subject.

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/store"
)

type fbmLogs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *fbmLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *fbmLogs) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type fbmAuth struct {
	t    *testing.T
	ctx  context.Context
	st   *store.Store
	conn *pgx.Conn
	mock *mockOIDC
	a    *Authenticator
	refs *refusalLog
	logs *fbmLogs
	seq  int
}

func newFBMAuth(t *testing.T) *fbmAuth {
	t.Helper()
	return newFBMAuthOver(t, func() *mockOIDC { return newMockOIDC(t, "cerbix") })
}

// newFBMAuthOver is newFBMAuth over the IdP mock returns, made once the database gate has passed
// (FR-047 gives it an issuer of a chosen length).
func newFBMAuthOver(t *testing.T, mock func() *mockOIDC) *fbmAuth {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the FR-046 sign-in tests")
	}
	u, err := url.Parse(gate)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a postgres:// URL: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	adminConn, err := pgx.Connect(ctx, gate)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	// Registered before the stops below (D-0294), and before the drop's Cleanup, which runs first.
	t.Cleanup(func() { _ = adminConn.Close(context.Background()) })
	name := fmt.Sprintf("cerbix_test_auth_fbmachine_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := adminConn.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatalf("create database %s (requires CREATEDB): %v", name, err)
	}
	t.Cleanup(func() {
		dctx, dcancel := context.WithTimeout(context.Background(), time.Minute)
		defer dcancel()
		if _, err := adminConn.Exec(dctx, `DROP DATABASE IF EXISTS `+name+` WITH (FORCE)`); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
	})
	u.Path = "/" + name
	dsn := u.String()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(st.Close)
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	f := &fbmAuth{t: t, ctx: ctx, st: st, conn: conn, mock: mock(), refs: &refusalLog{}, logs: &fbmLogs{}}
	cfg := &config.Config{
		OIDC: config.OIDCConfig{
			Issuer: f.mock.issuer(), ClientID: f.mock.clientID, ClientSecret: "secret",
			RedirectURL: "http://cerbix.test/auth/callback", Scopes: []string{"openid", "email", "profile"},
			MachineClients: []string{"svc"},
		},
		Session: config.SessionConfig{CookieName: "cerbix_session", TTL: config.Duration(time.Hour), Secure: false},
	}
	logger := slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	a, err := New(ctx, cfg, st, logger)
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	if err := a.SyncOIDC(ctx); err != nil {
		t.Fatalf("sync oidc: %v", err)
	}
	a.WithMetrics(f.refs)
	f.a = a
	return f
}

// subjectOfBytes is a subject of exactly n bytes made of three-byte characters (and ASCII for the
// rest), so a limit counted in characters would let it through.
func subjectOfBytes(t *testing.T, n int) string {
	t.Helper()
	const three = "日本語文字列漢字仮名東京大阪京都"
	runes := []rune(three)
	var b strings.Builder
	for b.Len()+3 <= n {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(runes))))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteRune(runes[k.Int64()])
	}
	for b.Len() < n {
		k, err := rand.Int(rand.Reader, big.NewInt(26))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteByte(byte('a' + k.Int64()))
	}
	if b.Len() != n {
		t.Fatalf("subject has %d bytes, want %d", b.Len(), n)
	}
	return b.String()
}

// randomSubject is about n bytes of random text that does not compress (one- to four-byte
// characters).
func randomSubject(t *testing.T, n int) string {
	t.Helper()
	alphabet := []rune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789" +
		"абвгдеёжзийклмнопрстуфхцчшщъыьэюя" + "日本語文字列漢字仮名東京大阪京都" + "😀😃😄😁😆😅🤣😂🙂🙃😉😊😇🥰😍🤩")
	var b strings.Builder
	for b.Len() < n {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteRune(alphabet[k.Int64()])
	}
	return b.String()
}

func (f *fbmAuth) usersUnder(sub string) int {
	f.t.Helper()
	var n int
	if err := f.conn.QueryRow(f.ctx, `SELECT count(*) FROM users WHERE oidc_sub = $1`, sub).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// storeUser writes a user by SQL, past every door: a user provisioned before FR-046.
func (f *fbmAuth) storeUser(sub, kind string) {
	f.t.Helper()
	if _, err := f.conn.Exec(f.ctx, `INSERT INTO users (oidc_issuer, oidc_sub, email, display_name, kind)
		VALUES ($1, $2, $3, 'Old', $4)`, f.mock.issuer(), sub, fmt.Sprintf("old-%d@example.com", f.usersTotal()), kind); err != nil {
		f.t.Fatalf("store user: %v", err)
	}
}

func (f *fbmAuth) usersTotal() int {
	f.t.Helper()
	var n int
	if err := f.conn.QueryRow(f.ctx, `SELECT count(*) FROM users`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// callback runs an interactive sign-in for sub and returns the response.
func (f *fbmAuth) callback(sub string) *httptest.ResponseRecorder {
	f.t.Helper()
	f.seq++
	state, nonce := fmt.Sprintf("fbm-state-%d", f.seq), fmt.Sprintf("fbm-nonce-%d", f.seq)
	if err := f.st.CreateAuthFlow(f.ctx, store.AuthFlow{
		State: state, Nonce: nonce, PKCEVerifier: "verifier-123456789012345678901234567890123456789012",
		RedirectTo: "/", ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		f.t.Fatal(err)
	}
	f.mock.sub, f.mock.email, f.mock.name, f.mock.nn = sub, fmt.Sprintf("p%d@example.com", f.seq), "Person", nonce
	f.mock.extra = nil
	rec := httptest.NewRecorder()
	f.a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state="+state+"&code=abc", nil))
	return rec
}

// bearer presents a client-credentials token of the listed client for sub.
func (f *fbmAuth) bearer(sub string) int {
	f.t.Helper()
	f.mock.sub, f.mock.email, f.mock.name, f.mock.nn = sub, "", "", ""
	f.mock.extra = map[string]any{"azp": "svc"}
	token := f.mock.mintIDToken(f.t)
	h := f.a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// assertRefusedAsInvalidToken asserts exactly what the callback answers for a token it does not
// accept.
func assertRefusedAsInvalidToken(t *testing.T, label string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnauthorized || strings.TrimSpace(rec.Body.String()) != "invalid id token" {
		t.Fatalf("%s = %d %q, want 401 \"invalid id token\"", label, rec.Code, truncateBody(rec.Body.String()))
	}
	if c := rec.Result().Cookies(); len(c) != 0 {
		t.Fatalf("%s set a cookie", label)
	}
}

func truncateBody(s string) string {
	if len(s) > 200 {
		return s[:200] + "…"
	}
	return s
}

// assertNoSubjectLogged searches the captured logs for each subject (a distinctive slice of it is
// enough: a log line holding the subject holds the slice).
func (f *fbmAuth) assertNoSubjectLogged(subs ...string) {
	f.t.Helper()
	logs := f.logs.String()
	for _, s := range subs {
		probe := s
		if len(probe) > 48 {
			probe = probe[:48]
		}
		if strings.Contains(logs, probe) {
			f.t.Fatalf("a log line holds a subject of %d bytes", len(s))
		}
	}
}

// TestFR046FirstSignInSubjectBound pins I5 on the interactive callback.
func TestFR046FirstSignInSubjectBound(t *testing.T) {
	f := newFBMAuth(t)

	s255 := subjectOfBytes(t, 255)
	if rec := f.callback(s255); rec.Code != http.StatusFound {
		t.Fatalf("255-byte subject = %d %q, want 302", rec.Code, truncateBody(rec.Body.String()))
	}
	if n := f.usersUnder(s255); n != 1 {
		t.Fatalf("users under the 255-byte subject = %d, want 1", n)
	}

	s256 := subjectOfBytes(t, 256)
	before := f.usersTotal()
	assertRefusedAsInvalidToken(t, "256-byte subject", f.callback(s256))
	if n := f.usersTotal(); n != before {
		t.Fatalf("a refused sign-in wrote a user row: %d → %d", before, n)
	}

	s1000 := subjectOfBytes(t, 1000)
	f.storeUser(s1000, "human")
	if rec := f.callback(s1000); rec.Code != http.StatusFound {
		t.Fatalf("stored user with a 1,000-byte subject = %d %q, want 302", rec.Code, truncateBody(rec.Body.String()))
	}
	if n := f.usersUnder(s1000); n != 1 {
		t.Fatalf("users under the 1,000-byte subject = %d, want 1", n)
	}

	huge := randomSubject(t, 100000)
	before = f.usersTotal()
	assertRefusedAsInvalidToken(t, "100,000-byte subject", f.callback(huge))
	if n := f.usersTotal(); n != before {
		t.Fatalf("a refused sign-in wrote a user row: %d → %d", before, n)
	}
	f.assertNoSubjectLogged(s256, s1000, huge)
}

// TestFR046FirstBearerSubjectBound pins I5 on the client-credentials bearer path: a refusal with the
// reason subject_too_long and no subject in its log line.
func TestFR046FirstBearerSubjectBound(t *testing.T) {
	f := newFBMAuth(t)

	s255 := subjectOfBytes(t, 255)
	if code := f.bearer(s255); code != http.StatusNoContent {
		t.Fatalf("255-byte subject = %d, want 204", code)
	}
	if n := f.usersUnder(s255); n != 1 {
		t.Fatalf("machines under the 255-byte subject = %d, want 1", n)
	}

	s256 := subjectOfBytes(t, 256)
	before := f.usersTotal()
	if code := f.bearer(s256); code != http.StatusUnauthorized {
		t.Fatalf("256-byte subject = %d, want 401", code)
	}
	if got := f.refs.last(); got != "subject_too_long" {
		t.Fatalf("refusal reason = %q, want subject_too_long", got)
	}
	if n := f.usersTotal(); n != before {
		t.Fatalf("a refused bearer wrote a user row: %d → %d", before, n)
	}
	if !strings.Contains(f.logs.String(), "reason=subject_too_long") || !strings.Contains(f.logs.String(), `sub=""`) {
		t.Fatalf("the refusal is not logged with an empty subject:\n%s", truncateBody(f.logs.String()))
	}

	s1000 := subjectOfBytes(t, 1000)
	f.storeUser(s1000, "machine")
	if code := f.bearer(s1000); code != http.StatusNoContent {
		t.Fatalf("stored machine with a 1,000-byte subject = %d, want 204", code)
	}
	if n := f.usersUnder(s1000); n != 1 {
		t.Fatalf("machines under the 1,000-byte subject = %d, want 1", n)
	}

	huge := randomSubject(t, 100000)
	before = f.usersTotal()
	if code := f.bearer(huge); code != http.StatusUnauthorized {
		t.Fatalf("100,000-byte subject = %d, want 401", code)
	}
	if got := f.refs.last(); got != "subject_too_long" {
		t.Fatalf("refusal reason = %q, want subject_too_long", got)
	}
	if n := f.usersTotal(); n != before {
		t.Fatalf("a refused bearer wrote a user row: %d → %d", before, n)
	}
	f.assertNoSubjectLogged(s256, s1000, huge)
}
