package store

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/domain"
)

// FR-041b — migration 00121: the part-(b) phone schema (spec §8 rows marked (b), §5.1–§5.5; R1–R3, R26).

// routeKeyRe is a route key's shape (§5.1, R2): 22 characters of [A-Za-z0-9].
var routeKeyRe = regexp.MustCompile(`^[A-Za-z0-9]{22}$`)

// probeCtx is a context long enough for a probe database's full migration under -race; the schema
// store's own context is 60 s, shared by everything a test does.
func probeCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	return ctx
}

// columnsOf reads table's columns as "type nullable default" by name.
func columnsOf(t *testing.T, ctx context.Context, db *sql.DB, table string) map[string]string {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
		SELECT column_name, data_type || ' ' || is_nullable || ' ' || COALESCE(column_default, '-')
		  FROM information_schema.columns WHERE table_schema = 'public' AND table_name = $1`, table)
	if err != nil {
		t.Fatalf("columns of %s: %v", table, err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var name, shape string
		if err := rows.Scan(&name, &shape); err != nil {
			t.Fatal(err)
		}
		out[name] = shape
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// schemaFingerprint is every column, constraint, index and function of the public schema, one line
// each and sorted: two databases with the same fingerprint have the same shape.
func schemaFingerprint(t *testing.T, ctx context.Context, db *sql.DB) string {
	t.Helper()
	rows, err := db.QueryContext(ctx, `
		SELECT 'column ' || table_name || '.' || column_name || ' ' || data_type || ' ' || is_nullable
		       || ' ' || COALESCE(column_default, '-')
		  FROM information_schema.columns WHERE table_schema = 'public'
		UNION ALL
		SELECT 'constraint ' || conrelid::regclass::text || ' ' || conname || ' ' || pg_get_constraintdef(oid)
		  FROM pg_constraint WHERE connamespace = 'public'::regnamespace
		UNION ALL
		SELECT 'index ' || indexdef FROM pg_indexes WHERE schemaname = 'public'
		UNION ALL
		SELECT 'function ' || p.oid::regprocedure::text FROM pg_proc p WHERE p.pronamespace = 'public'::regnamespace
		ORDER BY 1`)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

// linesMissingFrom is every line of a that b lacks, one per line.
func linesMissingFrom(a, b string) string {
	have := map[string]bool{}
	for _, l := range strings.Split(b, "\n") {
		have[l] = true
	}
	var out []string
	for _, l := range strings.Split(a, "\n") {
		if !have[l] {
			out = append(out, l)
		}
	}
	return strings.Join(out, "\n")
}

// seedProbeDelivery writes, at 00120, an incident, an sms channel and one delivery row of it.
func seedProbeDelivery(t *testing.T, ctx context.Context, db *sql.DB, projID string) (incID, deliveryID string) {
	t.Helper()
	if err := db.QueryRowContext(ctx, `
		INSERT INTO incidents (project_id, title, status, impact, source)
		VALUES ($1, 'checkout down', 'investigating', 'major', 'auto') RETURNING id::text`, projID).Scan(&incID); err != nil {
		t.Fatalf("incident: %v", err)
	}
	var chID string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO notification_channels (project_id, type, name, recipient, number_enc, number_hash, number_masked)
		VALUES ($1, 'sms', 'pager', 'number', 'enc', 'hash', '+1•••••0147') RETURNING id::text`, projID).Scan(&chID); err != nil {
		t.Fatalf("channel: %v", err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO phone_deliveries (project_id, channel_id, incident_id, number_hash, kind, alert_kind, reason)
		VALUES ($1, $2, $3, 'hash', 'sms', 'monitor_down', 'sent') RETURNING id::text`, projID, chID, incID).Scan(&deliveryID); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	return incID, deliveryID
}

// The upgrade over a database part (a) wrote: every new column with its type, nullability and
// default; existing rows read as "no code, no callback, no retry, never snoozed"; the instance route
// key exists exactly when the telephony group was already saved (R2).
func TestPhoneAlertsBMigrationShape(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	for _, saved := range []bool{false, true} {
		t.Run(fmt.Sprintf("group saved=%v", saved), func(t *testing.T) {
			ctx := probeCtx(t)
			db, _, cleanup := probeDatabaseAt(t, st, ctx, "phonebshape", 120)
			defer cleanup()
			projID := seedProbeProject(t, ctx, db)
			incID, deliveryID := seedProbeDelivery(t, ctx, db, projID)
			if saved {
				if _, err := db.ExecContext(ctx, `
					INSERT INTO instance_settings (id, telephony, telephony_provider)
					VALUES (true, '{"configured": true, "provider": "twilio"}', 'twilio')`); err != nil {
					t.Fatalf("saved telephony group: %v", err)
				}
			} else if _, err := db.ExecContext(ctx, `INSERT INTO instance_settings (id) VALUES (true)`); err != nil {
				t.Fatalf("settings row: %v", err)
			}

			if err := goose.UpToContext(ctx, db, "migrations", 121); err != nil {
				t.Fatalf("up to 121: %v", err)
			}

			const ts = "timestamp with time zone YES -"
			want := map[string]map[string]string{
				"phone_deliveries": {
					"ack_code": "text YES -", "ack_open": "boolean NO false", "callback_status": "text YES -",
					"duration_s": "integer YES -", "retry_at": ts, "retry_claimed_at": ts, "retry_of": "uuid YES -",
					"sms_subject_name": "text YES -",
				},
				"incidents": {
					"escalation_snoozed_at": ts, "escalation_snoozed_until": ts,
					"escalation_paused_total":   "interval NO '00:00:00'::interval",
					"escalation_paused_at_step": "interval NO '00:00:00'::interval",
					"monitor_seq":               "bigint YES -",
				},
			}
			for table, cols := range want {
				got := columnsOf(t, ctx, db, table)
				for col, shape := range cols {
					if got[col] != shape {
						t.Errorf("%s.%s = %q, want %q", table, col, got[col], shape)
					}
				}
			}
			exact := map[string]map[string]string{
				"phone_actions": {
					"id": "uuid NO gen_random_uuid()", "project_id": "uuid NO -", "incident_id": "uuid NO -",
					"user_id": "uuid YES -", "delivery_id": "uuid YES -", "action": "text NO -", "via": "text NO -",
					"minutes": "integer YES -", "created_at": "timestamp with time zone NO now()",
				},
				"telephony_routes": {"route_key": "text NO -", "scope": "text NO -", "project_id": "uuid YES -"},
			}
			for table, cols := range exact {
				got := columnsOf(t, ctx, db, table)
				if len(got) != len(cols) {
					t.Errorf("%s has columns %v, want exactly %v", table, got, cols)
				}
				for col, shape := range cols {
					if got[col] != shape {
						t.Errorf("%s.%s = %q, want %q", table, col, got[col], shape)
					}
				}
			}

			// The partial indexes (§8 and the code and retry lookups).
			fp := schemaFingerprint(t, ctx, db)
			for _, idx := range []string{
				"index CREATE UNIQUE INDEX phone_deliveries_ack_code_key ON public.phone_deliveries USING btree (number_hash, ack_code) WHERE ack_open",
				"index CREATE INDEX phone_deliveries_ack_open_idx ON public.phone_deliveries USING btree (created_at) WHERE ack_open",
				"index CREATE INDEX phone_deliveries_retry_due_idx ON public.phone_deliveries USING btree (retry_at) WHERE ((retry_at IS NOT NULL) AND (retry_claimed_at IS NULL))",
				"index CREATE UNIQUE INDEX phone_deliveries_retry_of_key ON public.phone_deliveries USING btree (retry_of)",
				"index CREATE INDEX phone_actions_incident_idx ON public.phone_actions USING btree (incident_id, created_at)",
				"index CREATE UNIQUE INDEX telephony_routes_instance_key ON public.telephony_routes USING btree (scope) WHERE (scope = 'instance'::text)",
				"index CREATE UNIQUE INDEX telephony_routes_project_id_key ON public.telephony_routes USING btree (project_id)",
			} {
				if !strings.Contains(fp, idx+"\n") && !strings.HasSuffix(fp, idx) {
					t.Errorf("missing %s", idx)
				}
			}

			// Existing rows: no code, closed, no callback, no retry; the incident never snoozed.
			var ackOpen bool
			var nulls int
			if err := db.QueryRowContext(ctx, `
				SELECT ack_open,
				       num_nulls(ack_code, callback_status, duration_s, retry_at, retry_claimed_at, retry_of, sms_subject_name)
				  FROM phone_deliveries WHERE id = $1`, deliveryID).Scan(&ackOpen, &nulls); err != nil {
				t.Fatal(err)
			}
			if ackOpen || nulls != 7 {
				t.Errorf("existing delivery: ack_open=%v, %d of 7 new columns NULL", ackOpen, nulls)
			}
			var total, atStep int64
			var snoozeNulls int
			if err := db.QueryRowContext(ctx, `
				SELECT EXTRACT(EPOCH FROM escalation_paused_total)::bigint,
				       EXTRACT(EPOCH FROM escalation_paused_at_step)::bigint,
				       num_nulls(escalation_snoozed_at, escalation_snoozed_until, monitor_seq)
				  FROM incidents WHERE id = $1`, incID).Scan(&total, &atStep, &snoozeNulls); err != nil {
				t.Fatal(err)
			}
			if total != 0 || atStep != 0 || snoozeNulls != 3 {
				t.Errorf("existing incident: paused_total=%d paused_at_step=%d, %d of 3 snooze and sequence columns NULL", total, atStep, snoozeNulls)
			}
			if _, err := db.ExecContext(ctx, `
				INSERT INTO incidents (project_id, title, status, impact, source)
				VALUES ($1, 'older binary', 'investigating', 'minor', 'manual')`, projID); err != nil {
				t.Errorf("an incident insert that names no new column: %v", err)
			}

			// R2: a key only for a group that was saved — before the first save there is none.
			rows, err := db.QueryContext(ctx, `SELECT route_key, scope, project_id IS NULL FROM telephony_routes`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			var n int
			for rows.Next() {
				var key, scope string
				var noProject bool
				if err := rows.Scan(&key, &scope, &noProject); err != nil {
					t.Fatal(err)
				}
				n++
				if !routeKeyRe.MatchString(key) || scope != "instance" || !noProject {
					t.Errorf("route row key-shaped=%v scope=%q no project=%v", routeKeyRe.MatchString(key), scope, noProject)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if wantRoutes := map[bool]int{false: 0, true: 1}[saved]; n != wantRoutes {
				t.Errorf("%d route rows, want %d", n, wantRoutes)
			}
		})
	}
}

// Every (b) guard refuses what it exists to refuse, and accepts its neighbour.
func TestPhoneAlertsBGuards(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	projectID, monitorID, _ := seedService(t, st, ctx)
	var userID, chID, incID string
	if err := st.pool.QueryRow(ctx,
		`INSERT INTO users (email, display_name) VALUES ('ops@example.com','Ops') RETURNING id`).Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `INSERT INTO notification_channels (project_id, type, name, recipient, recipient_user_id)
		VALUES ($1,'sms','ops','user',$2) RETURNING id`, projectID, userID).Scan(&chID); err != nil {
		t.Fatal(err)
	}
	if err := st.pool.QueryRow(ctx, `INSERT INTO incidents (project_id, title, status, impact, source)
		VALUES ($1,'checkout down','investigating','major','auto') RETURNING id`, projectID).Scan(&incID); err != nil {
		t.Fatal(err)
	}

	deliver := func(kind string, cols map[string]any) (string, error) {
		names := []string{"project_id", "channel_id", "monitor_id", "user_id", "number_hash", "kind", "alert_kind", "reason"}
		args := []any{projectID, chID, monitorID, userID, "h1", kind, "monitor_down", "sent"}
		for k, v := range cols {
			replaced := false
			for i, n := range names {
				if n == k {
					args[i], replaced = v, true
				}
			}
			if !replaced {
				names = append(names, k)
				args = append(args, v)
			}
		}
		ph := make([]string, len(args))
		for i := range ph {
			ph[i] = fmt.Sprintf("$%d", i+1)
		}
		var id string
		err := st.pool.QueryRow(ctx, `INSERT INTO phone_deliveries (`+strings.Join(names, ",")+`) VALUES (`+
			strings.Join(ph, ",")+`) RETURNING id`, args...).Scan(&id)
		return id, err
	}
	must := func(what, kind string, cols map[string]any) string {
		t.Helper()
		id, err := deliver(kind, cols)
		if err != nil {
			t.Fatalf("%s refused: %v", what, err)
		}
		return id
	}
	refused := func(what string, err error, code, name string) {
		t.Helper()
		pgCheck(t, what, err, code, name)
	}

	// The ACK code (§5.2): six digits, on an SMS row only, open only with a code, unique while open.
	sms := must("an open code", "sms", map[string]any{"ack_code": "482193", "ack_open": true})
	must("the same code closed for the same number", "sms", map[string]any{"ack_code": "482193", "ack_open": false})
	must("the same code open for another number", "sms", map[string]any{"ack_code": "482193", "ack_open": true, "number_hash": "h2"})
	_, err := deliver("sms", map[string]any{"ack_code": "482193", "ack_open": true})
	refused("a second open (number, code)", err, "23505", "phone_deliveries_ack_code_key")
	_, err = deliver("sms", map[string]any{"ack_open": true})
	refused("open without a code", err, "23514", "phone_deliveries_ack_open_chk")
	_, err = deliver("sms", map[string]any{"ack_code": "48219"})
	refused("a 5-digit code", err, "23514", "phone_deliveries_ack_code_chk")
	_, err = deliver("sms", map[string]any{"ack_code": "48219a"})
	refused("a code with a letter", err, "23514", "phone_deliveries_ack_code_chk")
	_, err = deliver("voice", map[string]any{"ack_code": "551020"})
	refused("a code on a voice row", err, "23514", "phone_deliveries_ack_kind_chk")
	if _, err := st.pool.Exec(ctx, `UPDATE phone_deliveries SET ack_open = false WHERE id = $1`, sms); err != nil {
		t.Fatalf("closing a code: %v", err)
	}
	must("a code reissued after the first closed", "sms", map[string]any{"ack_code": "482193", "ack_open": true})

	// The provider's callback (§5.1, R22): D34's shape, a non-negative duration.
	must("a callback status", "voice", map[string]any{"callback_status": "no-answer", "duration_s": 0})
	_, err = deliver("voice", map[string]any{"callback_status": "no answer!"})
	refused("a callback status that is text", err, "23514", "phone_deliveries_callback_status_chk")
	_, err = deliver("voice", map[string]any{"callback_status": strings.Repeat("x", 33)})
	refused("a callback status of 33 characters", err, "23514", "phone_deliveries_callback_status_chk")
	_, err = deliver("voice", map[string]any{"duration_s": -1})
	refused("a negative duration", err, "23514", "phone_deliveries_duration_chk")

	// The subject's name as the coded SMS rendered it (§5.2 revision 12): an SMS's, never empty, at most
	// what four segments can carry.
	must("a subject as sent", "sms", map[string]any{"sms_subject_name": "payments-..."})
	must("a subject of the longest SMS", "sms", map[string]any{"sms_subject_name": strings.Repeat("ж", domain.PhoneSMSSubjectMaxRunes)})
	_, err = deliver("sms", map[string]any{"sms_subject_name": ""})
	refused("an empty subject", err, "23514", "phone_deliveries_sms_subject_chk")
	_, err = deliver("sms", map[string]any{"sms_subject_name": strings.Repeat("x", domain.PhoneSMSSubjectMaxRunes+1)})
	refused("a subject longer than four segments", err, "23514", "phone_deliveries_sms_subject_chk")
	_, err = deliver("voice", map[string]any{"sms_subject_name": "payments-api"})
	refused("a subject on a voice row", err, "23514", "phone_deliveries_sms_subject_chk")

	// The retry (§5.4): one child per parent; a child of an unknown row is refused.
	parent := must("a parent call", "voice", map[string]any{"callback_status": "busy", "retry_at": time.Now().Add(2 * time.Minute)})
	child := must("its retry", "voice", map[string]any{"retry_of": parent})
	_, err = deliver("voice", map[string]any{"retry_of": parent})
	refused("a second child of one parent", err, "23505", "phone_deliveries_retry_of_key")
	_, err = deliver("voice", map[string]any{"retry_of": "00000000-0000-0000-0000-000000000000"})
	refused("a child of no row", err, "23503", "")

	// The reason set (§4.5): incident_settled joins; a word outside the set does not (part (c)'s two
	// reasons are 00122's, asserted in phoneschema_c_internal_test.go).
	must("incident_settled", "voice", map[string]any{"reason": domain.PhoneReasonIncidentSettled, "retry_of": child})
	_, err = deliver("voice", map[string]any{"reason": "acknowledged"})
	refused("reason acknowledged", err, "23514", "phone_deliveries_reason_chk")

	// The snooze columns of an incident (§5.3) come and go as a pair, and a pause is never negative.
	_, err = st.pool.Exec(ctx, `UPDATE incidents SET escalation_snoozed_at = now() WHERE id = $1`, incID)
	refused("a snooze start without its end", err, "23514", "incidents_escalation_snooze_chk")
	_, err = st.pool.Exec(ctx, `UPDATE incidents SET escalation_paused_total = interval '-1 second' WHERE id = $1`, incID)
	refused("a negative pause", err, "23514", "incidents_escalation_pause_chk")
	if _, err := st.pool.Exec(ctx, `UPDATE incidents SET escalation_snoozed_at = now(),
		escalation_snoozed_until = now() + interval '30 minutes', escalation_paused_total = interval '20 minutes',
		escalation_paused_at_step = interval '20 minutes' WHERE id = $1`, incID); err != nil {
		t.Fatalf("a snooze: %v", err)
	}

	// phone_actions (§5.5, R26).
	act := func(action, via string, minutes any, delivery any) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO phone_actions (project_id, incident_id, user_id, delivery_id, action, via, minutes)
			VALUES ($1,$2,$3,$4,$5,$6,$7)`, projectID, incID, userID, delivery, action, via, minutes)
		return err
	}
	for _, ok := range []struct {
		action, via string
		minutes     any
	}{{"ack", "sms", nil}, {"ack", "voice", nil}, {"snooze", "voice", 30}, {"snooze", "sms", 1}, {"snooze", "sms", 120}} {
		if err := act(ok.action, ok.via, ok.minutes, sms); err != nil {
			t.Fatalf("%s via %s (%v) refused: %v", ok.action, ok.via, ok.minutes, err)
		}
	}
	refused("a snooze without minutes", act("snooze", "sms", nil, sms), "23514", "phone_actions_minutes_chk")
	refused("an ack with minutes", act("ack", "sms", 5, sms), "23514", "phone_actions_minutes_chk")
	refused("a snooze of 0 minutes", act("snooze", "sms", 0, sms), "23514", "phone_actions_minutes_range_chk")
	refused("a snooze of 121 minutes", act("snooze", "sms", 121, sms), "23514", "phone_actions_minutes_range_chk")
	refused("action mute", act("mute", "sms", nil, sms), "23514", "phone_actions_action_chk")
	refused("via email", act("ack", "email", nil, sms), "23514", "phone_actions_via_chk")

	// telephony_routes (R3): one instance key, one key per project, the key's shape.
	key := func(c string) string { return strings.Repeat(c+"b3", 7) + "Z" }
	route := func(k, scope string, project any) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO telephony_routes (route_key, scope, project_id) VALUES ($1,$2,$3)`, k, scope, project)
		return err
	}
	if err := route(key("A"), "instance", nil); err != nil {
		t.Fatalf("an instance route: %v", err)
	}
	refused("a second instance route", route(key("B"), "instance", nil), "23505", "telephony_routes_instance_key")
	refused("a project route without a project", route(key("C"), "project", nil), "23514", "telephony_routes_scope_chk")
	refused("an instance route with a project", route(key("D"), "instance", projectID), "23514", "telephony_routes_scope_chk")
	refused("scope org", route(key("E"), "org", nil), "23514", "")
	refused("a 21-character key", route(key("F")[:21], "project", projectID), "23514", "telephony_routes_key_chk")
	refused("a key with a dash", route(key("G")[:21]+"-", "project", projectID), "23514", "telephony_routes_key_chk")
	if err := route(key("H"), "project", projectID); err != nil {
		t.Fatalf("a project route: %v", err)
	}
	refused("a second route of one project", route(key("J"), "project", projectID), "23505", "telephony_routes_project_id_key")
	refused("the same key twice", route(key("H"), "instance", nil), "23505", "")

	// R26: an action outlives its delivery row and its user; it goes with its incident. A child
	// outlives its parent.
	if _, err := st.pool.Exec(ctx, `DELETE FROM phone_deliveries WHERE id IN ($1, $2)`, sms, parent); err != nil {
		t.Fatalf("delete deliveries: %v", err)
	}
	if _, err := st.pool.Exec(ctx, `DELETE FROM users WHERE id = $1`, userID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	var actions, withDelivery, withUser int
	var retryOf sql.NullString
	if err := st.pool.QueryRow(ctx, `SELECT count(*), count(delivery_id), count(user_id) FROM phone_actions`).Scan(&actions, &withDelivery, &withUser); err != nil {
		t.Fatal(err)
	}
	if actions != 5 || withDelivery != 0 || withUser != 0 {
		t.Fatalf("after the delivery and user deletes: %d actions, %d with a delivery, %d with a user; want 5, 0, 0", actions, withDelivery, withUser)
	}
	if err := st.pool.QueryRow(ctx, `SELECT retry_of FROM phone_deliveries WHERE id = $1`, child).Scan(&retryOf); err != nil || retryOf.Valid {
		t.Fatalf("the child after its parent's delete: retry_of=%v err=%v", retryOf, err)
	}
	if _, err := st.pool.Exec(ctx, `DELETE FROM incidents WHERE id = $1`, incID); err != nil {
		t.Fatalf("delete incident: %v", err)
	}
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM phone_actions`).Scan(&actions); err != nil || actions != 0 {
		t.Fatalf("%d actions outlived their incident (err %v)", actions, err)
	}
	if _, err := st.pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projectID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	var routes int
	if err := st.pool.QueryRow(ctx, `SELECT count(*) FROM telephony_routes WHERE scope = 'project'`).Scan(&routes); err != nil || routes != 0 {
		t.Fatalf("%d project routes outlived their project (err %v)", routes, err)
	}
}

