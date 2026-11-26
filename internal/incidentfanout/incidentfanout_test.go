package incidentfanout

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

type hooks []domain.Webhook

func (h hooks) ListEnabledWebhooksForProject(context.Context, string) ([]domain.Webhook, error) {
	return h, nil
}

type emails []string

func (e emails) ConfirmedSubscriberEmailsForProject(context.Context, string) ([]string, error) {
	return e, nil
}

type order struct {
	mu  sync.Mutex
	log []string
}

func (o *order) add(s string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.log = append(o.log, s)
}

type roundTrip struct {
	o      *order
	status int
}

func (r roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	r.o.add("webhook " + req.URL.Host)
	return &http.Response{StatusCode: r.status, Body: io.NopCloser(bytes.NewReader(nil)), Header: http.Header{}}, nil
}

type sender struct {
	o   *order
	err error
}

func (s sender) Send(to, _, _ string) error {
	s.o.add("mail " + to)
	return s.err
}
func (sender) BaseURL() string { return "" }

// The fan-out moved out of internal/cli unchanged (FR-045 §4.3): the webhooks first, then the
// subscribers; only the webhooks' error is the event's; a subscriber mail that failed is logged as
// subscriber_email_failed and not returned; without a notifier only the webhooks are called.
func TestFanoutWebhooksThenSubscribers(t *testing.T) {
	ev := domain.IncidentEvent{Type: domain.EventIncidentOpened, Incident: domain.Incident{ID: "i1", ProjectID: "p1",
		Title: "down", Status: domain.IncidentInvestigating, Impact: domain.ImpactMajor}}
	hs := hooks{{ID: "w1", URL: "https://one.example.test/h", Secret: "s"}}
	for _, c := range []struct {
		name       string
		status     int
		mailErr    error
		withSubs   bool
		wantErr    bool
		wantLog    []string
		wantLogged bool
	}{
		{"clean", 204, nil, true, false, []string{"webhook one.example.test", "mail a@example.org"}, false},
		{"webhook fails", 500, nil, true, true, []string{"webhook one.example.test", "mail a@example.org"}, false},
		{"mail fails", 204, errors.New("smtp refused"), true, false, []string{"webhook one.example.test", "mail a@example.org"}, true},
		{"no notifier", 204, nil, false, false, []string{"webhook one.example.test"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := &order{}
			var logs bytes.Buffer
			var subs *subscribe.Notifier
			if c.withSubs {
				subs = subscribe.New(emails{"a@example.org"}, sender{o: o, err: c.mailErr})
			}
			f := New(webhook.New(hs, &http.Client{Transport: roundTrip{o: o, status: c.status}}), subs,
				slog.New(slog.NewTextHandler(&logs, nil)))
			err := f.Deliver(context.Background(), ev)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v; want an error %v", err, c.wantErr)
			}
			if strings.Join(o.log, "|") != strings.Join(c.wantLog, "|") {
				t.Fatalf("order %v; want %v", o.log, c.wantLog)
			}
			if got := strings.Contains(logs.String(), "subscriber_email_failed"); got != c.wantLogged {
				t.Fatalf("subscriber_email_failed logged = %v; want %v (%s)", got, c.wantLogged, logs.String())
			}
		})
	}
}
