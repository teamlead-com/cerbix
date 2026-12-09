package store

import (
	"fmt"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// T6 review, major 1 — a provider's status callback against the deletion of its project or its
// organization, on PostgreSQL. The deletion locks the project (FOR UPDATE) and then cascades into the
// delivery rows in scan order; the callback must take the project's FOR KEY SHARE before its row and
// write the row in ONE statement (a second UPDATE of the row version its own transaction created
// re-runs the foreign-key checks, KEY SHARE on the project, while the deletion's cascade waits for that
// row: 40P01). Several rounds of 16 callbacks over 4 projects racing the deletions: no deadlock either
// side.
func TestPhoneCallbacksAgainstDeletesOfTheirProjects(t *testing.T) {
	st, ctx, _ := telephonyStore(t)
	inst := domain.TelephonySettings{Enabled: true, Provider: domain.TelephonyProviderTwilio, PublicBaseURL: ppBase,
		Twilio: domain.TelephonyTwilio{AccountSID: ppAccount("a"), AuthToken: "instance-token", From: "+15005550006"},
		Storm:  domain.TelephonyStorm{PerIncidentPerHour: 10000, PerNumberPerHour: 10000}}
	inst.Normalize()
	if err := st.SaveTelephonySettings(ctx, inst, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatal(err)
	}
	user := phoneUser(t, st, ctx, "pat@example.com")
	code := mustSetPhone(t, st, ctx, user, ppNumber)
	if _, err := st.VerifyUserPhone(ctx, user, code, fixtureActor); err != nil {
		t.Fatal(err)
	}
	admin := phoneUser(t, st, ctx, "admin@example.com")
	key, err := instanceRouteKeyTx(ctx, st.pool)
	if err != nil {
		t.Fatal(err)
	}
	route := domain.TelephonyRoute{Key: key, Scope: domain.TelephonyRouteScopeInstance}

	// This test proves that no round deadlocks, not how fast eight rounds run: on the store's 30 s test
	// context, which bounds the whole test, the rounds took up to 25.5 s under ten busy loops, and a
	// round 4 s slower each ran out of it (iter-0232 round 5, open defect 10's sweep). The loop gets a
	// context of its own that only stops a hang (sliceLoopContext).
	ctx = sliceLoopContext(t)
	deadlocks := 0
	for round := 0; round < 8; round++ {
		byOrg := round >= 6 // the last rounds delete the organization instead
		org, err := st.CreateOrganization(ctx, fmt.Sprintf("org%d", round), "Org")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateMembership(ctx, domain.Membership{UserID: admin, OrgID: org.ID, Role: domain.RoleOrgAdmin}, fixtureActor); err != nil {
			t.Fatal(err)
		}
		actor := AuditActor{ActorUserID: admin, Label: "admin@example.com"}
		var projects, rows []string
		for p := 0; p < 4; p++ {
			proj, err := st.CreateProject(ctx, org.ID, fmt.Sprintf("p%d-%d", round, p), "P")
			if err != nil {
				t.Fatal(err)
			}
			projects = append(projects, proj.ID)
			if _, err := st.CreateProjectMembership(ctx, proj.ID, user, domain.RoleEditor, fixtureActor); err != nil {
				t.Fatal(err)
			}
			ch, err := st.CreatePhoneChannel(ctx, domain.NotificationChannel{ProjectID: proj.ID, Type: domain.ChannelVoice,
				Name: "voice pat", Recipient: domain.PhoneRecipientUser, RecipientUserID: user, Enabled: true}, "", actor)
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 4; i++ {
				var ev string
				if err := st.pool.QueryRow(ctx, `SELECT gen_random_uuid()::text`).Scan(&ev); err != nil {
					t.Fatal(err)
				}
				r, err := st.ReservePhoneDelivery(ctx, domain.PhoneReserveInput{ProjectID: proj.ID, ChannelID: ch.ID,
					OutboxEventID: ev, Kind: domain.ChannelVoice, AlertKind: domain.PhoneAlertEscalationStep,
					EscalationStep: 1, UserID: user, Number: ppNumber})
				if err != nil || r.Status != domain.PhoneReservationProceed {
					t.Fatalf("reserve: %+v %v", r, err)
				}
				if err := st.FinishPhoneDelivery(ctx, r.ID, domain.PhoneOutcome{Reason: domain.PhoneReasonSent, HTTPStatus: 201}); err != nil {
					t.Fatal(err)
				}
				rows = append(rows, r.ID)
			}
		}

		var (
			wg   sync.WaitGroup
			mu   sync.Mutex
			errs []error
		)
		start := make(chan struct{})
		record := func(err error) {
			if err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}
		for _, id := range rows {
			wg.Add(1)
			go func(id string) {
				defer wg.Done()
				<-start
				d := 61
				_, err := st.RecordPhoneCallback(ctx, id, route, domain.PhoneCallback{Status: "completed", DurationS: &d})
				record(err)
			}(id)
		}
		if byOrg {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				record(st.deleteOrganizationOnce(ctx, org.ID, fixtureActor))
			}()
		} else {
			for _, p := range projects {
				wg.Add(1)
				go func(p string) {
					defer wg.Done()
					<-start
					record(st.deleteProjectOnce(ctx, org.ID, p, fixtureActor))
				}(p)
			}
		}
		close(start)
		wg.Wait()
		for _, err := range errs {
			if isDeadlockError(err) {
				deadlocks++
				continue
			}
			t.Errorf("round %d: %v", round, err)
		}
	}
	if deadlocks > 0 {
		t.Fatalf("%d deadlock(s) between callbacks and the deletion of their projects", deadlocks)
	}
}