// instanceRouteKeyTx: "" before the first save of the group, the key once one exists; on the pool and
// inside a transaction alike.
func TestPhoneAlertsBInstanceRouteKey(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	if got, err := instanceRouteKeyTx(ctx, st.pool); err != nil || got != "" {
		t.Fatalf("no key yet: %q, %v", got, err)
	}
	k := strings.Repeat("Qx7", 7) + "m"
	if _, err := st.pool.Exec(ctx, `INSERT INTO telephony_routes (route_key, scope) VALUES ($1, 'instance')`, k); err != nil {
		t.Fatal(err)
	}
	tx, err := st.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if got, err := instanceRouteKeyTx(ctx, tx); err != nil || got != k {
		t.Fatalf("instance key in a transaction: %q, %v", got, err)
	}
}

// The Down refuses while a row carries the (b) reason (R1), and otherwise returns the 00120 shape
// exactly; the Up then runs again.
func TestPhoneAlertsBMigrationGoesDown(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "phonebdown", 120)
	defer cleanup()
	before := schemaFingerprint(t, ctx, db)
	projID := seedProbeProject(t, ctx, db)
	_, deliveryID := seedProbeDelivery(t, ctx, db, projID)

	if err := goose.UpToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("up to 121: %v", err)
	}
	if schemaFingerprint(t, ctx, db) == before {
		t.Fatal("00121 changed nothing")
	}
	if _, err := db.ExecContext(ctx, `UPDATE phone_deliveries SET reason = 'incident_settled' WHERE id = $1`, deliveryID); err != nil {
		t.Fatalf("incident_settled at 121: %v", err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 120); err == nil {
		t.Fatal("the Down ran while an incident_settled row exists")
	}
	if _, err := db.ExecContext(ctx, `UPDATE phone_deliveries SET reason = 'sent' WHERE id = $1`, deliveryID); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 120); err != nil {
		t.Fatalf("down to 120: %v", err)
	}
	if after := schemaFingerprint(t, ctx, db); after != before {
		t.Fatalf("the Down left a shape other than 00120's:\n--- only at 120\n%s\n--- only after the Down\n%s",
			linesMissingFrom(before, after), linesMissingFrom(after, before))
	}
	if _, err := db.ExecContext(ctx, `UPDATE phone_deliveries SET reason = 'incident_settled' WHERE id = $1`, deliveryID); err == nil {
		t.Fatal("the Down left incident_settled in the reason check")
	}
	if err := goose.UpToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("up again: %v", err)
	}
}

