package auth

// FR-047 / NFR-040 (func-channel-config-bounds.md §3 D5; §5 I12): each activation of OIDC under an
// effective issuer over domain.OIDCIssuerMaxBytes logs one warning, `oidc_issuer_too_long`, with the
// issuer's length and the limit and nothing else; nothing refuses the activation.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"math/big"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/config"
	"github.com/teamlead-com/cerbix/internal/domain"
)

// fcoUnreserved is what a URL path holds unescaped (RFC 3986): random text over it does not compress.
const fcoUnreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// fcoRandom is exactly n random bytes of fcoUnreserved.
func fcoRandom(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	for i := range b {
		k, err := rand.Int(rand.Reader, big.NewInt(int64(len(fcoUnreserved))))
		if err != nil {
			t.Fatal(err)
		}
		b[i] = fcoUnreserved[k.Int64()]
	}
	return string(b)
}

// newMockOIDCWithIssuerBytes is the IdP mock under an issuer of exactly n bytes: its URL, then a
// path of random, incompressible text.
func newMockOIDCWithIssuerBytes(t *testing.T, clientID string, n int) *mockOIDC {
	t.Helper()
	m := newMockOIDC(t, clientID)
	pad := n - len(m.server.URL) - 1
	if pad < 1 {
		t.Fatalf("an issuer of %d bytes is shorter than the mock's URL", n)
	}
	m.issuerPath = "/" + fcoRandom(t, pad)
	if got := len(m.issuer()); got != n {
		t.Fatalf("issuer has %d bytes, want %d", got, n)
	}
	return m
}

type fcoJSONLogs struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *fcoJSONLogs) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// lines decodes every JSON log line with the message msg.
func (l *fcoJSONLogs) lines(t *testing.T, msg string) []map[string]any {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(l.b.String()), "\n") {
		if raw == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			t.Fatalf("log line is not JSON: %v", err)
		}
		if rec["msg"] == msg {
			out = append(out, rec)
		}
	}
	return out
}

