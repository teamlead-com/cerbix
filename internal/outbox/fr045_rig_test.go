package outbox

// FR-045's rig (docs/specs/func-outbox-per-target.md §6): the REAL worker over an outbox_events
// table in memory that counts attempts, dead-letters at maxAttempts and replays — and, behind it, the
// REAL notify.Dispatcher, webhook.Dispatcher, subscribe.Notifier and incident fan-out, sending to an
// httptest server, to SMTP listeners of their own and to a capturing subscriber mailer. What each
// target RECEIVED is counted at the edge, never inferred from a fake deliverer.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/incidentfanout"
	"github.com/teamlead-com/cerbix/internal/notify"
	"github.com/teamlead-com/cerbix/internal/subscribe"
	"github.com/teamlead-com/cerbix/internal/webhook"
)

// ── outbox_events in memory ─────────────────────────────────────────────────────────────────────

type fr045Row struct {
	ev       domain.OutboxEvent
	status   string // pending | claimed | delivered | dead
	attempts int
	token    int
	lastErr  string
}

// fr045Queue is outbox.Store: fakeStore for every read, and the outbox_events lifecycle of
// internal/store/outbox.go for the claim and the settling — a claim adds one to attempts and takes a
// new token, FailOutbox parks the row dead at maxAttempts, a settle with a stale token loses its CAS,
// a replay sets attempts back to 0. Backoff is not modelled: a pending row is due at once.
type fr045Queue struct {
	*fakeStore
	qmu    sync.Mutex
	rows   map[string]*fr045Row
	order  []string
	tokens int
	// lease, when set, is the span every claim's lease is given (LeaseUntil − ClaimedAt); zero claims
	// carry no lease, so delivery keeps its own timeouts.
	lease time.Duration
	// markHook and failHook run first in MarkOutboxDelivered and FailOutbox; a non-nil error is
	// returned and the row is left as it is — a settling the process never made.
	markHook, failHook func(id string) error
	// recordTime is the time spent inside RecordOutboxDelivery, all calls together.
	recordTime time.Duration
}

func newFR045Queue(fs *fakeStore) *fr045Queue {
	return &fr045Queue{fakeStore: fs, rows: map[string]*fr045Row{}}
}

func (q *fr045Queue) enqueue(e domain.OutboxEvent) {
	q.qmu.Lock()
	defer q.qmu.Unlock()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now()
	}
	q.rows[e.ID] = &fr045Row{ev: e, status: "pending"}
	q.order = append(q.order, e.ID)
}

func (q *fr045Queue) ClaimDueOutbox(_ context.Context, limit int) ([]domain.OutboxEvent, error) {
	q.qmu.Lock()
	defer q.qmu.Unlock()
	var out []domain.OutboxEvent
	for _, id := range q.order {
		r := q.rows[id]
		if r.status != "pending" || len(out) >= limit {
			continue
		}
		r.attempts++
		q.tokens++
		r.token = q.tokens
		r.status = "claimed"
		e := r.ev
		e.Attempts, e.ClaimToken = r.attempts, strconv.Itoa(r.token)
		if q.lease > 0 {
			now := time.Now()
			e.ClaimedAt, e.LeaseUntil = now, now.Add(q.lease)
		}
		out = append(out, e)
	}
	return out, nil
}

func (q *fr045Queue) owns(id, token string) (*fr045Row, bool) {
	r, ok := q.rows[id]
	return r, ok && r.status == "claimed" && strconv.Itoa(r.token) == token
}

