package store

// FR-045 §4.1, §4.2: the outbox_deliveries records — one per event and text target that accepted it.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// seedOutboxEvent inserts an outbox row of a legacy topic in the given status, last touched ago.
func seedOutboxEvent(t *testing.T, st *Store, status string, ago time.Duration) string {
	t.Helper()
	var id string
	if err := st.pool.QueryRow(t.Context(),
		`INSERT INTO outbox_events (topic, status, payload, attempts, last_error, next_attempt_at, updated_at)
		 VALUES ('monitor_transition', $1, '{}'::jsonb, 10, 'boom', now(), now() - make_interval(secs => $2))
		 RETURNING id::text`, status, int(ago.Seconds())).Scan(&id); err != nil {
		t.Fatalf("seed outbox %s: %v", status, err)
	}
	return id
}

func countOutboxDeliveries(t *testing.T, st *Store, eventID string) int {
	t.Helper()
	var n int
	if err := st.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM outbox_deliveries WHERE outbox_event_id = $1`, eventID).Scan(&n); err != nil {
		t.Fatalf("count records: %v", err)
	}
	return n
}

func mustRecordOutboxDelivery(t *testing.T, st *Store, eventID string, kind domain.DeliveryTargetKind, key string) {
	t.Helper()
	if err := st.RecordOutboxDelivery(t.Context(), eventID, kind, key); err != nil {
		t.Fatalf("record %s/%s: %v", kind, key, err)
	}
}

// TestOutboxDeliveriesAreRecordedAndReadBackByKind — §4.2: a record is read back under its kind; a
// second write of the same target is a no-op; an event without records reads as an empty set.
func TestOutboxDeliveriesAreRecordedAndReadBackByKind(t *testing.T) {
	st, ctx := outboxTestStore(t)
	ev := seedOutboxEvent(t, st, "pending", 0)
	other := seedOutboxEvent(t, st, "pending", 0)

	got, err := st.OutboxDeliveredTargets(ctx, ev)
	if err != nil {
		t.Fatalf("read empty: %v", err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("an event without records read %v, want a non-nil empty set", got)
	}

	sub := domain.SubscriberTargetKey("Case@example.org")
	mustRecordOutboxDelivery(t, st, ev, domain.TargetChannel, "c1")
	mustRecordOutboxDelivery(t, st, ev, domain.TargetChannel, "c2")
	mustRecordOutboxDelivery(t, st, ev, domain.TargetWebhook, "c1") // the same key under another kind
	mustRecordOutboxDelivery(t, st, ev, domain.TargetSubscriber, sub)
	mustRecordOutboxDelivery(t, st, ev, domain.TargetChannel, "c1") // a duplicate: ON CONFLICT DO NOTHING
	mustRecordOutboxDelivery(t, st, other, domain.TargetChannel, "c9")

	if n := countOutboxDeliveries(t, st, ev); n != 4 {
		t.Fatalf("records = %d, want 4 (the duplicate is a no-op)", n)
	}
	got, err = st.OutboxDeliveredTargets(ctx, ev)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	want := domain.DeliveredTargets{}
	want.Add(domain.TargetChannel, "c1")
	want.Add(domain.TargetChannel, "c2")
	want.Add(domain.TargetWebhook, "c1")
	want.Add(domain.TargetSubscriber, sub)
	if len(got) != len(want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	for kind, keys := range want {
		if len(got[kind]) != len(keys) {
			t.Fatalf("%s: %v, want %v", kind, got[kind], keys)
		}
		for key := range keys {
			if !got.Has(kind, key) {
				t.Fatalf("%s/%s missing from %v", kind, key, got)
			}
		}
	}
	if got.Has(domain.TargetChannel, "c9") {
		t.Fatal("another event's record was read")
	}
	// The table holds the hash, never the address (D2).
	var stored string
	if err := st.pool.QueryRow(ctx, `SELECT target_key FROM outbox_deliveries WHERE target_kind = 'subscriber'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != sub || strings.Contains(stored, "@") {
		t.Fatalf("stored subscriber key %q, want the hash %q", stored, sub)
	}
}

