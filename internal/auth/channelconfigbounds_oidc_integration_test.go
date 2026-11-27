package auth

// FR-047 / NFR-040 (func-channel-config-bounds.md §3 D5; §5 I9): an identity whose entry does not
// fit the index of (oidc_issuer, oidc_sub) is a refused sign-in — 401 on the interactive callback
// and on the client-credentials bearer path, never 500 — over the REAL store in a database of its
// own, with an IdP whose issuer is long. Nothing is written; the log line names the reason and not
// the subject; cerbix_oidc_bearer_refused_total{reason="identity_too_long"} counts the bearer path
// only.
//
// The sizes are those of the store's test (internal/store/channelconfigbounds_oidc_internal_test.go),
// measured on PostgreSQL 16 with incompressible text — PostgreSQL compresses an index entry before
// it judges its size, so a repeated character would fit: under an issuer of 2,500 random bytes the
// longest subject that fits is 188 bytes, so 36 fit and 250 (under FR-046's 255) do not; under
// 3,000 bytes no subject fits.

import (
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/metrics"
)

const (
	fcoHugeIssuerBytes    = 3000
	fcoBetweenIssuerBytes = 2500
	fcoShortSubjectBytes  = 36
	fcoLongSubjectBytes   = 250
)

// fcoTee hands each bearer refusal to the test's log and to a real metrics registry.
type fcoTee struct {
	log *refusalLog
	reg *metrics.Registry
}

func (t fcoTee) RecordOIDCBearerRefused(reason string) {
	t.log.RecordOIDCBearerRefused(reason)
	t.reg.RecordOIDCBearerRefused(reason)
}

type fcoAuth struct {
	*fbmAuth
	reg *metrics.Registry
}

// newFCOAuth is the FR-046 sign-in fixture (a database of its own, the real store) under an IdP
// whose issuer has exactly issuerBytes bytes, with a real metrics registry on the bearer path.
func newFCOAuth(t *testing.T, issuerBytes int) *fcoAuth {
	t.Helper()
	f := newFBMAuthOver(t, func() *mockOIDC { return newMockOIDCWithIssuerBytes(t, "cerbix", issuerBytes) })
	reg := metrics.New(buildinfo.Info{}, "api")
	f.a.WithMetrics(fcoTee{log: f.refs, reg: reg})
	return &fcoAuth{fbmAuth: f, reg: reg}
}

// identityRefusals is the value of cerbix_oidc_bearer_refused_total{reason="identity_too_long"},
// 0 when the series is absent.
func (f *fcoAuth) identityRefusals() int {
	f.t.Helper()
	var out strings.Builder
	f.reg.WritePrometheus(&out)
	const series = `cerbix_oidc_bearer_refused_total{reason="identity_too_long"} `
	for _, line := range strings.Split(out.String(), "\n") {
		if v, ok := strings.CutPrefix(line, series); ok {
			n, err := strconv.Atoi(v)
			if err != nil {
				f.t.Fatalf("unexpected counter line %q", line)
			}
			return n
		}
	}
	return 0
}

// storeLegacyUser writes a user provisioned before the issuer column existed: no issuer, this
// subject. It returns the row as JSON.
func (f *fcoAuth) storeLegacyUser(sub, kind string) string {
	f.t.Helper()
	if _, err := f.conn.Exec(f.ctx, `INSERT INTO users (oidc_issuer, oidc_sub, email, display_name, kind)
		VALUES (NULL, $1, $2, 'Old', $3)`, sub, kind+"-legacy@example.com", kind); err != nil {
		f.t.Fatalf("store legacy user: %v", err)
	}
	return f.userRow(sub)
}

func (f *fcoAuth) userRow(sub string) string {
	f.t.Helper()
	var row string
	if err := f.conn.QueryRow(f.ctx, `SELECT to_jsonb(u)::text FROM users u WHERE oidc_sub = $1`, sub).Scan(&row); err != nil {
		f.t.Fatal(err)
	}
	return row
}

func (f *fcoAuth) assertProvisionRefusalLogged() {
	f.t.Helper()
	logs := f.logs.String()
	if !strings.Contains(logs, "msg=user_provision_refused reason=identity_too_long") {
		f.t.Fatalf("the refusal is not logged as user_provision_refused with reason identity_too_long:\n%s", truncateBody(logs))
	}
}