func (q *fr045Queue) MarkOutboxDelivered(ctx context.Context, id, token string) (bool, error) {
	if q.markHook != nil {
		if err := q.markHook(id); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	q.qmu.Lock()
	defer q.qmu.Unlock()
	r, ok := q.owns(id, token)
	if !ok {
		return false, nil
	}
	r.status = "delivered"
	return true, nil
}

func (q *fr045Queue) FailOutbox(ctx context.Context, id, token, lastErr string, max int) (bool, error) {
	if q.failHook != nil {
		if err := q.failHook(id); err != nil {
			return false, err
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	q.qmu.Lock()
	defer q.qmu.Unlock()
	r, ok := q.owns(id, token)
	if !ok {
		return false, nil
	}
	r.lastErr = lastErr
	if r.attempts >= max {
		r.status = "dead"
	} else {
		r.status = "pending"
	}
	return true, nil
}

func (q *fr045Queue) ReleaseOutboxClaim(ctx context.Context, id, token string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	q.qmu.Lock()
	defer q.qmu.Unlock()
	r, ok := q.owns(id, token)
	if !ok {
		return false, nil
	}
	r.attempts--
	r.status = "pending"
	return true, nil
}

// SettleHeldOutbox is D5's settling over the rows in memory (FR-048): with the token held, the
// attempt is given back and the row is pending again when a holding row is still pending or claimed,
// dead when none is and one is dead, and pending with an empty last error when all are delivered or
// gone. A stale token loses the CAS.
func (q *fr045Queue) SettleHeldOutbox(ctx context.Context, id, token string, held int, holding []string) (domain.HeldSettlement, error) {
	if err := ctx.Err(); err != nil {
		return domain.HeldSettlement{}, err
	}
	q.qmu.Lock()
	defer q.qmu.Unlock()
	r, ok := q.owns(id, token)
	if !ok {
		return domain.HeldSettlement{Outcome: domain.HeldClaimLost}, nil
	}
	r.attempts--
	pending, dead := "", ""
	for _, h := range holding {
		hr := q.rows[h]
		switch {
		case hr == nil:
		case (hr.status == "pending" || hr.status == "claimed") && pending == "":
			pending = h
		case hr.status == "dead" && dead == "":
			dead = h
		}
	}
	switch {
	case pending != "":
		r.status = "pending"
		r.lastErr = fmt.Sprintf("held: targets waiting: %d; earliest event holding them: %s (seq 0)", held, pending)
		return domain.HeldSettlement{Outcome: domain.HeldWaiting, Attempts: r.attempts, LastError: r.lastErr, HoldingEvent: pending}, nil
	case dead != "":
		r.status = "dead"
		r.lastErr = fmt.Sprintf("held: targets waiting: %d; dead event holding them: %s (seq 0) — replay it", held, dead)
		return domain.HeldSettlement{Outcome: domain.HeldDead, Attempts: r.attempts, LastError: r.lastErr, HoldingEvent: dead}, nil
	default:
		r.status, r.lastErr = "pending", ""
		return domain.HeldSettlement{Outcome: domain.HeldReleased, Attempts: r.attempts}, nil
	}
}

// RecordOutboxDelivery is the fake's write, timed.
func (q *fr045Queue) RecordOutboxDelivery(ctx context.Context, eventID string, kind domain.DeliveryTargetKind, key string) error {
	start := time.Now()
	err := q.deliveryFake.RecordOutboxDelivery(ctx, eventID, kind, key)
	q.qmu.Lock()
	q.recordTime += time.Since(start)
	q.qmu.Unlock()
	return err
}

func (q *fr045Queue) state(id string) (status string, attempts int) {
	q.qmu.Lock()
	defer q.qmu.Unlock()
	r := q.rows[id]
	return r.status, r.attempts
}

// expire is the lease running out on a claimed row nobody settled: it is due again.
func (q *fr045Queue) expire(id string) {
	q.qmu.Lock()
	defer q.qmu.Unlock()
	if r := q.rows[id]; r.status == "claimed" {
		r.status = "pending"
	}
}

// replay is ReplayDeadOutbox: a dead row back to pending with attempts 0, its records kept.
func (q *fr045Queue) replay(id string) {
	q.qmu.Lock()
	defer q.qmu.Unlock()
	if r := q.rows[id]; r.status == "dead" {
		r.status, r.attempts = "pending", 0
	}
}

func (q *fr045Queue) timeOnRecords() time.Duration {
	q.qmu.Lock()
	defer q.qmu.Unlock()
	return q.recordTime
}

// ── targets ─────────────────────────────────────────────────────────────────────────────────────

// fr045Channels is notify.Store over channels that can be linked, edited, disabled and deleted
// between two attempts. A monitor and a project hold all of them, in order; a snapshot resolves the
// enabled ones among its ids, in the order of the ids.
type fr045Channels struct {
	mu       sync.Mutex
	channels []domain.NotificationChannel
}

func (c *fr045Channels) enabled() []domain.NotificationChannel {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []domain.NotificationChannel
	for _, ch := range c.channels {
		if ch.Enabled {
			out = append(out, ch)
		}
	}
	return out
}

func (c *fr045Channels) ListEnabledChannelsForMonitor(context.Context, string) ([]domain.NotificationChannel, error) {
	return c.enabled(), nil
}

func (c *fr045Channels) ListEnabledChannelsByProject(context.Context, string) ([]domain.NotificationChannel, error) {
	return c.enabled(), nil
}

func (c *fr045Channels) EnabledChannelsByIDs(_ context.Context, ids []string) ([]domain.NotificationChannel, error) {
	all := c.enabled()
	var out []domain.NotificationChannel
	for _, id := range ids {
		for _, ch := range all {
			if ch.ID == id {
				out = append(out, ch)
			}
		}
	}
	return out, nil
}

func (c *fr045Channels) add(chs ...domain.NotificationChannel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.channels = append(c.channels, chs...)
}

func (c *fr045Channels) edit(id string, f func(*domain.NotificationChannel)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.channels {
		if c.channels[i].ID == id {
			f(&c.channels[i])
		}
	}
}

func (c *fr045Channels) remove(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var keep []domain.NotificationChannel
	for _, ch := range c.channels {
		if ch.ID != id {
			keep = append(keep, ch)
		}
	}
	c.channels = keep
}

// fr045Hooks is webhook.Store: the enabled webhooks of the project and its organisation, in order.
type fr045Hooks struct {
	mu    sync.Mutex
	hooks []domain.Webhook
}

func (h *fr045Hooks) ListEnabledWebhooksForProject(context.Context, string) ([]domain.Webhook, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]domain.Webhook(nil), h.hooks...), nil
}

// fr045Subscribers is subscribe.Store: the confirmed addresses, distinct case-sensitively.
type fr045Subscribers struct {
	mu     sync.Mutex
	emails []string
}

func (s *fr045Subscribers) ConfirmedSubscriberEmailsForProject(context.Context, string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.emails...), nil
}

