package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/teamlead-com/cerbix/internal/authz"
	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/store"
)

// refusalLog records RecordOIDCBearerRefused calls (the metric sink).
type refusalLog struct {
	mu      sync.Mutex
	reasons []string
}

func (r *refusalLog) RecordOIDCBearerRefused(reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reasons = append(r.reasons, reason)
}

func (r *refusalLog) last() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.reasons) == 0 {
		return ""
	}
	return r.reasons[len(r.reasons)-1]
}

// bearerFixture is an authenticator over the mock IdP with machine clients listed, its refusal
// sink, and a captured log.
type bearerFixture struct {
	fs   *fakeStore
	mock *mockOIDC
	a    *Authenticator
	refs *refusalLog
	logs *bytes.Buffer
}

func newBearerFixture(t *testing.T, machineClients ...string) *bearerFixture {
	t.Helper()
	f := &bearerFixture{fs: newFakeStore(), mock: newMockOIDC(t, "cerbix"), refs: &refusalLog{}, logs: &bytes.Buffer{}}
	f.a = testAuthenticatorWith(t, f.fs, f.mock, func(c *config.Config) { c.OIDC.MachineClients = machineClients })
	f.a.logger = slog.New(slog.NewTextHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	f.a.WithMetrics(f.refs)
	return f
}

// mint signs a token for sub with the given extra claims (no email, no nonce unless given).
func (f *bearerFixture) mint(t *testing.T, sub string, extra map[string]any) string {
	t.Helper()
	f.mock.sub, f.mock.email, f.mock.name, f.mock.nn = sub, "", "", ""
	f.mock.extra = extra
	return f.mock.mintIDToken(t)
}

// call presents token as a bearer and returns the status and the principal the handler saw.
func (f *bearerFixture) call(token string) (int, authz.Principal) {
	var got authz.Principal
	h := f.a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = PrincipalFrom(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, got
}

func (f *bearerFixture) users() map[string]domain.User {
	f.fs.mu.Lock()
	defer f.fs.mu.Unlock()
	out := make(map[string]domain.User, len(f.fs.usersBySub))
	for k, v := range f.fs.usersBySub {
		out[k] = v
	}
	return out
}

// expectRefused asserts a 401 with the given reason, and that no user row changed.
func (f *bearerFixture) expectRefused(t *testing.T, token, reason string) {
	t.Helper()
	before := f.users()
	code, _ := f.call(token)
	if code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401 (%s)", code, reason)
	}
	if got := f.refs.last(); got != reason {
		t.Fatalf("refusal reason = %q, want %q", got, reason)
	}
	if after := f.users(); !reflect.DeepEqual(before, after) {
		t.Fatalf("a refused bearer changed users:\nbefore %+v\nafter  %+v", before, after)
	}
}

// sec-hardening-2 H-1: the client-credentials bearer path accepts only listed machine clients.

// testAuthenticatorWith is testAuthenticator with a hook to adjust the bootstrap config first.
func testAuthenticatorWith(t *testing.T, fs *fakeStore, mock *mockOIDC, adjust func(*config.Config)) *Authenticator {
	t.Helper()
	cfg := &config.Config{
		OIDC: config.OIDCConfig{
			Issuer:       mock.server.URL,
			ClientID:     mock.clientID,
			ClientSecret: "secret",
			RedirectURL:  "http://cerbix.test/auth/callback",
			Scopes:       []string{"openid", "email", "profile"},
		},
		Session: config.SessionConfig{CookieName: "cerbix_session", TTL: config.Duration(time.Hour), Secure: false},
	}
	if adjust != nil {
		adjust(cfg)
	}
	a, err := New(context.Background(), cfg, fs, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	if err := a.SyncOIDC(context.Background()); err != nil {
		t.Fatalf("sync oidc: %v", err)
	}
	return a
}

func runtimeMachineClients(a *Authenticator) string {
	rt := a.rt()
	if rt == nil {
		return "<inactive>"
	}
	var ids []string
	for id := range rt.machineClients {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return strings.Join(ids, ",")
}

// TestResolveEffectiveMachineClients: the YAML list is the bootstrap; a saved DB override replaces
// it entirely (resolveEffective), like every other OIDC field.
func TestResolveEffectiveMachineClients(t *testing.T) {
	fs := newFakeStore()
	mock := newMockOIDC(t, "cerbix")
	a := testAuthenticatorWith(t, fs, mock, func(c *config.Config) {
		c.OIDC.MachineClients = []string{" yaml-svc ", "cerbix"} // the own id is dropped defensively
	})
	if got := runtimeMachineClients(a); got != "yaml-svc" {
		t.Fatalf("YAML bootstrap: runtime machine clients %q, want yaml-svc", got)
	}
	fs.oidc = &domain.OIDCSettings{Enabled: true, Issuer: mock.server.URL, ClientID: "cerbix",
		RedirectURL: "http://cerbix.test/auth/callback", MachineClients: []string{"db-svc"}}
	if err := a.SyncOIDC(context.Background()); err != nil {
		t.Fatalf("resync: %v", err)
	}
	if got := runtimeMachineClients(a); got != "db-svc" {
		t.Fatalf("DB override: runtime machine clients %q, want db-svc only", got)
	}
}

// The finding itself: a token another application obtained for a human authenticates as nobody.
func TestBearerForeignClientWithHumanSubIs401(t *testing.T) {
	f := newBearerFixture(t, "svc")
	if _, err := f.fs.upsertHuman(context.Background(), f.mock.server.URL, "human-1", "h@x.com", "H"); err != nil {
		t.Fatalf("human: %v", err)
	}
	f.expectRefused(t, f.mint(t, "human-1", map[string]any{"azp": "other-app"}), "client_not_listed")
	logs := f.logs.String()
	for _, want := range []string{"oidc_bearer_refused", "reason=client_not_listed", "client_claim=azp", "client=other-app"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("refusal log lacks %q:\n%s", want, logs)
		}
	}
}

func TestBearerOwnInteractiveTokenIs401(t *testing.T) {
	f := newBearerFixture(t, "svc")
	if _, err := f.fs.upsertHuman(context.Background(), f.mock.server.URL, "human-1", "h@x.com", "H"); err != nil {
		t.Fatalf("human: %v", err)
	}
	f.mock.sub, f.mock.nn, f.mock.extra = "human-1", "n-1", map[string]any{"azp": "cerbix"}
	f.expectRefused(t, f.mock.mintIDToken(t), "client_not_listed")
}

func TestBearerListedClientAuthenticates(t *testing.T) {
	f := newBearerFixture(t, "svc")
	code, p := f.call(f.mint(t, "svc-sa", map[string]any{"azp": "svc"}))
	if code != http.StatusNoContent || !p.ViaToken || p.UserID == "" {
		t.Fatalf("listed client: code %d principal %+v", code, p)
	}
	if u := f.users()["svc-sa"]; u.Kind != domain.UserKindMachine || u.Email != "svc-sa@clients" {
		t.Fatalf("provisioned %+v, want a machine with the synthetic address", u)
	}
}

func TestBearerEmptyListIs401(t *testing.T) {
	f := newBearerFixture(t)
	f.expectRefused(t, f.mint(t, "svc-sa", map[string]any{"azp": "svc"}), "machine_clients_empty")
}

func TestBearerInvalidTokenCounted(t *testing.T) {
	f := newBearerFixture(t, "svc")
	f.expectRefused(t, "not.a.valid.jwt", "invalid_token")
}

func TestBearerDelegatedMarkersRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sub    string
		nonce  string
		extra  map[string]any
		reason string
	}{
		{"nonce", "svc", "n-1", map[string]any{"azp": "svc"}, "delegated_nonce"},
		{"sid", "svc", "", map[string]any{"azp": "svc", "sid": "session-1"}, "delegated_sid"},
		{"okta cid != sub", "user-1", "", map[string]any{"cid": "svc"}, "delegated_cid_sub"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBearerFixture(t, "svc")
			f.mock.sub, f.mock.email, f.mock.nn, f.mock.extra = tc.sub, "", tc.nonce, tc.extra
			f.expectRefused(t, f.mock.mintIDToken(t), tc.reason)
		})
	}
}

