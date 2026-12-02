package outbox

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/teamlead-com/cerbix/internal/buildinfo"
	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/metrics"
)

// deliveryFake is fakeStore's outbox_deliveries (FR-045 §4.2): the records in memory, every read and
// write logged, and the knobs a test needs to make the record half misbehave. Safe for the concurrent
// text and phone halves of one event.
//
// Both calls REFUSE a cancelled context, as fakeStore.MarkOutboxDelivered does and for the same
// reason: pgx fails a query on a dead context, so a record read or written on the delivery's own
// bounded context after it ended must fail here as it fails against PostgreSQL. A write is still
// logged and its writeHook still called first (a hook may be what cancels it).
//
// Knobs (set before the worker runs; zero values behave like a healthy database):
//   - readErr: OutboxDeliveredTargets returns it and nothing else.
//   - writeErr: RecordOutboxDelivery returns it and stores nothing.
//   - writeBlocks: RecordOutboxDelivery waits until its context is done, stores nothing and returns
//     ctx.Err() — a database that stopped answering.
//   - writeDelay: RecordOutboxDelivery waits this long (or until its context is done, then returns
//     ctx.Err()) before it writes.
//   - writeHook: called first on every write; a non-nil error is returned and nothing is stored. It
//     may block on ctx itself. For a refusal of one target only (D8 case 1), or to stop a worker
//     between an acceptance and its record.
//
// Seed records with seedRecord; read what was written with recordsOf, recordWritesLog and
// recordReadsLog.
type deliveryFake struct {
	recMu       sync.Mutex
	records     map[string]domain.DeliveredTargets // event id → its records
	recordReads []string                           // event id of every OutboxDeliveredTargets call
	// recordWrites is every RecordOutboxDelivery call, stored or not: "event|kind|key".
	recordWrites []string

	readErr     error
	writeErr    error
	writeBlocks bool
	writeDelay  time.Duration
	writeHook   func(ctx context.Context, eventID string, kind domain.DeliveryTargetKind, key string) error

	// FR-048: D8's earlier unfinished events per event id, and D5's settlings with their answer.
	earlier     map[string][]domain.EarlierIncidentEvent
	heldSettles []string
	heldAnswer  domain.HeldSettlement
	heldErr     error
}

func (f *deliveryFake) OutboxDeliveredTargets(ctx context.Context, eventID string) (domain.DeliveredTargets, error) {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	f.recordReads = append(f.recordReads, eventID)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if f.readErr != nil {
		return nil, f.readErr
	}
	out := domain.DeliveredTargets{}
	for kind, keys := range f.records[eventID] {
		for key := range keys {
			out.Add(kind, key)
		}
	}
	return out, nil
}

// OutboxIncidentOrder is D8's read over the same records (FR-048): it is logged in recordReads and
// honours readErr exactly as OutboxDeliveredTargets does, answers the event's own records, and the
// earlier unfinished events a test seeded with seedEarlier (none by default).
func (f *deliveryFake) OutboxIncidentOrder(ctx context.Context, eventID string) (domain.IncidentOrderRead, error) {
	own, err := f.OutboxDeliveredTargets(ctx, eventID)
	if err != nil {
		return domain.IncidentOrderRead{}, err
	}
	f.recMu.Lock()
	defer f.recMu.Unlock()
	return domain.IncidentOrderRead{Own: own, Earlier: append([]domain.EarlierIncidentEvent(nil), f.earlier[eventID]...)}, nil
}

// seedEarlier sets the earlier unfinished events D8's read answers for eventID.
func (f *deliveryFake) seedEarlier(eventID string, earlier ...domain.EarlierIncidentEvent) {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	if f.earlier == nil {
		f.earlier = map[string][]domain.EarlierIncidentEvent{}
	}
	f.earlier[eventID] = earlier
}

// SettleHeldOutbox is D5's settling (FR-048): every call logged as "id|held|holding,…", answering
// heldAnswer (HeldWaiting by default) or heldErr.
func (f *deliveryFake) SettleHeldOutbox(ctx context.Context, id, _ string, heldTargets int, holdingIDs []string) (domain.HeldSettlement, error) {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	f.heldSettles = append(f.heldSettles, id+"|"+strconv.Itoa(heldTargets)+"|"+strings.Join(holdingIDs, ","))
	if err := ctx.Err(); err != nil {
		return domain.HeldSettlement{}, err
	}
	if f.heldErr != nil {
		return domain.HeldSettlement{}, f.heldErr
	}
	if f.heldAnswer.Outcome == "" {
		return domain.HeldSettlement{Outcome: domain.HeldWaiting}, nil
	}
	return f.heldAnswer, nil
}

