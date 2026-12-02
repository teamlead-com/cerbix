package incidentfanout

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

type unreadable struct{}

func (unreadable) ConfirmedSubscriberEmailsForProject(context.Context, string) ([]string, error) {
	return nil, errors.New("subscriber list: conn reset")
}

// d7Recorder is a domain.DeliveryRecorder that answers EarlierUnfinishedAddresses(subscriber) as told
// and nothing else.
type d7Recorder struct{ subscribersAddressed bool }

func (d7Recorder) Skip(domain.DeliveryTargetKind, string) bool      { return false }
func (d7Recorder) HasRecord(domain.DeliveryTargetKind, string) bool { return false }
func (d7Recorder) Accepted(domain.DeliveryTargetKind, string)       {}
func (d7Recorder) Failed(domain.DeliveryTargetKind)                 {}
func (d7Recorder) Held(domain.DeliveryTargetKind, string) bool      { return false }
func (r d7Recorder) EarlierUnfinishedAddresses(kind domain.DeliveryTargetKind) bool {
	return kind == domain.TargetSubscriber && r.subscribersAddressed
}

// FR-048 D7 (I11, I12 at the fan-out): a subscriber list that cannot be read fails the event when an
// earlier unfinished event of the incident addresses subscribers — joined with the webhooks' error when
// there is one, so the error names both — and is logged as subscriber_email_failed and not returned
// otherwise, as before. Without a recorder (a context as before FR-045) it is logged as before.
func TestAnUnreadableSubscriberListFailsTheEventOnlyBehindAnEarlierEventAddressedToSubscribers(t *testing.T) {
	ev := domain.IncidentEvent{Type: domain.EventIncidentResolved, Seq: 2, Incident: domain.Incident{ID: "i1", ProjectID: "p1"}}
	hs := hooks{{ID: "w1", URL: "https://one.example.test/h", Secret: "s"}}
	for _, c := range []struct {
		name        string
		rec         domain.DeliveryRecorder
		status      int
		wantErr     []string // substrings the error must carry; nil: no error
		wantLogLine bool
	}{
		{"earlier addresses subscribers", d7Recorder{subscribersAddressed: true}, 204, []string{"subscriber list"}, false},
		{"earlier addresses subscribers, webhook fails too", d7Recorder{subscribersAddressed: true}, 500,
			[]string{"subscriber list", "webhook w1"}, false},
		{"no earlier event addressed to subscribers", d7Recorder{}, 204, nil, true},
		{"no recorder", nil, 204, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := &order{}
			var logs bytes.Buffer
			f := New(webhook.New(hs, &http.Client{Transport: roundTrip{o: o, status: c.status}}),
				subscribe.New(unreadable{}, sender{o: o}), slog.New(slog.NewTextHandler(&logs, nil)))
			ctx := context.Background()
			if c.rec != nil {
				ctx = domain.WithDeliveryRecorder(ctx, c.rec)
			}
			err := f.Deliver(ctx, ev)
			if c.wantErr == nil {
				if err != nil {
					t.Fatalf("err = %v; want nil — with no earlier event addressed to subscribers the list's error is logged, as before", err)
				}
			} else {
				if err == nil {
					t.Fatalf("err = nil; want the failed list read (D7): marking the event delivered would lose it for the subscribers that would have been held")
				}
				for _, s := range c.wantErr {
					if !strings.Contains(err.Error(), s) {
						t.Fatalf("err = %q; want it to name %q (I12: the error names both)", err, s)
					}
				}
			}
			if got := strings.Contains(logs.String(), "subscriber_email_failed"); got != c.wantLogLine {
				t.Fatalf("subscriber_email_failed logged = %v; want %v", got, c.wantLogLine)
			}
		})
	}
}