// §8 revision 13 (P1-3): the Down refuses while there is something to lose — a phone_actions row, an
// incident with a snooze or an accumulated pause, a delivery closed as incident_settled — each with a
// message that says what to delete, and before anything is dropped; with none of them it runs, leaves
// 00120's shape, and the Up runs again.
func TestPhoneAlertsBMigrationDownRefusesWhatPeopleDid(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "phonebdownrefuse", 120)
	defer cleanup()
	before := schemaFingerprint(t, ctx, db)
	projID := seedProbeProject(t, ctx, db)
	incID, deliveryID := seedProbeDelivery(t, ctx, db, projID)
	if err := goose.UpToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("up to 121: %v", err)
	}
	at121 := schemaFingerprint(t, ctx, db)

	exec := func(t *testing.T, sql string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	for _, c := range []struct {
		name, set string
		args      []any
		clear     string
		says      string // what the refusal names
	}{
		{"a phone action row",
			`INSERT INTO phone_actions (project_id, incident_id, action, via) VALUES ($1, $2, 'ack', 'sms')`,
			[]any{projID, incID}, `DELETE FROM phone_actions`, "phone_actions"},
		{"a snoozed incident",
			`UPDATE incidents SET escalation_snoozed_at = now(), escalation_snoozed_until = now() + interval '30 minutes' WHERE id = $1`,
			[]any{incID}, `UPDATE incidents SET escalation_snoozed_at = NULL, escalation_snoozed_until = NULL`, "snooze"},
		{"a paused total",
			`UPDATE incidents SET escalation_paused_total = interval '10 minutes' WHERE id = $1`,
			[]any{incID}, `UPDATE incidents SET escalation_paused_total = interval '0'`, "pause"},
		{"a pause at the current step",
			`UPDATE incidents SET escalation_paused_at_step = interval '10 minutes' WHERE id = $1`,
			[]any{incID}, `UPDATE incidents SET escalation_paused_at_step = interval '0'`, "pause"},
		{"an incident_settled row",
			`UPDATE phone_deliveries SET reason = 'incident_settled' WHERE id = $1`,
			[]any{deliveryID}, `UPDATE phone_deliveries SET reason = 'sent'`, "incident_settled"},
	} {
		t.Run(c.name, func(t *testing.T) {
			exec(t, c.set, c.args...)
			err := goose.DownToContext(ctx, db, "migrations", 120)
			if err == nil {
				t.Fatalf("the Down ran with %s", c.name)
			}
			if !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "first") {
				t.Fatalf("the Down's refusal %q does not say what to delete (%s)", err, c.says)
			}
			if got := schemaFingerprint(t, ctx, db); got != at121 {
				t.Fatalf("a refused Down changed the schema:\n--- only at 121\n%s\n--- only after\n%s",
					linesMissingFrom(at121, got), linesMissingFrom(got, at121))
			}
			exec(t, c.clear)
		})
	}

	if err := goose.DownToContext(ctx, db, "migrations", 120); err != nil {
		t.Fatalf("down to 120 with nothing to lose: %v", err)
	}
	if after := schemaFingerprint(t, ctx, db); after != before {
		t.Fatalf("the Down left a shape other than 00120's:\n--- only at 120\n%s\n--- only after the Down\n%s",
			linesMissingFrom(before, after), linesMissingFrom(after, before))
	}
	if err := goose.UpToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("up again: %v", err)
	}
}
