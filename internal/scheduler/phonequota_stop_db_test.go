package scheduler

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/mailer"
	"github.com/teamlead-com/cerbix/internal/mailer/smtpstub"
	"github.com/teamlead-com/cerbix/internal/store"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// iter-0232 round 2 (defect 13): a quota warning is claimed before its mail is sent, and a stop of
// the leader that cut the mail off lost that month's warning — nothing sent it again. A stop now gives
// a claim nobody received back, and the next leader sends it; a warning that has begun to go out is
// finished, so nobody receives it twice.

// quotaMailbox is a mail server: it records each accepted mail, and an attempt that block names
// waits for the sender's context to end and is refused before the server took it
// (mailer.ErrNotAccepted, as internal/mailer marks such a send).
type quotaMailbox struct {
	mu       sync.Mutex
	accepted []string
	attempts map[string]int
	block    func(to string, attempt int) bool
	entered  chan string
}

func newQuotaMailbox(block func(to string, attempt int) bool) *quotaMailbox {
	return &quotaMailbox{attempts: map[string]int{}, block: block, entered: make(chan string, 8)}
}

func (m *quotaMailbox) Enabled() bool   { return true }
func (m *quotaMailbox) BaseURL() string { return "https://cerbix.example.com" }
func (m *quotaMailbox) SendContext(ctx context.Context, to, _, _ string) error {
	m.mu.Lock()
	m.attempts[to]++
	blocks := m.block != nil && m.block(to, m.attempts[to])
	m.mu.Unlock()
	if blocks {
		m.entered <- to
		<-ctx.Done()
		return fmt.Errorf("%w: %w", mailer.ErrNotAccepted, ctx.Err())
	}
	m.mu.Lock()
	m.accepted = append(m.accepted, to)
	m.mu.Unlock()
	return nil
}

func (m *quotaMailbox) got() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]string(nil), m.accepted...)
	sort.Strings(out)
	return out
}

type quotaStopWorld struct {
	ctx  context.Context
	st   *store.Store
	pool *pgxpool.Pool
}