func TestBearerOktaAndEntraShapes(t *testing.T) {
	for name, tc := range map[string]struct {
		sub   string
		extra map[string]any
	}{
		"okta cid == sub": {"svc", map[string]any{"cid": "svc"}},
		"entra v1 appid":  {"0f1e-sp", map[string]any{"appid": "svc"}},
		"client_id":       {"svc-sa", map[string]any{"client_id": "svc"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newBearerFixture(t, "svc")
			if code, p := f.call(f.mint(t, tc.sub, tc.extra)); code != http.StatusNoContent || !p.ViaToken {
				t.Fatalf("code %d principal %+v (refusal %q)", code, p, f.refs.last())
			}
		})
	}
}

func TestBearerClientClaimsDisagree(t *testing.T) {
	f := newBearerFixture(t, "svc")
	f.expectRefused(t, f.mint(t, "svc-sa", map[string]any{"azp": "svc", "client_id": "other"}), "client_claims_disagree")
	if code, _ := f.call(f.mint(t, "svc-sa", map[string]any{"azp": "svc", "client_id": "svc"})); code != http.StatusNoContent {
		t.Fatalf("agreeing claims: code %d (refusal %q)", code, f.refs.last())
	}
}

func TestBearerClientClaimMissing(t *testing.T) {
	f := newBearerFixture(t, "svc")
	f.expectRefused(t, f.mint(t, "svc-sa", nil), "client_claim_missing")
}

