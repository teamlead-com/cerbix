package subscribe

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-048 §4.2 (D1): the subscriber loop asks Held after Skip and before mailing, by the hash of the
// address. A held subscriber is not mailed and the recorder is told neither an acceptance nor a failure.
func TestAHeldSubscriberIsNotMailedAndNotToldAsAcceptedOrFailed(t *testing.T) {
	rec := newFR045TestRecorder("subscriber|" + domain.SubscriberTargetKey("recorded@example.org"))
	rec.hold("subscriber|" + domain.SubscriberTargetKey("held@example.org"))
	snd := &fakeSender{}
	ev := domain.IncidentEvent{Type: domain.EventIncidentResolved, Seq: 2, Incident: domain.Incident{ID: "i1", ProjectID: "p1"}}
	n := New(fakeStore{emails: []string{"recorded@example.org", "held@example.org", "free@example.org"}}, snd)
	if err := n.Deliver(domain.WithDeliveryRecorder(context.Background(), rec), ev); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if strings.Join(snd.sent, ",") != "free@example.org" {
		t.Fatalf("mailed %v; want free@example.org alone: a held subscriber is not mailed (D1)", snd.sent)
	}
	want := "subscriber|" + domain.SubscriberTargetKey("held@example.org") + ",subscriber|" + domain.SubscriberTargetKey("free@example.org")
	if strings.Join(rec.heldAsked, ",") != want {
		t.Fatalf("Held asked of %v; want of every address Skip let through, by its hash, in order", rec.heldAsked)
	}
	if len(rec.accepted) != 1 || len(rec.failed) != 0 {
		t.Fatalf("accepted %v, failed %v; want the free address alone accepted", rec.accepted, rec.failed)
	}
}

type listErrStore struct{ err error }

func (s listErrStore) ConfirmedSubscriberEmailsForProject(context.Context, string) ([]string, error) {
	return nil, s.err
}

type refusingSender struct{}

func (refusingSender) Send(string, string, string) error {
	return errors.New("smtp: 550 mailbox unavailable")
}
func (refusingSender) BaseURL() string { return "" }

// FR-048 D7, §4.2: Deliver tells a failed read of the subscriber list apart from a failed mail — the
// one is a *ListReadError wrapping the store's error and naming the list, the other is not.
func TestAFailedSubscriberListReadIsToldApartFromAFailedMail(t *testing.T) {
	ev := domain.IncidentEvent{Type: domain.EventIncidentOpened, Seq: 1, Incident: domain.Incident{ID: "i1", ProjectID: "p1"}}
	boom := errors.New("conn reset")
	err := New(listErrStore{err: boom}, &fakeSender{}).Deliver(context.Background(), ev)
	var lr *ListReadError
	if !errors.As(err, &lr) || !errors.Is(err, boom) || !strings.Contains(err.Error(), "subscriber list") {
		t.Fatalf("a failed list read returned %v (%T); want a *ListReadError wrapping the store's error and naming the list", err, err)
	}
	err = New(fakeStore{emails: []string{"a@example.org"}}, refusingSender{}).Deliver(context.Background(), ev)
	if err == nil || errors.As(err, &lr) {
		t.Fatalf("a failed mail returned %v; want the mailer's error, not a *ListReadError", err)
	}
}
