package store

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

var routeKeyShape = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)

func countRoutes(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM telephony_routes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func withBase(ts domain.TelephonySettings, base string) domain.TelephonySettings {
	ts.PublicBaseURL = base
	return ts
}

func TestTelephonyInboundNeverSaved(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	in, err := st.TelephonyInbound(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if in.State != domain.TelephonyInboundNoPublicURL || in.SMSURL != nil || in.GatherURL != nil || in.StatusURL != nil {
		t.Fatalf("never saved: %+v", in)
	}
	if key, err := instanceRouteKeyTx(ctx, st.pool); err != nil || key != "" {
		t.Fatalf("key = %q, %v", key, err)
	}
}

func TestTelephonyInboundMailFallbackAloneIsNoPublicURL(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	if err := st.UpsertMail(ctx, domain.MailSettings{Configured: true, PublicBaseURL: "https://mail.example"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveTelephonySettings(ctx, twilioTS(true, tsAuthToken), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	in, err := st.TelephonyInbound(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if in.State != domain.TelephonyInboundNoPublicURL || in.SMSURL != nil || in.GatherURL != nil || in.StatusURL != nil {
		t.Fatalf("mail fallback leaked into inbound: %+v", in)
	}
}

func TestTelephonyInboundAllFourStates(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	base := "https://cerbix.example"
	cases := []struct {
		name string
		ts   domain.TelephonySettings
		want string
		urls bool
	}{
		{"no_public_url", twilioTS(true, tsAuthToken), domain.TelephonyInboundNoPublicURL, false},
		{"unsupported", withBase(genericTS(true, nil), base), domain.TelephonyInboundUnsupportedByProvider, false},
		{"disabled", withBase(twilioTS(false, tsAuthToken), base), domain.TelephonyInboundTelephonyDisabled, true},
		{"active", withBase(twilioTS(true, tsAuthToken), base), domain.TelephonyInboundActive, true},
	}
	for _, c := range cases {
		if err := st.SaveTelephonySettings(ctx, c.ts, domain.TelephonySaveOptions{}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		in, err := st.TelephonyInbound(ctx)
		if err != nil {
			t.Fatal(err)
		}
		key, _ := instanceRouteKeyTx(ctx, st.pool)
		if in.State != c.want {
			t.Fatalf("%s: state %q, want %q", c.name, in.State, c.want)
		}
		if !c.urls {
			if in.SMSURL != nil || in.GatherURL != nil || in.StatusURL != nil {
				t.Fatalf("%s: URLs present: %+v", c.name, in)
			}
			continue
		}
		if in.SMSURL == nil || in.GatherURL == nil || in.StatusURL == nil {
			t.Fatalf("%s: URLs missing: %+v", c.name, in)
		}
		prefix := base + "/api/v1/telephony/" + key
		if *in.SMSURL != prefix+"/sms" || *in.GatherURL != prefix+"/voice/gather" || *in.StatusURL != prefix+"/status" {
			t.Fatalf("%s: URLs %+v lack the key", c.name, in)
		}
	}
}

func TestFirstSaveCreatesTheRouteKey(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	if err := st.SaveTelephonySettings(ctx, twilioTS(true, tsAuthToken), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	key, err := instanceRouteKeyTx(ctx, st.pool)
	if err != nil || !routeKeyShape.MatchString(key) {
		t.Fatalf("key = %q, %v", key, err)
	}
	next := twilioTS(true, tsAuthToken+"-2")
	for _, ts := range []domain.TelephonySettings{next, genericTS(true, nil), twilioTS(false, "")} {
		if err := st.SaveTelephonySettings(ctx, ts, domain.TelephonySaveOptions{}); err != nil {
			t.Fatal(err)
		}
		if got, _ := instanceRouteKeyTx(ctx, st.pool); got != key {
			t.Fatalf("a save changed the key: %q -> %q", key, got)
		}
	}
	if n := countRoutes(t, st); n != 1 {
		t.Fatalf("routes = %d", n)
	}
}

var regenActor = AuditActor{ActorUserID: "", ViaToken: true, Label: "tok"}

func countRegenAudit(t *testing.T, st *Store) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(t.Context(), `SELECT count(*) FROM audit_logs WHERE action = 'telephony.routes.regenerate'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The rotation and its audit row are one transaction (§5.1): a failing audit insert leaves the old key,
// a refusal writes neither, and the answer carries the key this call wrote.
func TestRegenerateTelephonyRoutesIsAtomicWithItsAudit(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	if _, err := st.RegenerateTelephonyRoutes(ctx, regenActor); !errors.Is(err, ErrTelephonyNotConfigured) {
		t.Fatalf("never saved: %v", err)
	}
	if n := countRegenAudit(t, st); n != 0 || countRoutes(t, st) != 0 {
		t.Fatalf("a refusal wrote %d audit rows, %d routes", n, countRoutes(t, st))
	}
	if err := st.SaveTelephonySettings(ctx, withBase(twilioTS(true, tsAuthToken), "https://cerbix.example"), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	old, _ := instanceRouteKeyTx(ctx, st.pool)

	// A bare label is refused before anything is written.
	if _, err := st.RegenerateTelephonyRoutes(ctx, AuditActor{Label: "x"}); err == nil {
		t.Fatal("an unattributed regenerate was accepted")
	}
	// An audit insert that fails rolls the key back.
	for _, q := range []string{
		`CREATE FUNCTION t13_refuse_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'audit refused'; END $$`,
		`CREATE TRIGGER t13_refuse BEFORE INSERT ON audit_logs FOR EACH ROW WHEN (NEW.action = 'telephony.routes.regenerate') EXECUTE FUNCTION t13_refuse_audit()`,
	} {
		if _, err := st.pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = st.pool.Exec(ctx, `DROP TRIGGER IF EXISTS t13_refuse ON audit_logs`)
		_, _ = st.pool.Exec(ctx, `DROP FUNCTION IF EXISTS t13_refuse_audit()`)
	})
	if _, err := st.RegenerateTelephonyRoutes(ctx, regenActor); err == nil {
		t.Fatal("a failed audit insert did not fail the regenerate")
	}
	if key, _ := instanceRouteKeyTx(ctx, st.pool); key != old {
		t.Fatalf("key rotated without its audit row: %q -> %q", old, key)
	}
	if _, err := st.pool.Exec(ctx, `DROP TRIGGER t13_refuse ON audit_logs`); err != nil {
		t.Fatal(err)
	}

	in, err := st.RegenerateTelephonyRoutes(ctx, regenActor)
	if err != nil {
		t.Fatal(err)
	}
	fresh, _ := instanceRouteKeyTx(ctx, st.pool)
	if fresh == old || in.SMSURL == nil || !strings.Contains(*in.SMSURL, fresh) {
		t.Fatalf("answer %+v, stored key %q (old %q)", in, fresh, old)
	}
	var target string
	var org *string
	if err := st.pool.QueryRow(ctx, `SELECT target, org_id::text FROM audit_logs WHERE action = 'telephony.routes.regenerate'`).Scan(&target, &org); err != nil {
		t.Fatal(err)
	}
	if target != "telephony routes · instance" || org != nil || strings.Contains(target, fresh) || strings.Contains(target, old) {
		t.Fatalf("audit target %q org %v", target, org)
	}
}

func TestRegenerateTelephonyRoutes(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	if _, err := st.RegenerateTelephonyRoutes(ctx, regenActor); !errors.Is(err, ErrTelephonyNotConfigured) {
		t.Fatalf("never saved: err = %v", err)
	}
	if n := countRoutes(t, st); n != 0 {
		t.Fatalf("a refused regenerate wrote %d rows", n)
	}
	base := "https://cerbix.example"
	for _, ts := range []domain.TelephonySettings{
		twilioTS(true, tsAuthToken), withBase(genericTS(true, nil), base), withBase(twilioTS(false, tsAuthToken), base),
		withBase(twilioTS(true, tsAuthToken), base),
	} {
		if err := st.SaveTelephonySettings(ctx, ts, domain.TelephonySaveOptions{}); err != nil {
			t.Fatal(err)
		}
		old, _ := instanceRouteKeyTx(ctx, st.pool)
		in, err := st.RegenerateTelephonyRoutes(ctx, regenActor)
		if err != nil {
			t.Fatalf("regenerate in %s: %v", domain.TelephonyInboundState(ts), err)
		}
		fresh, _ := instanceRouteKeyTx(ctx, st.pool)
		if fresh == old || !routeKeyShape.MatchString(fresh) {
			t.Fatalf("key %q -> %q", old, fresh)
		}
		if in.State != domain.TelephonyInboundState(ts) {
			t.Fatalf("state %q", in.State)
		}
		if in.SMSURL != nil && !strings.Contains(*in.SMSURL, fresh) {
			t.Fatalf("returned URLs carry the old key: %+v", in)
		}
		if _, err := st.TelephonyRouteByKey(ctx, old); !errors.Is(err, ErrNotFound) {
			t.Fatalf("old key: %v", err)
		}
		r, err := st.TelephonyRouteByKey(ctx, fresh)
		if err != nil || r.Key != fresh || r.Scope != "instance" || r.ProjectID != "" {
			t.Fatalf("new key: %+v, %v", r, err)
		}
	}
	if n := countRoutes(t, st); n != 1 {
		t.Fatalf("routes = %d", n)
	}
}

func TestTelephonyRouteByKeyIsExact(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	if err := st.SaveTelephonySettings(ctx, twilioTS(true, tsAuthToken), domain.TelephonySaveOptions{}); err != nil {
		t.Fatal(err)
	}
	key, _ := instanceRouteKeyTx(ctx, st.pool)
	for _, bad := range []string{
		"", strings.ToUpper(key), strings.ToLower(key), key[:10], key[:21], key + "x", " " + key, key + "%", "%",
	} {
		if bad == key {
			continue
		}
		if _, err := st.TelephonyRouteByKey(ctx, bad); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%q: err = %v", bad, err)
		}
	}
	if r, err := st.TelephonyRouteByKey(ctx, key); err != nil || r.Key != key {
		t.Fatalf("exact: %+v, %v", r, err)
	}
}

func TestNewTelephonyRouteKey(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		k, err := newTelephonyRouteKey()
		if err != nil || !routeKeyShape.MatchString(k) || seen[k] {
			t.Fatalf("key %q, %v", k, err)
		}
		seen[k] = true
	}
}