// Review Focus 1: a claim of the wrong JSON type fails closed, never 500 and never accepted.
func TestBearerNonStringClaimIs401(t *testing.T) {
	f := newBearerFixture(t, "svc")
	f.expectRefused(t, f.mint(t, "svc-sa", map[string]any{"azp": []string{"svc"}}), "invalid_claims")
	f.expectRefused(t, f.mint(t, "svc-sa", map[string]any{"azp": "svc", "sid": 42}), "invalid_claims")
}

// Rule 6: the email allowlist is an interactive-login rule; a machine token carries no verified email.
func TestBearerIgnoresEmailAllowlist(t *testing.T) {
	f := newBearerFixture(t, "svc")
	f.a.WithSettings(fakePolicy{p: domain.AuthPolicy{AllowedEmailDomains: []string{"x.com"}}})
	if code, _ := f.call(f.mint(t, "svc-sa", map[string]any{"azp": "svc"})); code != http.StatusNoContent {
		t.Fatalf("machine token under an email allowlist: code %d (refusal %q)", code, f.refs.last())
	}
}

func TestBearerAgainstHumanRowIs401(t *testing.T) {
	f := newBearerFixture(t, "svc")
	if _, err := f.fs.upsertHuman(context.Background(), f.mock.server.URL, "h-2", "h2@x.com", "H2"); err != nil {
		t.Fatalf("human: %v", err)
	}
	f.expectRefused(t, f.mint(t, "h-2", map[string]any{"azp": "svc"}), "subject_is_human")
}

// Review of iter-0209 (S1: no machine is a global admin): even a machine row whose flag was set
// outside the API — by hand, or by a path that bypassed the PATCH refusal — yields a principal
// without instance-wide rights.
func TestBearerPrincipalNeverGlobalAdmin(t *testing.T) {
	f := newBearerFixture(t, "svc")
	token := f.mint(t, "svc-sa", map[string]any{"azp": "svc"})
	if code, _ := f.call(token); code != http.StatusNoContent {
		t.Fatalf("first call: %d", code)
	}
	u := f.users()["svc-sa"]
	if err := f.fs.SetGlobalAdmin(context.Background(), u.ID, true); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	code, p := f.call(token)
	if code != http.StatusNoContent || p.IsGlobalAdmin {
		t.Fatalf("machine principal: code %d, IsGlobalAdmin %v; want 204 without global admin", code, p.IsGlobalAdmin)
	}
}

// The kind that decides must be read no earlier than the memberships: a sign-in that flips the
// machine to human between the two reads must not yield a principal carrying the grants.
func TestBearerKindReadAfterMemberships(t *testing.T) {
	f := newBearerFixture(t, "svc")
	token := f.mint(t, "svc-sa", map[string]any{"azp": "svc"})
	if code, _ := f.call(token); code != http.StatusNoContent {
		t.Fatalf("first call: %d", code)
	}
	u := f.users()["svc-sa"]
	f.fs.memberships[u.ID] = []domain.Membership{{UserID: u.ID, OrgID: "o1", Role: domain.RoleOrgAdmin}}
	var once sync.Once
	f.fs.afterListMemberships = func(string) {
		once.Do(func() {
			_, _, _ = f.fs.UpsertHumanUserByOIDCIdentity(context.Background(), f.mock.server.URL, "svc-sa", "p@x.com", "P")
		})
	}
	code, p := f.call(token)
	if code != http.StatusUnauthorized || len(p.Memberships) != 0 {
		t.Fatalf("flip between reads: code %d principal %+v, want 401", code, p)
	}
	if got := f.refs.last(); got != "subject_is_human" {
		t.Fatalf("reason %q, want subject_is_human", got)
	}
}