// fr045Mailer is subscribe.Sender: every Send counted per address; refused addresses fail; delay
// makes every mail take that long.
type fr045Mailer struct {
	mu     sync.Mutex
	sent   map[string]int
	refuse map[string]bool
	delay  time.Duration
}

func (m *fr045Mailer) Send(to, _, _ string) error {
	m.mu.Lock()
	delay := m.delay
	m.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.sent == nil {
		m.sent = map[string]int{}
	}
	m.sent[to]++
	if m.refuse[to] {
		return errors.New("smtp: 550 mailbox unavailable") // names no address, so the log search is fair
	}
	return nil
}

func (m *fr045Mailer) BaseURL() string { return "https://status.example.test" }

func (m *fr045Mailer) count(to string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sent[to]
}

func (m *fr045Mailer) setRefuse(to string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.refuse == nil {
		m.refuse = map[string]bool{}
	}
	m.refuse[to] = on
}

// fr045SMTP is a mail server for one mail channel: it speaks enough SMTP for mailer's client, counts
// every message whose DATA it read, and answers 554 to it while refuse is on.
type fr045SMTP struct {
	ln       net.Listener
	mu       sync.Mutex
	received int
	refuse   bool
}

func newFR045SMTP(t *testing.T) *fr045SMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fr045SMTP{ln: ln}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	return s
}

func (s *fr045SMTP) port() string { return strconv.Itoa(s.ln.Addr().(*net.TCPAddr).Port) }

func (s *fr045SMTP) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	r := bufio.NewReader(c)
	say := func(line string) { _, _ = fmt.Fprintf(c, "%s\r\n", line) }
	say("220 fr045 ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.ToUpper(strings.TrimSpace(line))
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			say("250-fr045")
			say("250 8BITMIME")
		case strings.HasPrefix(cmd, "HELO"), strings.HasPrefix(cmd, "MAIL"), strings.HasPrefix(cmd, "RCPT"),
			strings.HasPrefix(cmd, "RSET"), strings.HasPrefix(cmd, "NOOP"):
			say("250 ok")
		case cmd == "DATA":
			say("354 go ahead")
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
			}
			s.mu.Lock()
			s.received++
			refuse := s.refuse
			s.mu.Unlock()
			if refuse {
				say("554 refused")
			} else {
				say("250 queued")
			}
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("502 not implemented")
		}
	}
}

// fr045Env is the edge: one httptest server whose path is the target's id, and a mail server per
// mail channel.
type fr045Env struct {
	t      *testing.T
	srv    *httptest.Server
	mu     sync.Mutex
	hits   map[string]int
	refuse map[string]bool
	bodies map[string][]string
	smtp   map[string]*fr045SMTP
}

func newFR045Env(t *testing.T) *fr045Env {
	t.Helper()
	e := &fr045Env{t: t, hits: map[string]int{}, refuse: map[string]bool{}, bodies: map[string][]string{},
		smtp: map[string]*fr045SMTP{}}
	e.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		id := strings.TrimPrefix(r.URL.Path, "/")
		e.mu.Lock()
		e.hits[id]++
		e.bodies[id] = append(e.bodies[id], buf.String())
		refuse := e.refuse[id]
		e.mu.Unlock()
		if refuse {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(e.srv.Close)
	return e
}

// http is an HTTP channel (a webhook, else Slack) posting to /<id>.
func (e *fr045Env) http(id string, typ domain.ChannelType) domain.NotificationChannel {
	return domain.NotificationChannel{ID: id, ProjectID: "p1", Name: id, Type: typ, Enabled: true,
		Config: map[string]string{"url": e.srv.URL + "/" + id}}
}

// mail is a mail channel with two recipients, on a mail server of its own.
func (e *fr045Env) mail(id string) domain.NotificationChannel {
	s := newFR045SMTP(e.t)
	e.mu.Lock()
	e.smtp[id] = s
	e.mu.Unlock()
	return domain.NotificationChannel{ID: id, ProjectID: "p1", Name: id, Type: domain.ChannelEmail, Enabled: true,
		Config: map[string]string{"smtp_host": "127.0.0.1", "smtp_port": s.port(), "from": "cerbix@example.test",
			"to": "ops@example.test, oncall@example.test"}}
}

func (e *fr045Env) hook(id string) domain.Webhook {
	return domain.Webhook{ID: id, OrgID: "o1", ProjectID: "p1", URL: e.srv.URL + "/" + id, Secret: "s-" + id, Enabled: true}
}

// received is how many sends the target got: HTTP requests at /<id>, or messages its mail server read.
func (e *fr045Env) received(id string) int {
	e.mu.Lock()
	s := e.smtp[id]
	n := e.hits[id]
	e.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.received
	}
	return n
}

