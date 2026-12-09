package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// iter-0232 (small defects, round 4, D-0297): the store halves of items 15, 16, 17, 18, 20 and 22.

// stmtBindingLookup is bindingProjectTx's statement as pg_stat_activity shows it.
const stmtBindingLookup = `JOIN projects p ON p.id = t.project_id`

// Item 15: a preview whose component loses its DORMANT monitor between the component read and the
// binding lookup — the monitor deleted, its trigger clearing the binding and bumping the component's
// revision — is stale (409 "page_configuration_stale"), the answer of every other preview the
// component changed under; a re-preview succeeds. It used to be the target refusal "monitors … is not
// in this organization" (400), which no re-preview would repeat.
func TestPreviewWhoseDormantMonitorIsDeletedMeanwhileIsStale(t *testing.T) {
	st, ctx, f, c, toService := vanishFixture(t)
	// Monitor-backed → service-backed: the monitor stays on the line as its dormant binding.
	plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, toService)
	if err != nil {
		t.Fatalf("preview to the service: %v", err)
	}
	if _, err := st.ConfirmComponentConversion(ctx, f.orgID, c.ID, toService, plan.Revision, plan.PageGeneration, convActor); err != nil {
		t.Fatalf("confirm to the service: %v", err)
	}
	toManual := ComponentConversionTarget{Source: domain.ComponentSourceManual, ManualStatus: domain.CompOperational}
	op, app := convObserved(t)
	h := holdConvLock(t, ctx, `LOCK TABLE monitors IN ACCESS EXCLUSIVE MODE`)
	done := startConversion(func() error {
		_, err := op.PreviewComponentConversion(ctx, f.orgID, c.ID, toManual)
		return err
	})
	h.awaitBlockedAt(ctx, st, app, stmtBindingLookup, done)
	h.exec(ctx, `DELETE FROM monitors WHERE id = $1`, f.monitorID)
	h.commit(ctx)
	err = conversionResult(t, done)
	if !errors.Is(err, ErrComponentConversionStale) {
		t.Fatalf("preview whose dormant monitor was deleted between its statements: %v, want ErrComponentConversionStale", err)
	}
	if _, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, toManual); err != nil {
		t.Fatalf("the re-preview the stale answer asks for: %v", err)
	}
}

// Item 15's other half: a target that is not in the organization stays the target refusal even when
// nothing else changed — the re-read only turns a refusal stale when the component itself moved.
func TestPreviewOfAnAbsentTargetIsStillATargetRefusal(t *testing.T) {
	st, ctx, f, c, _ := vanishFixture(t)
	_, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, ComponentConversionTarget{
		Source: domain.ComponentSourceService, ServiceID: "00000000-0000-4000-8000-0000000000ee"})
	if !errors.Is(err, ErrComponentConversionTarget) || errors.Is(err, ErrComponentConversionStale) {
		t.Fatalf("preview to a service that does not exist: %v, want ErrComponentConversionTarget", err)
	}
}

// Item 16: a confirmation that binds a monitor holds the page and waits, at the foreign-key check of
// its UPDATE, for the monitor; a deletion of that monitor holds the monitor and its trigger waits for
// the page. The cycle is forced with the counter of deadlock_retry_internal_test.go standing in for
// the deletion (the monitor FOR UPDATE, then the page FOR UPDATE), so the confirmation is the victim.
// Without a retry it answered 40P01, which the API answers 500.
func TestConfirmPickedAsTheDeadlockVictimOfAMonitorDeletionCompletes(t *testing.T) {
	untilTheHostKeepsUp(t, func(int) string {
		st, ctx := serviceSchemaStore(t)
		f := seedProjection(t, st, ctx)
		c, err := st.CreateComponent(ctx, domain.Component{StatusPageID: f.pageProj, Name: "Checkout", ServiceID: f.serviceID}, fixtureActor)
		if err != nil {
			t.Fatalf("component: %v", err)
		}
		target := ComponentConversionTarget{Source: domain.ComponentSourceMonitor, MonitorID: f.monitorID}
		plan, err := st.PreviewComponentConversion(ctx, f.orgID, c.ID, target)
		if err != nil {
			t.Fatalf("preview: %v", err)
		}
		rctx := raceCtx(t)
		var updated domain.Component
		err, attempts, miss := forceDeadlockVictim(t, st, rctx, deadlockCounter{
			first:  holdMonitor(f.monitorID),
			second: lockOrderHold{`SELECT 1 FROM status_pages WHERE id = $1 FOR UPDATE`, f.pageProj},
		}, func(ctx context.Context) error {
			var err error
			updated, err = st.ConfirmComponentConversion(ctx, f.orgID, c.ID, target, plan.Revision, plan.PageGeneration, convActor)
			return err
		})
		if miss != "" {
			return miss
		}
		assertRetriedOnce(t, err, attempts)
		if updated.Source != domain.ComponentSourceMonitor || updated.MonitorID != f.monitorID {
			t.Fatalf("after the retried confirmation the component is %s/%q, want monitor/%q", updated.Source, updated.MonitorID, f.monitorID)
		}
		if n := retryCountRows(t, st, rctx, `SELECT count(*) FROM audit_logs WHERE action = 'statuspage.component.converted'
			AND target LIKE '%component=' || $1 || '%'`, c.ID); n != 1 {
			t.Fatalf("%d conversion audit rows, want 1: the rolled-back run must leave none", n)
		}
		return ""
	})
}

