package store

import (
	"errors"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b §5.4 "Not later than 10 minutes" (rev 12, §11 "Backend of FR-041b"): a retry that has not
// been placed 10 minutes after its retry_at — its number could not be read on every pass, or no leader
// ran — is abandoned: retry_at cleared, the parent marked claimed, no retry row, no call. The bound is
// judged by the database clock under the parent's lock, after the incident (revision 13: a retry with
// no incident is cleared, one of a settled incident closed `incident_settled`) and before every other
// verdict of the claim.

// lateBy moves a scheduled retry's retry_at to `ago` (a Postgres interval) before now.
func (w rtWorld) lateBy(t *testing.T, id, ago string) {
	t.Helper()
	w.exec(t, `UPDATE phone_deliveries SET retry_at = now() - $2::interval WHERE id = $1 AND retry_at IS NOT NULL`, id, ago)
}

// abandoned asserts the claim abandoned parent: status Abandoned, no child id, no child row, retry_at
// cleared and the parent claimed, and nothing left due for it.
func (w rtWorld) abandoned(t *testing.T, label, parent string, c domain.PhoneRetryClaim, err error) {
	t.Helper()
	if err != nil || c.Status != domain.PhoneRetryAbandoned || c.ChildID != "" {
		t.Fatalf("%s: %+v %v; want Abandoned with no child", label, c, err)
	}
	if kids := w.children(t, parent); len(kids) != 0 {
		t.Fatalf("%s: children %+v; want none", label, kids)
	}
	if r := w.cb(t, parent); r.retryScheduled || !r.retryClaimed {
		t.Fatalf("%s: retry_at set %v, claimed %v; want cleared and claimed", label, r.retryScheduled, r.retryClaimed)
	}
	due, err := w.st.DuePhoneRetries(w.ctx, 25)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range due {
		if d.ParentID == parent {
			t.Fatalf("%s: still due after it was abandoned", label)
		}
	}
	// A repeated no-answer cannot schedule it again.
	if res := w.callback(t, parent, "no-answer", "", nil); res.RetryScheduled {
		t.Fatalf("%s: a repeated no-answer scheduled the abandoned retry again", label)
	}
}

// §11: "a retry whose number never reads is abandoned 10 minutes after retry_at with no row and no
// call". Before the bound the claim fails on the target and writes nothing; at and after it, the
// retry is abandoned.
func TestPhoneRetryWhoseNumberNeverReadsIsAbandoned(t *testing.T) {
	w := newRtWorld(t)
	unreadable := func() domain.PhoneTarget {
		tg := w.target(t)
		tg.Number, tg.NotRouteReason, tg.NumberErr = "", "", errors.New("number could not be opened")
		return tg
	}
	unhashable := func() domain.PhoneTarget {
		tg := w.target(t)
		tg.Number = "not a number"
		return tg
	}
	for name, target := range map[string]func() domain.PhoneTarget{"unreadable": unreadable, "unhashable": unhashable} {
		t.Run(name, func(t *testing.T) {
			mon := w.autoMonitor(t, name)
			w.openAuto(t, mon)
			parent, _ := w.scheduledCall(t, mon)

			// 9 min 50 s late: still today's behaviour — the target's error, nothing written, still due.
			w.lateBy(t, parent, "9 minutes 50 seconds")
			if c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target(), domain.PhoneProviderUsed{}); err == nil {
				t.Fatalf("before the bound: %+v; want the target's error", c)
			}
			if kids := w.children(t, parent); len(kids) != 0 {
				t.Fatalf("before the bound: children %+v", kids)
			}
			if r := w.cb(t, parent); !r.retryScheduled || r.retryClaimed {
				t.Fatalf("before the bound: retry_at set %v, claimed %v; want still due", r.retryScheduled, r.retryClaimed)
			}

			// 10 minutes and a second late: abandoned, no error.
			w.lateBy(t, parent, "10 minutes 1 second")
			c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target(), domain.PhoneProviderUsed{})
			w.abandoned(t, "late", parent, c, err)
		})
	}
}