// TestARecordForAPurgedEventIsNotAnError — §4.2, I9 (last clause): a foreign-key violation on
// outbox_deliveries_event_fkey returns nil; any other refusal is returned.
func TestARecordForAPurgedEventIsNotAnError(t *testing.T) {
	st, ctx := outboxTestStore(t)
	ev := seedOutboxEvent(t, st, "delivered", 30*24*time.Hour)
	if n, err := st.PurgeDeliveredOutbox(ctx, 7*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("purge = %d, %v; want 1", n, err)
	}
	if err := st.RecordOutboxDelivery(ctx, ev, domain.TargetChannel, "c1"); err != nil {
		t.Fatalf("a record after its event was purged: %v, want nil", err)
	}
	if err := st.RecordOutboxDelivery(ctx, "8f0c2d4e-1b2a-4c3d-9e8f-0a1b2c3d4e5f", domain.TargetWebhook, "w1"); err != nil {
		t.Fatalf("a record for an event that never existed: %v, want nil", err)
	}
	var n int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM outbox_deliveries`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("records = %d (%v), want none", n, err)
	}

	// Not every refusal is absorbed: an unknown kind is refused by the CHECK and returned.
	live := seedOutboxEvent(t, st, "pending", 0)
	err := st.RecordOutboxDelivery(ctx, live, domain.DeliveryTargetKind("phone"), "c1")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "outbox_deliveries_kind_check" {
		t.Fatalf("unknown kind: %v, want the kind CHECK's 23514", err)
	}
}

// TestTheKindCheckRefusesAnUnknownKind — §4.1: the CHECK accepts exactly the three kinds.
func TestTheKindCheckRefusesAnUnknownKind(t *testing.T) {
	st, ctx := outboxTestStore(t)
	ev := seedOutboxEvent(t, st, "pending", 0)
	for _, kind := range []string{"channel", "webhook", "subscriber"} {
		if _, err := st.pool.Exec(ctx, `INSERT INTO outbox_deliveries (outbox_event_id, target_kind, target_key)
			VALUES ($1, $2, 'k')`, ev, kind); err != nil {
			t.Fatalf("%s refused: %v", kind, err)
		}
	}
	for _, kind := range []string{"phone", "Channel", "sms", ""} {
		_, err := st.pool.Exec(ctx, `INSERT INTO outbox_deliveries (outbox_event_id, target_kind, target_key)
			VALUES ($1, $2, 'k')`, ev, kind)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != "outbox_deliveries_kind_check" {
			t.Fatalf("kind %q: %v, want the CHECK's refusal", kind, err)
		}
	}
}

// TestOutboxDeliveriesLiveAsLongAsTheirEvent — D10, I9: a purged delivered event's records go with
// it; a dead event's records and a recent delivered event's stay.
func TestOutboxDeliveriesLiveAsLongAsTheirEvent(t *testing.T) {
	st, ctx := outboxTestStore(t)
	oldDelivered := seedOutboxEvent(t, st, "delivered", 30*24*time.Hour)
	recentDelivered := seedOutboxEvent(t, st, "delivered", time.Hour)
	oldDead := seedOutboxEvent(t, st, "dead", 30*24*time.Hour)
	for _, ev := range []string{oldDelivered, recentDelivered, oldDead} {
		mustRecordOutboxDelivery(t, st, ev, domain.TargetChannel, "c1")
		mustRecordOutboxDelivery(t, st, ev, domain.TargetWebhook, "w1")
	}
	if n, err := st.PurgeDeliveredOutbox(ctx, 7*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("purge = %d, %v; want 1", n, err)
	}
	if n := countOutboxDeliveries(t, st, oldDelivered); n != 0 {
		t.Fatalf("the purged event kept %d records", n)
	}
	if n := countOutboxDeliveries(t, st, recentDelivered); n != 2 {
		t.Fatalf("the recent delivered event has %d records, want 2", n)
	}
	if n := countOutboxDeliveries(t, st, oldDead); n != 2 {
		t.Fatalf("the dead event has %d records, want 2 — dead rows are never purged", n)
	}
}

// TestAReplayKeepsTheRecords — D7, I9: ReplayDeadOutbox and ReplayAllDeadOutbox leave an event's
// records in place, so the replay goes only to the targets without one.
func TestAReplayKeepsTheRecords(t *testing.T) {
	st, ctx := outboxTestStore(t)
	one := seedOutboxEvent(t, st, "dead", time.Hour)
	two := seedOutboxEvent(t, st, "dead", time.Hour)
	three := seedOutboxEvent(t, st, "dead", time.Hour)
	mustRecordOutboxDelivery(t, st, one, domain.TargetChannel, "c1")
	mustRecordOutboxDelivery(t, st, two, domain.TargetWebhook, "w1")
	mustRecordOutboxDelivery(t, st, two, domain.TargetSubscriber, domain.SubscriberTargetKey("a@x.org"))
	mustRecordOutboxDelivery(t, st, three, domain.TargetChannel, "c3")

	if _, err := st.ReplayDeadOutbox(ctx, one, fixtureActor); err != nil {
		t.Fatalf("replay one: %v", err)
	}
	if n := countOutboxDeliveries(t, st, one); n != 1 {
		t.Fatalf("after ReplayDeadOutbox the event has %d records, want 1", n)
	}
	if n, err := st.ReplayAllDeadOutbox(ctx, fixtureActor); err != nil || n != 2 {
		t.Fatalf("replay all = %d, %v; want 2", n, err)
	}
	for ev, want := range map[string]int{one: 1, two: 2, three: 1} {
		if n := countOutboxDeliveries(t, st, ev); n != want {
			t.Fatalf("after ReplayAllDeadOutbox event %s has %d records, want %d", ev, n, want)
		}
	}
	got, err := st.OutboxDeliveredTargets(ctx, two)
	if err != nil || !got.Has(domain.TargetWebhook, "w1") || !got.Has(domain.TargetSubscriber, domain.SubscriberTargetKey("a@x.org")) {
		t.Fatalf("the replayed event's records read %v (%v)", got, err)
	}
}

// TestListDeadOutboxCountsTheRecords — §4.4: delivered_targets is the number of the event's records,
// 0 for an event without any, and 0 for an event that has phone deliveries only.
func TestListDeadOutboxCountsTheRecords(t *testing.T) {
	w := newPhoneChannelWorld(t)
	st, ctx := w.st, w.ctx
	three := seedOutboxEvent(t, st, "dead", time.Minute)
	none := seedOutboxEvent(t, st, "dead", 2*time.Minute)
	phoneOnly := seedOutboxEvent(t, st, "dead", 3*time.Minute)
	pending := seedOutboxEvent(t, st, "pending", 0)
	mustRecordOutboxDelivery(t, st, three, domain.TargetChannel, "c1")
	mustRecordOutboxDelivery(t, st, three, domain.TargetWebhook, "w1")
	mustRecordOutboxDelivery(t, st, three, domain.TargetSubscriber, domain.SubscriberTargetKey("a@x.org"))
	mustRecordOutboxDelivery(t, st, pending, domain.TargetChannel, "c1")

	ch := w.numberChannel(t, domain.ChannelSMS, "+905551236869")
	if _, err := st.pool.Exec(ctx, `INSERT INTO phone_deliveries (project_id, channel_id, outbox_event_id, number_hash,
		    number_masked, kind, alert_kind, reason, segments, attempts)
		VALUES ($1, $2, $3, 'h', '+90•••••6869', 'sms', 'down', 'sent', 1, 1)`, w.project, ch.ID, phoneOnly); err != nil {
		t.Fatalf("seed phone delivery: %v", err)
	}

	dead, err := st.ListDeadOutbox(ctx, 100)
	if err != nil {
		t.Fatalf("list dead: %v", err)
	}
	got := map[string]int{}
	for _, e := range dead {
		got[e.ID] = e.DeliveredTargets
	}
	want := map[string]int{three: 3, none: 0, phoneOnly: 0}
	if len(got) != len(want) {
		t.Fatalf("listed %v, want the three dead events %v", got, want)
	}
	for id, n := range want {
		if g, ok := got[id]; !ok || g != n {
			t.Fatalf("event %s: delivered_targets %d (listed %v), want %d", id, g, ok, n)
		}
	}
}

// TestOutboxDeliveriesSchema — §4.1: the named constraints, no index but the primary key's, and a
// Down migration that drops the table (run in a transaction that is rolled back).
func TestOutboxDeliveriesSchema(t *testing.T) {
	st, ctx := outboxTestStore(t)
	var names []string
	if err := st.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(conname::text ORDER BY conname), '{}')
		FROM pg_constraint WHERE conrelid = 'outbox_deliveries'::regclass`).Scan(&names); err != nil {
		t.Fatal(err)
	}
	if strings.Join(names, ",") != "outbox_deliveries_event_fkey,outbox_deliveries_kind_check,outbox_deliveries_pkey" {
		t.Fatalf("constraints = %v", names)
	}
	var indexes []string
	if err := st.pool.QueryRow(ctx, `SELECT COALESCE(array_agg(indexname::text), '{}') FROM pg_indexes
		WHERE tablename = 'outbox_deliveries'`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	if strings.Join(indexes, ",") != "outbox_deliveries_pkey" {
		t.Fatalf("indexes = %v, want the primary key's only", indexes)
	}
	var cascade string
	if err := st.pool.QueryRow(ctx, `SELECT confdeltype::text FROM pg_constraint
		WHERE conname = 'outbox_deliveries_event_fkey'`).Scan(&cascade); err != nil || cascade != "c" {
		t.Fatalf("the event key's ON DELETE = %q (%v), want CASCADE", cascade, err)
	}

	raw, err := migrationsFS.ReadFile("migrations/00123_outbox_deliveries.sql")
	if err != nil {
		t.Fatal(err)
	}
	_, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("migration has no Down section")
	}
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, down); err != nil {
		t.Fatalf("Down: %v", err)
	}
	var reg *string
	if err := tx.QueryRow(ctx, `SELECT to_regclass('outbox_deliveries')::text`).Scan(&reg); err != nil || reg != nil {
		t.Fatalf("after Down the table is %v (%v), want gone", reg, err)
	}
	if _, err := tx.Exec(ctx, down); err != nil {
		t.Fatalf("Down twice (IF EXISTS): %v", err)
	}
}