// A machine row a person signs in to: the flip is logged, and the bootstrap-admin rule re-grants
// global admin only on a verified bootstrap email.
func TestCallbackFlipLogsAndRegrantsBootstrapOnlyIfVerified(t *testing.T) {
	for _, verified := range []bool{true, false} {
		fs := newFakeStore()
		mock := newMockOIDC(t, "cerbix")
		a := testAuthenticator(t, fs, mock, "admin@x.com")
		var logs bytes.Buffer
		a.logger = slog.New(slog.NewTextHandler(&logs, nil))
		m, err := fs.UpsertMachineUserByOIDCIdentity(context.Background(), mock.server.URL, "kc-flip", "kc-flip@clients", "svc")
		if err != nil {
			t.Fatalf("machine: %v", err)
		}
		// Real state on the machine row — a grant and the global-admin flag — so the fake itself
		// computes the flip the callback reports.
		if err := fs.SetGlobalAdmin(context.Background(), m.ID, true); err != nil {
			t.Fatalf("fixture admin: %v", err)
		}
		fs.memberships[m.ID] = []domain.Membership{{UserID: m.ID, OrgID: "o1", Role: domain.RoleOrgAdmin}}
		_ = fs.CreateAuthFlow(context.Background(), store.AuthFlow{
			State: "s1", Nonce: "n1", PKCEVerifier: "verifier-123456789012345678901234567890123456789012",
			RedirectTo: "/", ExpiresAt: time.Now().Add(time.Minute),
		})
		mock.sub, mock.email, mock.name, mock.nn, mock.emailVerified = "kc-flip", "admin@x.com", "Admin", "n1", verified
		rec := httptest.NewRecorder()
		a.CallbackHandler(rec, httptest.NewRequest(http.MethodGet, "/auth/callback?state=s1&code=abc", nil))
		if rec.Code != http.StatusFound {
			t.Fatalf("verified=%v: callback %d %s", verified, rec.Code, rec.Body.String())
		}
		u := fs.usersBySub["kc-flip"]
		if u.Kind != domain.UserKindHuman || u.IsGlobalAdmin != verified {
			t.Fatalf("verified=%v: user %+v", verified, u)
		}
		if n := len(fs.memberships[m.ID]); n != 0 {
			t.Fatalf("verified=%v: %d machine grants survived the flip", verified, n)
		}
		for _, want := range []string{"oidc_machine_became_human", "revoked_memberships=1", "was_global_admin=true"} {
			if !strings.Contains(logs.String(), want) {
				t.Fatalf("verified=%v: log lacks %q:\n%s", verified, want, logs.String())
			}
		}
	}
}

// tooLongStore is the fake store with the machine upsert refusing as the real store does for an
// identity that cannot be stored (FR-046 D5 / FR-047 D5).
type tooLongStore struct {
	*fakeStore
	err error
}

func (s tooLongStore) UpsertMachineUserByOIDCIdentity(context.Context, string, string, string, string) (domain.User, error) {
	return domain.User{}, s.err
}

// lastRefusalLine decodes the last oidc_bearer_refused line of a JSON log.
func lastRefusalLine(t *testing.T, logs *bytes.Buffer) map[string]any {
	t.Helper()
	var last map[string]any
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		if m["msg"] == "oidc_bearer_refused" {
			last = m
		}
	}
	if last == nil {
		t.Fatal("no oidc_bearer_refused line was logged")
	}
	return last
}

// assertLoggedCut asserts the field holds orig cut to at most 255 bytes at a character boundary,
// and that bytesKey carries orig's length exactly when it was cut.
func assertLoggedCut(t *testing.T, line map[string]any, key, bytesKey, orig string) {
	t.Helper()
	got, _ := line[key].(string)
	if len(got) > 255 || !utf8.ValidString(got) || !strings.HasPrefix(orig, got) {
		t.Fatalf("%s: logged %d bytes (valid UTF-8 %v, a prefix of the value %v), want at most 255 bytes of whole characters",
			key, len(got), utf8.ValidString(got), strings.HasPrefix(orig, got))
	}
	n, present := line[bytesKey]
	if len(orig) <= 255 {
		if got != orig || present {
			t.Fatalf("%s: a value of %d bytes is logged as %d bytes with %s=%v, want it whole and no %s", key, len(orig), len(got), bytesKey, n, bytesKey)
		}
		return
	}
	if _, next := utf8.DecodeRuneInString(orig[len(got):]); len(got)+next <= 255 {
		t.Fatalf("%s: logged %d bytes of %d, want the longest whole-character prefix within 255", key, len(got), len(orig))
	}
	if f, ok := n.(float64); !ok || int(f) != len(orig) {
		t.Fatalf("%s = %v, want %d (the original length in bytes)", bytesKey, n, len(orig))
	}
}