// newQuotaStopWorld is a database whose instance has an SMS limit of 10 with 8 used this month — its
// 80 % warning due — and a global admin for each address.
func newQuotaStopWorld(t *testing.T, admins ...string) quotaStopWorld {
	t.Helper()
	gate := os.Getenv("CERBIX_TEST_DATABASE_DSN")
	if gate == "" {
		t.Skip("set CERBIX_TEST_DATABASE_DSN to run the scheduler integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)
	dsn := probeDatabase(ctx, t, gate)
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	st, err := store.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	if err := testdb.TruncateAllDSN(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	w := quotaStopWorld{ctx: ctx, st: st, pool: pool}
	w.exec(t, `INSERT INTO instance_settings (id) VALUES (true) ON CONFLICT (id) DO NOTHING`)
	w.exec(t, `UPDATE instance_settings SET telephony = telephony || jsonb_build_object('configured', true, 'quota_sms_segments', 10)
		 WHERE id = true`)
	w.exec(t, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
		 VALUES ('instance', $1, date_trunc('month', now() AT TIME ZONE 'UTC')::date, 'sms_segments', 8)`,
		domain.PhoneQuotaInstanceScopeID)
	for _, a := range admins {
		if _, err := st.CreateLocalUser(ctx, a, a, "x", true); err != nil {
			t.Fatal(err)
		}
	}
	return w
}

func (w quotaStopWorld) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := w.pool.Exec(w.ctx, q, args...); err != nil {
		t.Fatal(err)
	}
}

// warned is the instance counter's `warned` this month, 0 for none.
func (w quotaStopWorld) warned(t *testing.T) int {
	t.Helper()
	var v *int16
	if err := w.pool.QueryRow(w.ctx, `SELECT warned FROM phone_quota_usage WHERE scope_kind = 'instance'
		   AND month = date_trunc('month', now() AT TIME ZONE 'UTC')::date AND kind = 'sms_segments'`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		return 0
	}
	return int(*v)
}

// leader is a scheduler on the world's store with mail as its quota mailer, logging to logs.
func (w quotaStopWorld) leader(mail PhoneQuotaMailer, logs *bytes.Buffer, mu *sync.Mutex) *Scheduler {
	logger := slog.New(slog.NewJSONHandler(lockedWriter{mu: mu, buf: logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return New(NewStoreAdapter(w.st), nil, logger).WithPhoneQuota(mail, nil)
}

// stopDuringSend runs one quota pass of a leader whose mailer blocks as block says, and stops the
// leader — its context cancelled, as a shutdown or a step-down does — once the mailer holds an
// attempt. It returns the leader's log.
func (w quotaStopWorld) stopDuringSend(t *testing.T, mail *quotaMailbox) string {
	t.Helper()
	var logs bytes.Buffer
	var mu sync.Mutex
	a := w.leader(mail, &logs, &mu)
	stop, cancel := context.WithCancel(w.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.runPhoneQuotaPass(stop)
	}()
	select {
	case <-mail.entered:
	case <-done:
		cancel()
		t.Fatal("the pass ended without holding a mail")
	case <-time.After(30 * time.Second):
		cancel()
		t.Fatal("the mailer never held a mail")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stopped pass did not end")
	}
	mu.Lock()
	defer mu.Unlock()
	return logs.String()
}

// noWarnings fails on every WARN or ERROR line of a stopped leader's log.
func noWarnings(t *testing.T, log string) {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(log), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q: %v", line, err)
		}
		if l, _ := rec["level"].(string); l == "WARN" || l == "ERROR" {
			t.Errorf("the stopped leader logged %s", line)
		}
	}
}

// A stop that cuts off a claimed warning before anyone received it: the next leader's pass sends it,
// once, and a further pass sends nothing.
func TestAQuotaWarningAStopCutOffIsSentByTheNextLeader(t *testing.T) {
	w := newQuotaStopWorld(t, "root@example.com")
	a := newQuotaMailbox(func(string, int) bool { return true })
	noWarnings(t, w.stopDuringSend(t, a))
	if got := a.got(); len(got) != 0 {
		t.Fatalf("the stopped leader's mail was accepted: %v", got)
	}

	b := newQuotaMailbox(nil)
	var logs bytes.Buffer
	var mu sync.Mutex
	next := w.leader(b, &logs, &mu)
	next.runPhoneQuotaPass(w.ctx)
	next.runPhoneQuotaPass(w.ctx)
	if got := b.got(); len(got) != 1 || got[0] != "root@example.com" {
		t.Fatalf("after a stop cut the warning off, the next leader sent %v; want it once to root@example.com", got)
	}
	if v := w.warned(t); v != 80 {
		t.Fatalf("warned = %d after the next leader sent the warning; want 80", v)
	}
}

// Without a stop the warning goes once: the next leader sends nothing.
func TestAQuotaWarningSentWithoutAStopIsNotSentAgain(t *testing.T) {
	w := newQuotaStopWorld(t, "root@example.com")
	a := newQuotaMailbox(nil)
	var logs bytes.Buffer
	var mu sync.Mutex
	w.leader(a, &logs, &mu).runPhoneQuotaPass(w.ctx)
	b := newQuotaMailbox(nil)
	w.leader(b, &logs, &mu).runPhoneQuotaPass(w.ctx)
	if got := a.got(); len(got) != 1 {
		t.Fatalf("the leader sent %v; want one mail", got)
	}
	if got := b.got(); len(got) != 0 {
		t.Fatalf("the next leader sent the warning again: %v", got)
	}
}

// A stop after one recipient accepted the warning: the stopping leader finishes it, every recipient
// receives it once, and the next leader sends nothing.
func TestAQuotaWarningAStopCutOffHalfwayIsFinishedOnce(t *testing.T) {
	w := newQuotaStopWorld(t, "a@example.com", "b@example.com")
	a := newQuotaMailbox(func(to string, attempt int) bool { return to == "b@example.com" && attempt == 1 })
	noWarnings(t, w.stopDuringSend(t, a))
	if got := a.got(); len(got) != 2 || got[0] != "a@example.com" || got[1] != "b@example.com" {
		t.Fatalf("a stop after a@ received the warning: the stopping leader's mails were accepted for %v; want a@ and b@", got)
	}
	b := newQuotaMailbox(nil)
	var logs bytes.Buffer
	var mu sync.Mutex
	w.leader(b, &logs, &mu).runPhoneQuotaPass(w.ctx)
	if got := b.got(); len(got) != 0 {
		t.Fatalf("the next leader sent the warning again: %v", got)
	}
}

// iter-0232 round 3 (P2-3): a send is cut off by a stop only when the server certainly did not accept
// the mail. A real mailer talks to an SMTP stub that holds the session at one point while the leader
// is stopped; the stop ends the session there (internal/mailer closes the connection on its context's
// cancellation). At QUIT, the message's end already answered 250, the mail is sent; while the end's
// answer is awaited the server may hold it — neither the stopping leader nor the next sends it again;
// at RCPT the server certainly did not take it — the claim is given back and the next leader sends it
// once. (How a session the SERVER breaks at those points is classified: internal/mailer's tests.)
func TestAQuotaWarningIsSentAgainAfterAStopOnlyWhenTheServerCertainlyRefusedIt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		fault smtpstub.Fault
		// received is how many times the server read the whole mail, the next leader's pass included.
		received int
		warned   int
	}{
		{"the stop at QUIT, after 250", smtpstub.StallAtQuit, 1, 80},
		{"the stop awaiting the end's answer", smtpstub.StallAtEnd, 1, 80},
		{"the stop at RCPT", smtpstub.StallAtRcpt, 1, 80},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newQuotaStopWorld(t, "root@example.com")
			srv := smtpstub.Start(t, func(_ string, attempt int) smtpstub.Fault {
				if attempt == 1 {
					return tc.fault
				}
				return smtpstub.None
			})
			srv.Hold = true
			m := mailer.New("127.0.0.1", srv.Port(), "", "", "cerbix@example.com", "https://cerbix.example.com")

			var logs bytes.Buffer
			var mu sync.Mutex
			stop, cancel := context.WithCancel(w.ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.leader(m, &logs, &mu).runPhoneQuotaPass(stop)
			}()
			select {
			case <-srv.Reached:
			case <-done:
				cancel()
				t.Fatal("the pass ended before the server held its session")
			case <-time.After(30 * time.Second):
				cancel()
				t.Fatal("the server never held a session")
			}
			cancel()
			srv.Resume <- struct{}{}
			select {
			case <-done:
			case <-time.After(30 * time.Second):
				t.Fatal("the stopped pass did not end")
			}

			w.leader(m, &logs, &mu).runPhoneQuotaPass(w.ctx)
			w.leader(m, &logs, &mu).runPhoneQuotaPass(w.ctx)
			if got := srv.Received(); len(got) != tc.received {
				t.Errorf("the server read the warning %d times %v; want %d", len(got), got, tc.received)
			}
			if v := w.warned(t); v != tc.warned {
				t.Errorf("warned = %d; want %d", v, tc.warned)
			}
		})
	}
}
