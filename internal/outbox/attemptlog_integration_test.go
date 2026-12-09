package outbox

// iter-0232 item 24: the attempt an outbox_delivered line names is the attempt that delivered the
// event, counted the way the store counts it. ClaimDueOutbox increments `attempts` AT THE CLAIM and
// returns the incremented value, so the event a worker holds already carries the number of the
// attempt it is making: 1 on the first try. The retry line (outbox_delivery_retry, "attempt") and the
// dead line (outbox_dead, "attempts") write that value as it is; the delivered line wrote it plus
// one, so an event delivered on its first try was logged as attempt 2.
//
// On a real database, because the number is the store's: the test compares the line with the
// row's own `attempts` column after the delivery, and with the retry line of the failed try before.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// attemptOf returns the "attempt" field of the one line named msg for event id. It fails the test
// when there is not exactly one such line.
func attemptOf(t *testing.T, logs, msg, id string) float64 {
	t.Helper()
	var found []float64
	for _, line := range strings.Split(strings.TrimSpace(logs), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("log line %q is not JSON: %v", line, err)
		}
		if rec["msg"] != msg || rec["id"] != id {
			continue
		}
		n, ok := rec["attempt"].(float64)
		if !ok {
			t.Fatalf("%s for %s has no numeric attempt: %s", msg, id, line)
		}
		found = append(found, n)
	}
	if len(found) != 1 {
		t.Fatalf("%d %s lines for %s, want one; logs:\n%s", len(found), msg, id, logs)
	}
	return found[0]
}

func TestDeliveredLineNamesTheAttemptThatDelivered(t *testing.T) {
	r := newRecoveryRigAt(t, 3)
	logs := &lockedBuffer{}
	nf := &fakeNotify{}
	w := New(r.st, nil, nf, &fakeMetrics{}, slog.New(slog.NewJSONHandler(logs, nil)))

	enqueue := func() string {
		t.Helper()
		if err := r.st.EnqueueOutbox(r.ctx, domain.TopicMonitorTransition,
			transition(t, r.mon.ID, domain.StatusUp, domain.StatusDown)); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
		var id string
		if err := r.conn.QueryRow(r.ctx,
			`SELECT id::text FROM outbox_events WHERE status = 'pending' ORDER BY created_at DESC LIMIT 1`).Scan(&id); err != nil {
			t.Fatalf("read the enqueued event: %v", err)
		}
		return id
	}
	stored := func(id string) (string, int) {
		t.Helper()
		var status string
		var attempts int
		if err := r.conn.QueryRow(r.ctx, `SELECT status, attempts FROM outbox_events WHERE id = $1`, id).Scan(&status, &attempts); err != nil {
			t.Fatalf("read event %s: %v", id, err)
		}
		return status, attempts
	}

	// Delivered on its first try: attempt 1, and the row says 1.
	first := enqueue()
	w.drain(r.ctx)
	if status, attempts := stored(first); status != "delivered" || attempts != 1 {
		t.Fatalf("first-try event: status %s attempts %d, want delivered after 1", status, attempts)
	}
	if got := attemptOf(t, logs.String(), "outbox_delivered", first); got != 1 {
		t.Fatalf("outbox_delivered names attempt %v for an event delivered on its first try; the row counts 1", got)
	}

	// Delivered after one failure: the failed try is logged as attempt 1, the delivery as attempt 2,
	// and the row says 2.
	second := enqueue()
	nf.err = errors.New("channel refused")
	w.drain(r.ctx)
	if status, attempts := stored(second); status != "pending" || attempts != 1 {
		t.Fatalf("failed event: status %s attempts %d, want pending after 1", status, attempts)
	}
	if got := attemptOf(t, logs.String(), "outbox_delivery_retry", second); got != 1 {
		t.Fatalf("outbox_delivery_retry names attempt %v for the first try; want 1", got)
	}
	nf.err = nil
	// The backoff is the store's business; make the row due now so the second try is this drain's.
	if _, err := r.conn.Exec(r.ctx, `UPDATE outbox_events SET next_attempt_at = now() WHERE id = $1`, second); err != nil {
		t.Fatalf("make the event due: %v", err)
	}
	w.drain(r.ctx)
	if status, attempts := stored(second); status != "delivered" || attempts != 2 {
		t.Fatalf("retried event: status %s attempts %d, want delivered after 2", status, attempts)
	}
	if got := attemptOf(t, logs.String(), "outbox_delivered", second); got != 2 {
		t.Fatalf("outbox_delivered names attempt %v for an event delivered on its second try; the row counts 2", got)
	}
}
