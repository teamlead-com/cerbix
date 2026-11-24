package store

import (
	"errors"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// M1 (final review): a retry whose target cannot be used — its number could not be opened (D29), or
// the number cannot be hashed (no key) — is still closed or cleared by the rules that need no number:
// no incident (R38) clears it, a settled incident closes it `incident_settled`. Only a retry that
// would otherwise be placed fails on its target, and stays due for the next pass.
func TestPhoneRetryWithAnUnusableTargetIsStillSettledOrCleared(t *testing.T) {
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
			// No incident: cleared (R38), whatever the target.
			mon := w.autoMonitor(t, name+"-none")
			parent, _ := w.scheduledCall(t, mon)
			c, err := w.st.ClaimPhoneRetry(w.ctx, parent, target(), domain.PhoneProviderUsed{})
			if err != nil || c.Status != domain.PhoneRetryNoIncident {
				t.Fatalf("no incident: %+v %v; want NoIncident", c, err)
			}
			if r := w.cb(t, parent); r.retryScheduled || !r.retryClaimed {
				t.Fatalf("no incident: retry_at set %v, claimed %v; want cleared and claimed", r.retryScheduled, r.retryClaimed)
			}

			// A settled incident: closed incident_settled.
			mon2 := w.autoMonitor(t, name+"-settled")
			inc := w.openAuto(t, mon2)
			parent2, _ := w.scheduledCall(t, mon2)
			if _, err := w.st.AddIncidentUpdateBySystem(w.ctx, domain.IncidentUpdate{IncidentID: inc.ID,
				Status: domain.IncidentResolved, Body: "monitor recovered", Author: "system"}); err != nil {
				t.Fatal(err)
			}
			c, err = w.st.ClaimPhoneRetry(w.ctx, parent2, target(), domain.PhoneProviderUsed{})
			if err != nil || c.Status != domain.PhoneRetryClosed || c.Reason != domain.PhoneReasonIncidentSettled || c.ChildID == "" {
				t.Fatalf("settled: %+v %v; want closed incident_settled", c, err)
			}
			if kids := w.children(t, parent2); len(kids) != 1 || kids[0].reason != domain.PhoneReasonIncidentSettled {
				t.Fatalf("settled: children %+v", kids)
			}
			if r := w.cb(t, parent2); !r.retryClaimed {
				t.Fatal("settled: the parent was left unclaimed")
			}

			// An open incident: the claim fails on the target, nothing is written, the retry stays due.
			mon3 := w.autoMonitor(t, name+"-open")
			w.openAuto(t, mon3)
			parent3, _ := w.scheduledCall(t, mon3)
			if c, err := w.st.ClaimPhoneRetry(w.ctx, parent3, target(), domain.PhoneProviderUsed{}); err == nil {
				t.Fatalf("open incident with an unusable target: %+v; want an error", c)
			}
			if kids := w.children(t, parent3); len(kids) != 0 {
				t.Fatalf("open: children %+v; want none", kids)
			}
			if r := w.cb(t, parent3); !r.retryScheduled || r.retryClaimed {
				t.Fatalf("open: retry_at set %v, claimed %v; want still due", r.retryScheduled, r.retryClaimed)
			}
		})
	}
}