// Item 17: a slug is always derived. The counter stops after 50; the monitor after it took an error,
// answered 500 "store: could not derive a free slug". Past the counter the suffix is the new row's
// own id, which no other row has (the primary key), so no derived slug repeats it.
func TestManyMonitorsOfOneNameEachGetADerivedSlug(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	for _, name := range []string{"m", strings.Repeat("a", 63)} {
		seen := map[string]bool{}
		for i := 1; i <= 53; i++ {
			m, err := st.CreateMonitor(ctx, domain.Monitor{RecoveryThreshold: 1, ProjectID: lt.project, Name: name,
				Type: domain.MonitorHTTP, Target: "https://example.com/", IntervalSeconds: 60,
				Region: domain.DefaultRegion, Enabled: true})
			if err != nil {
				t.Fatalf("monitor %d named %q: %v", i, name, err)
			}
			if !domain.ValidMonitorSlug(m.Slug) {
				t.Fatalf("monitor %d named %q got the slug %q, which does not match %s", i, name, m.Slug, domain.MonitorSlugPattern())
			}
			if seen[m.Slug] {
				t.Fatalf("monitor %d named %q got the slug %q a second time", i, name, m.Slug)
			}
			seen[m.Slug] = true
			if i > 51 && !strings.HasSuffix(m.Slug, "-"+strings.ReplaceAll(m.ID, "-", "")) {
				t.Fatalf("monitor %d named %q, past the counter, got %q; want its id as the suffix", i, name, m.Slug)
			}
		}
	}
}

// Item 18: a participant that is not a channel id is a named refusal, ErrOnCallParticipantNotChannel,
// naming its position, on both writes — not an untyped error the API cannot tell from a failure.
func TestOnCallParticipantThatIsNotAChannelIDIsATypedRefusal(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	sc := domain.OnCallSchedule{ProjectID: lt.project, Name: "primary", ShiftSeconds: 3600,
		AnchorAt: time.Now().UTC(), Participants: []string{"00000000-0000-4000-8000-000000000001", "not-a-channel"}}
	_, err := st.CreateOnCallSchedule(ctx, sc)
	assertParticipantRefusal(t, "create", err)
	sc.ID = "00000000-0000-4000-8000-0000000000ab"
	_, err = st.UpdateOnCallSchedule(ctx, sc)
	assertParticipantRefusal(t, "update", err)
}

func assertParticipantRefusal(t *testing.T, label string, err error) {
	t.Helper()
	var perr *OnCallParticipantError
	if !errors.Is(err, ErrOnCallParticipantNotChannel) || !errors.As(err, &perr) {
		t.Fatalf("%s with a participant that is not a channel id: %v, want ErrOnCallParticipantNotChannel", label, err)
	}
	if perr.Position != 2 {
		t.Fatalf("%s: the refusal names participant %d, want 2", label, perr.Position)
	}
	if strings.Contains(err.Error(), "not-a-channel") {
		t.Fatalf("%s: the refusal repeats the value: %v", label, err)
	}
}

// Item 20: RevokeAgentToken says whether THIS call revoked the token, so the API audits the act once;
// a repeated revoke of a revoked token is still not an error.
func TestRevokeAgentTokenReportsWhetherItRevoked(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	tok, err := st.CreateAgentToken(ctx, "edge", "geo3", HashToken("secret-r4"), fixtureActor)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false, false} {
		revoked, err := st.RevokeAgentToken(ctx, tok.ID, fixtureActor)
		if err != nil {
			t.Fatalf("revoke %d: %v", i+1, err)
		}
		if revoked != want {
			t.Fatalf("revoke %d reported revoked=%v, want %v", i+1, revoked, want)
		}
	}
	if _, err := st.RevokeAgentToken(ctx, "00000000-0000-0000-0000-000000000000", fixtureActor); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoke of a missing token = %v, want ErrNotFound", err)
	}
}

// Item 22: a malformed stored child never reaches the statement. It names no monitor, so it is a
// missing child — absent from the answer, like a deleted one — and the well-formed ones are answered.
func TestMonitorStatusesSkipsAMalformedChild(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	lt := newLockOrderTenant(t, st, ctx, "")
	m := newLockOrderMonitor(t, st, ctx, lt.project, "child")
	got, err := st.MonitorStatuses(ctx, []string{"not-a-uuid", "a\x00b", m.ID})
	if err != nil {
		t.Fatalf("statuses with a malformed child: %v, want the well-formed ones answered", err)
	}
	if len(got) != 1 {
		t.Fatalf("statuses = %v, want only %s", got, m.ID)
	}
	if _, ok := got[m.ID]; !ok {
		t.Fatalf("statuses = %v, want %s answered", got, m.ID)
	}
}