// TestFR047FirstSignInIdentityTooLongForTheIndex pins I9 on the interactive callback, in its three
// settings; the callback counts nothing.
func TestFR047FirstSignInIdentityTooLongForTheIndex(t *testing.T) {
	t.Run("first sign-in under a 3,000-byte issuer", func(t *testing.T) {
		f := newFCOAuth(t, fcoHugeIssuerBytes)
		sub := fcoRandom(t, fcoShortSubjectBytes)
		assertRefusedAsInvalidToken(t, "first sign-in", f.callback(sub))
		if n := f.usersTotal(); n != 0 {
			t.Fatalf("a refused sign-in wrote %d user rows", n)
		}
		f.assertProvisionRefusalLogged()
		f.assertNoSubjectLogged(sub)
		if f.refs.last() != "" || f.identityRefusals() != 0 {
			t.Fatalf("the callback counted a refusal: %q", f.refs.last())
		}
	})

	t.Run("legacy row under a 3,000-byte issuer", func(t *testing.T) {
		f := newFCOAuth(t, fcoHugeIssuerBytes)
		sub := fcoRandom(t, fcoShortSubjectBytes)
		before := f.storeLegacyUser(sub, domain.UserKindHuman)
		assertRefusedAsInvalidToken(t, "legacy claim", f.callback(sub))
		if after := f.userRow(sub); after != before {
			t.Fatalf("a refused claim changed the legacy row:\nbefore %s\nafter  %s", before, after)
		}
		if n := f.usersTotal(); n != 1 {
			t.Fatalf("users = %d, want the legacy row alone", n)
		}
		f.assertProvisionRefusalLogged()
		f.assertNoSubjectLogged(sub)
		if f.refs.last() != "" || f.identityRefusals() != 0 {
			t.Fatalf("the callback counted a refusal: %q", f.refs.last())
		}
	})

	t.Run("an issuer between the limit and the index's capacity", func(t *testing.T) {
		f := newFCOAuth(t, fcoBetweenIssuerBytes)
		short := fcoRandom(t, fcoShortSubjectBytes)
		for i := 0; i < 2; i++ { // a first sign-in, then the stored user signs in again
			if rec := f.callback(short); rec.Code != http.StatusFound {
				t.Fatalf("short subject, sign-in %d = %d %q, want 302", i+1, rec.Code, truncateBody(rec.Body.String()))
			}
		}
		if n := f.usersUnder(short); n != 1 {
			t.Fatalf("users under the short subject = %d, want 1", n)
		}
		long := fcoRandom(t, fcoLongSubjectBytes)
		assertRefusedAsInvalidToken(t, "250-byte subject", f.callback(long))
		if n := f.usersUnder(long); n != 0 {
			t.Fatalf("a refused sign-in wrote %d rows", n)
		}
		f.assertProvisionRefusalLogged()
		f.assertNoSubjectLogged(long)
		if f.refs.last() != "" || f.identityRefusals() != 0 {
			t.Fatalf("the callback counted a refusal: %q", f.refs.last())
		}
	})
}

// assertBearerIdentityRefusal asserts the last bearer refusal: reason identity_too_long, counted
// want times in the registry, logged with an empty subject.
func (f *fcoAuth) assertBearerIdentityRefusal(want int) {
	f.t.Helper()
	if got := f.refs.last(); got != "identity_too_long" {
		f.t.Fatalf("refusal reason = %q, want identity_too_long", got)
	}
	if got := f.identityRefusals(); got != want {
		f.t.Fatalf(`cerbix_oidc_bearer_refused_total{reason="identity_too_long"} = %d, want %d`, got, want)
	}
	if !strings.Contains(f.logs.String(), "reason=identity_too_long") || !strings.Contains(f.logs.String(), `sub=""`) {
		f.t.Fatalf("the refusal is not logged with an empty subject:\n%s", truncateBody(f.logs.String()))
	}
}

// TestFR047FirstBearerIdentityTooLongForTheIndex pins I9 on the client-credentials bearer path.
func TestFR047FirstBearerIdentityTooLongForTheIndex(t *testing.T) {
	t.Run("first sign-in under a 3,000-byte issuer", func(t *testing.T) {
		f := newFCOAuth(t, fcoHugeIssuerBytes)
		sub := fcoRandom(t, fcoShortSubjectBytes)
		if code := f.bearer(sub); code != http.StatusUnauthorized {
			t.Fatalf("first bearer = %d, want 401", code)
		}
		if n := f.usersTotal(); n != 0 {
			t.Fatalf("a refused bearer wrote %d user rows", n)
		}
		f.assertBearerIdentityRefusal(1)
		f.assertNoSubjectLogged(sub)
	})

	t.Run("legacy row under a 3,000-byte issuer", func(t *testing.T) {
		f := newFCOAuth(t, fcoHugeIssuerBytes)
		sub := fcoRandom(t, fcoShortSubjectBytes)
		before := f.storeLegacyUser(sub, domain.UserKindMachine)
		if code := f.bearer(sub); code != http.StatusUnauthorized {
			t.Fatalf("legacy claim = %d, want 401", code)
		}
		if after := f.userRow(sub); after != before {
			t.Fatalf("a refused claim changed the legacy row:\nbefore %s\nafter  %s", before, after)
		}
		if n := f.usersTotal(); n != 1 {
			t.Fatalf("users = %d, want the legacy row alone", n)
		}
		f.assertBearerIdentityRefusal(1)
		f.assertNoSubjectLogged(sub)
	})

	t.Run("an issuer between the limit and the index's capacity", func(t *testing.T) {
		f := newFCOAuth(t, fcoBetweenIssuerBytes)
		short := fcoRandom(t, fcoShortSubjectBytes)
		for i := 0; i < 2; i++ {
			if code := f.bearer(short); code != http.StatusNoContent {
				t.Fatalf("short subject, bearer %d = %d, want 204", i+1, code)
			}
		}
		if n := f.usersUnder(short); n != 1 {
			t.Fatalf("machines under the short subject = %d, want 1", n)
		}
		long := fcoRandom(t, fcoLongSubjectBytes)
		if code := f.bearer(long); code != http.StatusUnauthorized {
			t.Fatalf("250-byte subject = %d, want 401", code)
		}
		if n := f.usersUnder(long); n != 0 {
			t.Fatalf("a refused bearer wrote %d rows", n)
		}
		f.assertBearerIdentityRefusal(1)
		f.assertNoSubjectLogged(long)
	})
}
