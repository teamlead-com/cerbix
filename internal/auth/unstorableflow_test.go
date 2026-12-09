package auth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/store"
)

// flowStore is the fake store with the sign-in flow's two statements counted, refusing a text
// PostgreSQL's text cannot hold as the database does (SQLSTATE 22021): a value that reaches either
// was not checked at the door.
type flowStore struct {
	*fakeStore
	mu            sync.Mutex
	creates, take int
}

func pgRefusesText(v string) error {
	if strings.ContainsRune(v, 0) || !utf8.ValidString(v) {
		return errors.New(`ERROR: invalid byte sequence for encoding "UTF8" (SQLSTATE 22021)`)
	}
	return nil
}

func (s *flowStore) CreateAuthFlow(ctx context.Context, f store.AuthFlow) error {
	s.mu.Lock()
	s.creates++
	s.mu.Unlock()
	if err := pgRefusesText(f.RedirectTo); err != nil {
		return err
	}
	return s.fakeStore.CreateAuthFlow(ctx, f)
}

func (s *flowStore) TakeAuthFlow(ctx context.Context, state string) (store.AuthFlow, error) {
	s.mu.Lock()
	s.take++
	s.mu.Unlock()
	if err := pgRefusesText(state); err != nil {
		return store.AuthFlow{}, err
	}
	return s.fakeStore.TakeAuthFlow(ctx, state)
}

func (s *flowStore) counts() (creates, takes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.creates, s.take
}

// flowAuthenticator is an authenticator over fs against the mock provider, logging into logs.
func flowAuthenticator(t *testing.T, fs *flowStore, logs *bytes.Buffer) *Authenticator {
	t.Helper()
	mock := newMockOIDC(t, "cerbix")
	cfg := &config.Config{
		OIDC: config.OIDCConfig{Issuer: mock.server.URL, ClientID: mock.clientID, ClientSecret: "secret",
			RedirectURL: "http://cerbix.test/auth/callback", Scopes: []string{"openid", "email"}},
		Session: config.SessionConfig{CookieName: "cerbix_session", TTL: config.Duration(time.Hour)},
	}
	a, err := New(context.Background(), cfg, fs, slog.New(slog.NewTextHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.SyncOIDC(context.Background()); err != nil {
		t.Fatal(err)
	}
	return a
}

// iter-0232 round 5 (P1-2): a redirect of the sign-in's start with a NUL character or bytes that are
// not UTF-8 is reduced to "/", as one with a control character is, so the flow is stored and the
// browser sent to the provider. It was stored as sent: the database refused it, and the start
// answered 500 with ERROR auth_flow_create_failed.
func TestASignInRedirectThatCannotBeStoredIsTheRoot(t *testing.T) {
	for _, redirect := range []string{"/a\x00b", "/a\xffb", "/\xc3"} {
		t.Run(redirect, func(t *testing.T) {
			fs := &flowStore{fakeStore: newFakeStore()}
			var logs bytes.Buffer
			a := flowAuthenticator(t, fs, &logs)
			mux := http.NewServeMux()
			a.Routes(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/login?redirect="+url.QueryEscape(redirect), nil))
			if rec.Code != http.StatusFound {
				t.Fatalf("/auth/login?redirect=%q = %d %s, want 302 to the provider", redirect, rec.Code, strings.TrimSpace(rec.Body.String()))
			}
			loc, _ := url.Parse(rec.Header().Get("Location"))
			flow, ok := fs.flows[loc.Query().Get("state")]
			if !ok {
				t.Fatal("no flow stored for the state the provider was sent")
			}
			if flow.RedirectTo != "/" {
				t.Errorf("the flow's redirect = %q, want \"/\": a redirect that cannot be stored is the root, as one with a control character", flow.RedirectTo)
			}
			if strings.Contains(logs.String(), "level=ERROR") {
				t.Errorf("/auth/login logged an ERROR for a request value: %s", logs.String())
			}
		})
	}
}

// iter-0232 round 5 (P1-2): a callback whose state, code or error holds a NUL character or bytes that
// are not UTF-8 is 400 with the API's sentence for such a text, before the flow is looked up and with
// no ERROR. A state was looked up: the database refused it, and the callback answered 500 with ERROR
// auth_flow_take_failed.
func TestACallbackValueThatCannotBeStoredIsRefusedBeforeTheFlow(t *testing.T) {
	const sentence = "a text value contains a NUL character or is not valid UTF-8"
	for _, c := range []struct{ name, query string }{
		{"state with a NUL", "state=" + url.QueryEscape("s\x00t") + "&code=c"},
		{"state not UTF-8", "state=" + url.QueryEscape("s\xfft") + "&code=c"},
		{"code with a NUL", "state=s1&code=" + url.QueryEscape("c\x00d")},
		{"code not UTF-8", "state=s1&code=" + url.QueryEscape("c\xffd")},
		{"error with a NUL", "error=" + url.QueryEscape("access\x00denied")},
		{"error not UTF-8", "error=" + url.QueryEscape("access\xffdenied")},
	} {
		t.Run(c.name, func(t *testing.T) {
			fs := &flowStore{fakeStore: newFakeStore()}
			_ = fs.fakeStore.CreateAuthFlow(context.Background(), store.AuthFlow{State: "s1", Nonce: "n1",
				PKCEVerifier: "verifier-123456789012345678901234567890123456789012", RedirectTo: "/",
				ExpiresAt: time.Now().Add(time.Minute)})
			var logs bytes.Buffer
			a := flowAuthenticator(t, fs, &logs)
			mux := http.NewServeMux()
			a.Routes(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?"+c.query, nil))
			if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusBadRequest || got != sentence {
				t.Errorf("/auth/callback?%s = %d %q, want 400 %q", c.query, rec.Code, got, sentence)
			}
			if _, takes := fs.counts(); takes != 0 {
				t.Errorf("/auth/callback?%s looked the flow up %d time(s): the value is refused before the database is asked", c.query, takes)
			}
			if _, ok := fs.flows["s1"]; !ok {
				t.Errorf("/auth/callback?%s spent the pending flow", c.query)
			}
			if strings.Contains(logs.String(), "level=ERROR") {
				t.Errorf("/auth/callback logged an ERROR for a request value: %s", logs.String())
			}
		})
	}
}