func (e *fr045Env) setRefuse(id string, on bool) {
	e.mu.Lock()
	s := e.smtp[id]
	e.refuse[id] = on
	e.mu.Unlock()
	if s != nil {
		s.mu.Lock()
		s.refuse = on
		s.mu.Unlock()
	}
}

// ── metrics and logs ────────────────────────────────────────────────────────────────────────────

// fr045Metrics is fakeMetrics plus the FR-045 families, safe for the text half's goroutine.
type fr045Metrics struct {
	fakeMetrics
	mu      sync.Mutex
	targets map[string]int // "kind|result"
	recErrs map[string]int // op
}

func (m *fr045Metrics) RecordOutboxTargetDelivery(kind, result string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.targets == nil {
		m.targets = map[string]int{}
	}
	m.targets[kind+"|"+result]++
}

func (m *fr045Metrics) RecordOutboxDeliveryRecordError(op string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recErrs == nil {
		m.recErrs = map[string]int{}
	}
	m.recErrs[op]++
}

func (m *fr045Metrics) target(kind, result string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.targets[kind+"|"+result]
}

func (m *fr045Metrics) recErr(op string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recErrs[op]
}

// lockedBuffer is a log sink the worker's goroutines can share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lines returns the log lines whose msg is msg.
func (b *lockedBuffer) lines(msg string) []string {
	var out []string
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.Contains(l, `"msg":"`+msg+`"`) {
			out = append(out, l)
		}
	}
	return out
}

// ── the rig ─────────────────────────────────────────────────────────────────────────────────────

type fr045Rig struct {
	t       *testing.T
	env     *fr045Env
	fs      *fakeStore
	q       *fr045Queue
	chans   *fr045Channels
	hooks   *fr045Hooks
	subs    *fr045Subscribers
	mailer  *fr045Mailer
	metrics *fr045Metrics
	logs    *lockedBuffer
	logger  *slog.Logger
	notify  *notify.Dispatcher
	w       *Worker
}

func newFR045Rig(t *testing.T) *fr045Rig {
	t.Helper()
	r := &fr045Rig{t: t, env: newFR045Env(t), chans: &fr045Channels{}, hooks: &fr045Hooks{},
		subs: &fr045Subscribers{}, mailer: &fr045Mailer{}, metrics: &fr045Metrics{}, logs: &lockedBuffer{}}
	r.fs = &fakeStore{
		monitors: map[string]domain.Monitor{"m1": {ID: "m1", ProjectID: "p1", Name: "payments-api", Status: domain.StatusDown}},
	}
	r.q = newFR045Queue(r.fs)
	r.logger = slog.New(slog.NewJSONHandler(r.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r.notify = notify.New(r.chans, nil)
	r.w = r.worker()
	return r
}

// worker is a new worker over the rig's store and targets — a second process.
func (r *fr045Rig) worker() *Worker {
	fan := incidentfanout.New(webhook.New(r.hooks, nil), subscribe.New(r.subs, r.mailer), r.logger)
	return New(r.q, fan, r.notify, r.metrics, r.logger)
}

// attempt runs one drain on ctx: every due event gets one attempt.
func (r *fr045Rig) attempt(ctx context.Context) {
	r.t.Helper()
	r.w.drain(ctx)
}

// untilSettled runs attempts until the event is delivered or dead and returns the attempt it
// ended at; before attempt n it calls before(n), when set.
func (r *fr045Rig) untilSettled(id string, before func(n int)) (status string, attempts int) {
	r.t.Helper()
	for i := 0; i < 3*maxAttempts; i++ {
		status, attempts = r.q.state(id)
		if status == "delivered" || status == "dead" {
			return status, attempts
		}
		if before != nil {
			before(attempts + 1)
		}
		r.attempt(context.Background())
	}
	r.t.Fatalf("event %s never settled: %s after %d attempts", id, status, attempts)
	return "", 0
}