// The bearer refusals that log a subject or a client log at most 255 bytes of each, cut at a
// character boundary; a cut value carries its original length (sub_bytes, client_bytes). The two
// too_long refusals still log an empty subject. Answers and the counter are unchanged.
func TestBearerRefusalLogCutsSubjectAndClient(t *testing.T) {
	// "€" is 3 bytes: with 253 (subject) and 254 (client) ASCII bytes before it, byte 255 falls
	// inside a character.
	longSub := strings.Repeat("s", 253) + strings.Repeat("€", 400)
	longClient := strings.Repeat("c", 254) + strings.Repeat("€", 400)

	t.Run("invalid_claims", func(t *testing.T) {
		f := newBearerFixture(t, "svc")
		f.a.logger = slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		f.expectRefused(t, f.mint(t, longSub, map[string]any{"azp": 7}), "invalid_claims")
		line := lastRefusalLine(t, f.logs)
		assertLoggedCut(t, line, "sub", "sub_bytes", longSub)
		assertLoggedCut(t, line, "client", "client_bytes", "")
	})
	t.Run("client_not_listed", func(t *testing.T) {
		f := newBearerFixture(t, "svc")
		f.a.logger = slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		f.expectRefused(t, f.mint(t, longSub, map[string]any{"azp": longClient}), "client_not_listed")
		line := lastRefusalLine(t, f.logs)
		assertLoggedCut(t, line, "sub", "sub_bytes", longSub)
		assertLoggedCut(t, line, "client", "client_bytes", longClient)
	})
	t.Run("delegated_sid", func(t *testing.T) {
		f := newBearerFixture(t, "svc")
		f.a.logger = slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		f.expectRefused(t, f.mint(t, longSub, map[string]any{"azp": "svc", "sid": "s-1"}), "delegated_sid")
		line := lastRefusalLine(t, f.logs)
		assertLoggedCut(t, line, "sub", "sub_bytes", longSub)
		assertLoggedCut(t, line, "client", "client_bytes", "svc")
	})
	t.Run("subject_is_human", func(t *testing.T) {
		f := newBearerFixture(t, "svc")
		f.a.logger = slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		if _, err := f.fs.upsertHuman(context.Background(), f.mock.server.URL, longSub, "h@x.com", "H"); err != nil {
			t.Fatalf("human: %v", err)
		}
		f.expectRefused(t, f.mint(t, longSub, map[string]any{"azp": "svc"}), "subject_is_human")
		line := lastRefusalLine(t, f.logs)
		assertLoggedCut(t, line, "sub", "sub_bytes", longSub)
		assertLoggedCut(t, line, "client", "client_bytes", "svc")
	})
	t.Run("short values are whole", func(t *testing.T) {
		f := newBearerFixture(t, "svc")
		f.a.logger = slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		sub255 := strings.Repeat("s", 252) + "€" // exactly 255 bytes: not cut
		f.expectRefused(t, f.mint(t, sub255, map[string]any{"azp": "other-app"}), "client_not_listed")
		line := lastRefusalLine(t, f.logs)
		assertLoggedCut(t, line, "sub", "sub_bytes", sub255)
		assertLoggedCut(t, line, "client", "client_bytes", "other-app")
	})
	for reason, err := range map[string]error{
		"subject_too_long":  store.ErrOIDCSubjectTooLong,
		"identity_too_long": store.ErrOIDCIdentityTooLong,
	} {
		t.Run(reason, func(t *testing.T) {
			f := newBearerFixture(t, "svc")
			f.a.logger = slog.New(slog.NewJSONHandler(f.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			f.a.store = tooLongStore{fakeStore: f.fs, err: err}
			f.expectRefused(t, f.mint(t, longSub, map[string]any{"azp": "svc"}), reason)
			line := lastRefusalLine(t, f.logs)
			if sub, ok := line["sub"].(string); !ok || sub != "" {
				t.Fatalf("%s: sub = %v, want an empty subject", reason, line["sub"])
			}
			if n, present := line["sub_bytes"]; present {
				t.Fatalf("%s: sub_bytes = %v, want none", reason, n)
			}
			assertLoggedCut(t, line, "client", "client_bytes", "svc")
		})
	}
}
