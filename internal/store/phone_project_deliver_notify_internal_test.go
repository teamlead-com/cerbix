package store

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/telephony"
)

// FR-041c §6.5 end to end on PostgreSQL: notify.DeliverPhone and the voice retry over the real store and
// the REAL providers telephony.Service builds — the instance's group from the store, a project's block
// through WithProjects — with an HTTP transport that answers every provider request itself. What only
// this shows: a project with its own block is sent through ITS account (the request's account path),
// with the callbacks under ITS route key and the call spoken in ITS voice language; a project without
// one exactly as before, through the instance's account under the instance's key.

// ppRequest is one request a provider made: the account in its path, the resource, and its form.
type ppRequest struct {
	account, resource string
	form              url.Values
}

type ppTransport struct {
	mu   sync.Mutex
	reqs []ppRequest
}

func (rt *ppTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	form, _ := url.ParseQuery(string(body))
	parts := strings.Split(r.URL.Path, "/") // /2010-04-01/Accounts/<sid>/<resource>
	req := ppRequest{resource: parts[len(parts)-1], form: form}
	for i, p := range parts {
		if p == "Accounts" && i+1 < len(parts) {
			req.account = parts[i+1]
		}
	}
	rt.mu.Lock()
	rt.reqs = append(rt.reqs, req)
	rt.mu.Unlock()
	return &http.Response{StatusCode: http.StatusCreated, Header: http.Header{},
		Body: io.NopCloser(strings.NewReader(`{"sid":"SM` + strings.Repeat("0f", 16) + `"}`)), Request: r}, nil
}

func (rt *ppTransport) take() []ppRequest {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out := rt.reqs
	rt.reqs = nil
	return out
}

// storeTelephonySettings is telephony.SettingsSource over the store: the group as stored now.
type storeTelephonySettings struct{ st *Store }

func (s storeTelephonySettings) Telephony() domain.TelephonySettings {
	ts, _ := s.st.GetTelephonySettings(context.Background())
	return ts
}

func (s storeTelephonySettings) CurrentTelephony(ctx context.Context) (domain.TelephonySettings, error) {
	return s.st.GetTelephonySettings(ctx)
}

func TestDeliverPhoneThroughTheProjectsOwnAccountOnPostgres(t *testing.T) {
	w := newProjectDeliveryWorld(t)
	instKey, projKey := w.keys(t)
	tr := &ppTransport{}
	svc := telephony.NewService(storeTelephonySettings{w.st}, &http.Client{Transport: tr}).WithProjects(w.st)
	d := notify.New(w.st, nil).WithPhone(w.st, svc, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))

	alert := telephony.PhoneAlert{Kind: telephony.KindEscalationStep, Step: 1, SubjectName: "payments-api", ProjectName: "Payments"}
	deliver := func(channel string) {
		t.Helper()
		res, err := d.DeliverPhone(w.ctx, []string{channel}, alert, domain.PhoneEventRef{OutboxEventID: w.uuid(t), EscalationStep: 1})
		if err != nil || res.Delivered != 1 {
			t.Fatalf("DeliverPhone(%s): %+v %v", channel, res, err)
		}
	}

	deliver(w.chBlk)
	reqs := tr.take()
	if len(reqs) != 1 || reqs[0].account != ppAccount("b") || reqs[0].resource != "Messages.json" ||
		reqs[0].form.Get("From") != "+15005550007" || !strings.Contains(reqs[0].form.Get("StatusCallback"), "/telephony/"+projKey+"/status?d=") {
		t.Fatalf("a block's SMS: %+v; want one message through account b, from the block's number, called back on the project's key", reqs)
	}
	if !strings.Contains(reqs[0].form.Get("Body"), "ACK ") {
		t.Fatalf("a block's SMS carries no code: %q", reqs[0].form.Get("Body"))
	}

	deliver(w.chPlain)
	reqs = tr.take()
	if len(reqs) != 1 || reqs[0].account != ppAccount("a") || reqs[0].form.Get("From") != "+15005550006" ||
		!strings.Contains(reqs[0].form.Get("StatusCallback"), "/telephony/"+instKey+"/status?d=") {
		t.Fatalf("the other project's SMS: %+v; want the instance's account and key", reqs)
	}

	// A call through the block is spoken in the block's voice language (§6.5), and its voice retry
	// (§5.4) goes through the block's account too, its keys and callbacks on the project's key.
	var incID string
	if err := w.st.pool.QueryRow(w.ctx, `INSERT INTO incidents (project_id, title, status, impact, source)
		VALUES ($1, 'checkout down', 'investigating', 'major', 'manual') RETURNING id::text`, w.withBlk).Scan(&incID); err != nil {
		t.Fatal(err)
	}
	res, err := d.DeliverPhone(w.ctx, []string{w.voiceBlk}, alert,
		domain.PhoneEventRef{OutboxEventID: w.uuid(t), EscalationStep: 1, IncidentID: incID})
	if err != nil || res.Delivered != 1 {
		t.Fatalf("DeliverPhone(voice): %+v %v", res, err)
	}
	reqs = tr.take()
	if len(reqs) != 1 || reqs[0].account != ppAccount("b") || reqs[0].resource != "Calls.json" ||
		!strings.Contains(reqs[0].form.Get("Twiml"), `language="de-DE"`) ||
		!strings.Contains(reqs[0].form.Get("Twiml"), "/telephony/"+projKey+"/voice/gather?d=") {
		t.Fatalf("a block's call: %+v; want account b, de-DE, keys on the project's key", reqs)
	}
	var parent string
	if err := w.st.pool.QueryRow(w.ctx, `SELECT id::text FROM phone_deliveries WHERE channel_id = $1`, w.voiceBlk).Scan(&parent); err != nil {
		t.Fatal(err)
	}
	if _, err := w.st.pool.Exec(w.ctx, `UPDATE phone_deliveries SET retry_at = now() - interval '1 second' WHERE id = $1`, parent); err != nil {
		t.Fatal(err)
	}
	if n, err := d.RetryDuePhoneCalls(w.ctx); err != nil || n != 1 {
		t.Fatalf("retry pass: %d %v", n, err)
	}
	reqs = tr.take()
	if len(reqs) != 1 || reqs[0].account != ppAccount("b") || !strings.Contains(reqs[0].form.Get("Twiml"), `language="de-DE"`) ||
		!strings.Contains(reqs[0].form.Get("StatusCallback"), "/telephony/"+projKey+"/status?d=") {
		t.Fatalf("the block's retry: %+v", reqs)
	}
	rows, err := w.st.pool.Query(w.ctx, `SELECT channel_id::text, provider_scope, reason FROM phone_deliveries ORDER BY created_at, id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string][]string{}
	for rows.Next() {
		var ch, scope, reason string
		if err := rows.Scan(&ch, &scope, &reason); err != nil {
			t.Fatal(err)
		}
		got[ch] = append(got[ch], scope+":"+reason)
	}
	if strings.Join(got[w.chBlk], ",") != "project:sent" || strings.Join(got[w.chPlain], ",") != "instance:sent" ||
		strings.Join(got[w.voiceBlk], ",") != "project:sent,project:sent" {
		t.Fatalf("rows = %v", got)
	}
}