func (f *deliveryFake) RecordOutboxDelivery(ctx context.Context, eventID string, kind domain.DeliveryTargetKind, key string) error {
	f.recMu.Lock()
	f.recordWrites = append(f.recordWrites, eventID+"|"+string(kind)+"|"+key)
	hook, blocks, delay, werr := f.writeHook, f.writeBlocks, f.writeDelay, f.writeErr
	f.recMu.Unlock()
	if hook != nil {
		if err := hook(ctx, eventID, kind, key); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if blocks {
		<-ctx.Done()
		return ctx.Err()
	}
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if werr != nil {
		return werr
	}
	f.seedRecord(eventID, kind, key)
	return nil
}

// seedRecord stores a record as if an earlier attempt had written it.
func (f *deliveryFake) seedRecord(eventID string, kind domain.DeliveryTargetKind, key string) {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	if f.records == nil {
		f.records = map[string]domain.DeliveredTargets{}
	}
	if f.records[eventID] == nil {
		f.records[eventID] = domain.DeliveredTargets{}
	}
	f.records[eventID].Add(kind, key)
}

// recordsOf returns a copy of an event's stored records.
func (f *deliveryFake) recordsOf(eventID string) domain.DeliveredTargets {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	out := domain.DeliveredTargets{}
	for kind, keys := range f.records[eventID] {
		for key := range keys {
			out.Add(kind, key)
		}
	}
	return out
}

// recordWritesLog returns every write attempted, stored or not, as "event|kind|key".
func (f *deliveryFake) recordWritesLog() []string {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	return append([]string(nil), f.recordWrites...)
}

// recordReadsLog returns the event id of every read.
func (f *deliveryFake) recordReadsLog() []string {
	f.recMu.Lock()
	defer f.recMu.Unlock()
	return append([]string(nil), f.recordReads...)
}

// TestDeliveryFakeKnobs pins the fake's contract, so a test built on it measures the worker and not
// the fake: writes are stored and read back, each knob refuses as documented, and a refused write
// is still logged.
func TestDeliveryFakeKnobs(t *testing.T) {
	ctx := context.Background()
	f := &deliveryFake{}
	if got, err := f.OutboxDeliveredTargets(ctx, "e1"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("empty read = %v, %v; want a non-nil empty set", got, err)
	}
	f.seedRecord("e1", domain.TargetChannel, "c1")
	if err := f.RecordOutboxDelivery(ctx, "e1", domain.TargetWebhook, "w1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.OutboxDeliveredTargets(ctx, "e1"); !got.Has(domain.TargetChannel, "c1") || !got.Has(domain.TargetWebhook, "w1") {
		t.Fatalf("read %v, want the seeded and the written record", got)
	}

	boom := errors.New("boom")
	f.readErr = boom
	if _, err := f.OutboxDeliveredTargets(ctx, "e1"); !errors.Is(err, boom) {
		t.Fatalf("readErr: %v", err)
	}
	f.readErr = nil

	f.writeErr = boom
	if err := f.RecordOutboxDelivery(ctx, "e1", domain.TargetChannel, "c2"); !errors.Is(err, boom) {
		t.Fatalf("writeErr: %v", err)
	}
	f.writeErr = nil

	f.writeHook = func(_ context.Context, _ string, _ domain.DeliveryTargetKind, key string) error {
		if key == "c3" {
			return boom
		}
		return nil
	}
	if err := f.RecordOutboxDelivery(ctx, "e1", domain.TargetChannel, "c3"); !errors.Is(err, boom) {
		t.Fatalf("writeHook: %v", err)
	}
	f.writeHook = nil

	f.writeBlocks = true
	bctx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := f.RecordOutboxDelivery(bctx, "e1", domain.TargetChannel, "c4"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writeBlocks: %v", err)
	}
	f.writeBlocks = false

	f.writeDelay = time.Hour
	dctx, dcancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer dcancel()
	if err := f.RecordOutboxDelivery(dctx, "e1", domain.TargetChannel, "c5"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("writeDelay: %v", err)
	}

	f.writeDelay = 0

	// A cancelled context is refused by both calls, as pgx refuses it: nothing read, nothing stored,
	// though the write's hook still ran and both calls are logged.
	cctx, ccancel := context.WithCancel(ctx)
	ccancel()
	if got, err := f.OutboxDeliveredTargets(cctx, "e1"); !errors.Is(err, context.Canceled) || got != nil {
		t.Fatalf("read on a cancelled ctx = %v, %v; want nil, context.Canceled", got, err)
	}
	hooked := false
	f.writeHook = func(context.Context, string, domain.DeliveryTargetKind, string) error {
		hooked = true
		return nil
	}
	if err := f.RecordOutboxDelivery(cctx, "e1", domain.TargetChannel, "c6"); !errors.Is(err, context.Canceled) {
		t.Fatalf("write on a cancelled ctx: %v, want context.Canceled", err)
	}
	if !hooked {
		t.Fatal("writeHook not called before the cancelled ctx was refused")
	}
	f.writeHook = nil

	rec := f.recordsOf("e1")
	if len(rec[domain.TargetChannel]) != 1 || len(rec[domain.TargetWebhook]) != 1 {
		t.Fatalf("stored %v, want only c1 and w1 — a refused write stores nothing", rec)
	}
	if n := len(f.recordWritesLog()); n != 6 {
		t.Fatalf("writes logged = %d, want 6 (refused ones included)", n)
	}
	if n := len(f.recordReadsLog()); n != 4 {
		t.Fatalf("reads logged = %d, want 4 (refused ones included)", n)
	}
}

// FR-045 §4.4: the worker counts per-target outcomes through the registry it was given, when that
// registry counts them, and through a no-op otherwise — Metrics itself does not grow.
func TestTheWorkerPicksUpDeliveryRecordMetricsFromItsRegistry(t *testing.T) {
	var _ DeliveryRecordMetrics = (*metrics.Registry)(nil)

	reg := metrics.New(buildinfo.Info{}, "all")
	w := New(&fakeStore{}, nil, nil, reg, nil)
	if got, ok := w.recMetrics.(*metrics.Registry); !ok || got != reg {
		t.Fatalf("recMetrics = %T, want the registry passed to New", w.recMetrics)
	}
	for _, m := range []Metrics{nil, &fakeMetrics{}} {
		w := New(&fakeStore{}, nil, nil, m, nil)
		if _, ok := w.recMetrics.(noopDeliveryRecordMetrics); !ok {
			t.Fatalf("metrics %T: recMetrics = %T, want the no-op", m, w.recMetrics)
		}
		w.recMetrics.RecordOutboxTargetDelivery("channel", "sent") // never nil
		w.recMetrics.RecordOutboxDeliveryRecordError("read")
	}
}