// A late retry whose number reads fine — no leader ran in time — is abandoned too: no call, no row.
// One due but less than 10 minutes late still proceeds as today.
func TestPhoneRetryLateWithAReadableNumberIsAbandoned(t *testing.T) {
	w := newRtWorld(t)
	mon := w.autoMonitor(t, "no-leader")
	w.openAuto(t, mon)

	parent, _ := w.scheduledCall(t, mon)
	w.lateBy(t, parent, "10 minutes")
	c, err := w.st.ClaimPhoneRetry(w.ctx, parent, w.target(t), domain.PhoneProviderUsed{})
	w.abandoned(t, "10 minutes late", parent, c, err)

	fresh, _ := w.scheduledCall(t, mon)
	w.lateBy(t, fresh, "9 minutes 50 seconds")
	if c := w.claim(t, fresh); c.Status != domain.PhoneRetryProceed || c.ChildID == "" {
		t.Fatalf("9 min 50 s late: %+v; want Proceed as today", c)
	}
}

// §5.4 revision 13, "A settled incident is judged first": a late retry is judged in the order no
// incident → cleared (R38), incident resolved or acknowledged → closed `incident_settled` with its
// retry row, and only then the bound → abandoned. So "abandoned" counts only calls that should have
// been placed. The order holds whatever the target: a number that cannot be read or hashed changes
// none of the first two verdicts.
func TestPhoneRetryLateJudgesTheIncidentBeforeTheBound(t *testing.T) {
	w := newRtWorld(t)
	readable := func() domain.PhoneTarget { return w.target(t) }
	unreadable := func() domain.PhoneTarget {
		tg := w.target(t)
		tg.Number, tg.NotRouteReason, tg.NumberErr = "", "", errors.New("number could not be opened")
		return tg
	}
	for name, target := range map[string]func() domain.PhoneTarget{"readable": readable, "unreadable": unreadable} {
		t.Run(name, func(t *testing.T) {
			settledAs := func(label string, settle func(incidentID, parent string)) {
				t.Helper()
				mon := w.autoMonitor(t, name+"-"+label)
				inc := w.openAuto(t, mon)
				parent, _ := w.scheduledCall(t, mon)
				settle(inc.ID, parent)
				w.lateBy(t, parent, "11 minutes")
				c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target(), domain.PhoneProviderUsed{})
				if err != nil || c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonIncidentSettled || c.ChildID == "" {
					t.Fatalf("%s, late: %+v %v; want closed incident_settled", label, c, err)
				}
				if kids := w.children(t, parent); len(kids) != 1 || kids[0].reason != domain.PhoneReasonIncidentSettled ||
					kids[0].incidentID != inc.ID {
					t.Fatalf("%s, late: retry rows %+v; want one incident_settled", label, kids)
				}
				if r := w.cb(t, parent); !r.retryClaimed {
					t.Fatalf("%s, late: the parent was left unclaimed", label)
				}
			}
			settledAs("resolved", func(incidentID, _ string) {
				if _, err := w.st.AddIncidentUpdateBySystem(w.ctx, domain.IncidentUpdate{IncidentID: incidentID,
					Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"}); err != nil {
					t.Fatal(err)
				}
			})
			settledAs("acknowledged", func(incidentID, parent string) {
				if _, err := w.st.AcknowledgeIncidentByPrincipalViaPhone(w.ctx, incidentID, w.ada,
					AuditActor{ActorUserID: w.ada, Label: "ada@example.com"},
					PhoneActionRef{Via: domain.PhoneViaVoice, DeliveryID: parent}); err != nil {
					t.Fatal(err)
				}
			})

			// No incident: cleared, as R38 clears it — not abandoned.
			mon := w.autoMonitor(t, name+"-never-opened")
			parent, _ := w.scheduledCall(t, mon)
			w.lateBy(t, parent, "11 minutes")
			c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target(), domain.PhoneProviderUsed{})
			if err != nil || c.Status != domain.PhoneRetryNoIncident || c.ChildID != "" {
				t.Fatalf("no incident, late: %+v %v; want NoIncident", c, err)
			}
			if kids := w.children(t, parent); len(kids) != 0 {
				t.Fatalf("no incident, late: retry rows %+v", kids)
			}
			if r := w.cb(t, parent); r.retryScheduled || !r.retryClaimed {
				t.Fatalf("no incident, late: retry_at set %v, claimed %v; want cleared and claimed", r.retryScheduled, r.retryClaimed)
			}

			// An open incident: abandoned.
			mon2 := w.autoMonitor(t, name+"-open")
			w.openAuto(t, mon2)
			open, _ := w.scheduledCall(t, mon2)
			w.lateBy(t, open, "11 minutes")
			c, err = w.st.ClaimPhoneRetry(w.ctx, open, target(), domain.PhoneProviderUsed{})
			w.abandoned(t, "open, late", open, c, err)
		})
	}
}