// fcoWarnAuth is an authenticator over fs whose configuration file names fileIssuer, logging JSON.
func fcoWarnAuth(t *testing.T, fs *fakeStore, fileIssuer string) (*Authenticator, *fcoJSONLogs) {
	t.Helper()
	logs := &fcoJSONLogs{}
	cfg := &config.Config{
		OIDC: config.OIDCConfig{
			Issuer: fileIssuer, ClientID: "cerbix", ClientSecret: "secret",
			RedirectURL: "http://cerbix.test/auth/callback", Scopes: []string{"openid", "email", "profile"},
		},
		Session: config.SessionConfig{CookieName: "cerbix_session", TTL: config.Duration(time.Hour), Secure: false},
	}
	a, err := New(context.Background(), cfg, fs, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	return a, logs
}

// assertIssuerWarnings asserts the number of `oidc_issuer_too_long` lines, and that each is a
// warning with exactly the fields issuer_bytes (= issuerBytes) and max_bytes (= the limit).
func assertIssuerWarnings(t *testing.T, logs *fcoJSONLogs, want, issuerBytes int) {
	t.Helper()
	got := logs.lines(t, "oidc_issuer_too_long")
	if len(got) != want {
		t.Fatalf("oidc_issuer_too_long logged %d times, want %d", len(got), want)
	}
	for _, rec := range got {
		var keys []string
		for k := range rec {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "issuer_bytes,level,max_bytes,msg,time" {
			t.Fatalf("oidc_issuer_too_long has the fields %v, want issuer_bytes and max_bytes only", keys)
		}
		if rec["level"] != "WARN" || rec["issuer_bytes"] != float64(issuerBytes) || rec["max_bytes"] != float64(domain.OIDCIssuerMaxBytes) {
			t.Fatalf("oidc_issuer_too_long = %v, want WARN, issuer_bytes %d, max_bytes %d", rec, issuerBytes, domain.OIDCIssuerMaxBytes)
		}
	}
}

// syncTwice activates OIDC twice, as a start and a save do, and asserts both activations happened.
func syncTwice(t *testing.T, a *Authenticator, logs *fcoJSONLogs) {
	t.Helper()
	for i := 0; i < 2; i++ {
		if err := a.SyncOIDC(context.Background()); err != nil {
			t.Fatalf("sync %d: %v", i+1, err)
		}
		if !a.OIDCActive() {
			t.Fatalf("sync %d did not activate OIDC", i+1)
		}
	}
	if n := len(logs.lines(t, "oidc_active")); n != 2 {
		t.Fatalf("oidc_active logged %d times, want 2", n)
	}
}

// TestFR047IssuerWarningFromTheFile pins I12 for an issuer of the configuration file: once per
// activation at 1,025 bytes, never at 1,024.
func TestFR047IssuerWarningFromTheFile(t *testing.T) {
	for _, tc := range []struct{ bytes, warnings int }{{domain.OIDCIssuerMaxBytes + 1, 2}, {domain.OIDCIssuerMaxBytes, 0}} {
		mock := newMockOIDCWithIssuerBytes(t, "cerbix", tc.bytes)
		a, logs := fcoWarnAuth(t, newFakeStore(), mock.issuer())
		syncTwice(t, a, logs)
		assertIssuerWarnings(t, logs, tc.warnings, tc.bytes)
	}
}

// TestFR047IssuerWarningFromTheSettingsRow pins I12 for an issuer of a settings row saved before
// FR-046 (the file names an ordinary one): once per activation at 1,025 bytes, never at 1,024.
func TestFR047IssuerWarningFromTheSettingsRow(t *testing.T) {
	for _, tc := range []struct{ bytes, warnings int }{{domain.OIDCIssuerMaxBytes + 1, 2}, {domain.OIDCIssuerMaxBytes, 0}} {
		fileIdP := newMockOIDC(t, "cerbix")
		mock := newMockOIDCWithIssuerBytes(t, "cerbix", tc.bytes)
		fs := newFakeStore()
		fs.oidc = &domain.OIDCSettings{Enabled: true, Issuer: mock.issuer(), ClientID: "cerbix", ClientSecret: "secret",
			RedirectURL: "http://cerbix.test/auth/callback"}
		a, logs := fcoWarnAuth(t, fs, fileIdP.server.URL)
		syncTwice(t, a, logs)
		assertIssuerWarnings(t, logs, tc.warnings, tc.bytes)
	}
}

// TestFR047NoIssuerWarningWhenOIDCIsOff pins I12's exception: a settings row that turns OIDC off
// holds a 1,025-byte issuer and nothing warns. A provider that cannot be built under such an issuer
// activates nothing and does not warn either.
func TestFR047NoIssuerWarningWhenOIDCIsOff(t *testing.T) {
	mock := newMockOIDCWithIssuerBytes(t, "cerbix", domain.OIDCIssuerMaxBytes+1)
	fs := newFakeStore()
	fs.oidc = &domain.OIDCSettings{Enabled: false, Issuer: mock.issuer(), ClientID: "cerbix", ClientSecret: "secret",
		RedirectURL: "http://cerbix.test/auth/callback"}
	a, logs := fcoWarnAuth(t, fs, mock.issuer())
	if err := a.SyncOIDC(context.Background()); err != nil || a.OIDCActive() {
		t.Fatalf("sync with OIDC off: err %v, active %v", err, a.OIDCActive())
	}
	if n := len(logs.lines(t, "oidc_inactive")); n != 1 {
		t.Fatalf("oidc_inactive logged %d times, want 1", n)
	}
	assertIssuerWarnings(t, logs, 0, 0)

	// The same length under a path the IdP does not serve: discovery fails, nothing is activated.
	broken := mock.server.URL + "/" + fcoRandom(t, domain.OIDCIssuerMaxBytes-len(mock.server.URL))
	fs.oidc = &domain.OIDCSettings{Enabled: true, Issuer: broken, ClientID: "cerbix", ClientSecret: "secret",
		RedirectURL: "http://cerbix.test/auth/callback"}
	if err := a.SyncOIDC(context.Background()); err == nil || a.OIDCActive() {
		t.Fatalf("sync under an issuer the IdP does not serve: err %v, active %v", err, a.OIDCActive())
	}
	assertIssuerWarnings(t, logs, 0, 0)
}
