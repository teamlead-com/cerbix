package store

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"

	"github.com/teamlead-com/cerbix/internal/domain"
	"github.com/teamlead-com/cerbix/internal/secret"
	"github.com/teamlead-com/cerbix/internal/testdb"
)

// FR-041c — migration 00122: the part-(c) phone schema (spec §8 rows marked (c), §4.5, §6.1, §6.3,
// §6.5; PLAN T1, L1–L3).

// seedProbeFallback writes, at 00121, a slack channel of projID — what a phone channel will name as
// its fallback once 00122 is applied.
func seedProbeFallback(t *testing.T, ctx context.Context, db *sql.DB, projID string) string {
	t.Helper()
	var id string
	if err := db.QueryRowContext(ctx, `
		INSERT INTO notification_channels (project_id, type, name, config)
		VALUES ($1, 'slack', 'team', '{"webhook_url":"https://hooks.example/x"}') RETURNING id::text`, projID).Scan(&id); err != nil {
		t.Fatalf("fallback channel: %v", err)
	}
	return id
}

// The upgrade over a database part (b) wrote: every new column with its type, nullability and
// default; existing rows read as "no fallback, sent through the instance's account"; the two new
// tables exactly as §6.1/§6.5 need them.
func TestPhoneAlertsCMigrationShape(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "phonecshape", 121)
	defer cleanup()
	projID := seedProbeProject(t, ctx, db)
	_, deliveryID := seedProbeDelivery(t, ctx, db, projID)

	if err := goose.UpToContext(ctx, db, "migrations", 122); err != nil {
		t.Fatalf("up to 122: %v", err)
	}

	want := map[string]map[string]string{
		"notification_channels": {"fallback_channel_id": "uuid YES -"},
		"phone_deliveries": {
			"fallback_status": "text YES -", "fallback_channel_id": "uuid YES -",
			"fallback_claimed_at": "timestamp with time zone YES -",
			"provider_scope":      "text NO 'instance'::text",
			"quota_reserved":      "integer YES -",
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
		"project_telephony": {
			"project_id": "uuid NO -", "telephony": "jsonb NO '{}'::jsonb", "enabled": "boolean NO false",
			"provider": "text YES -", "can_place_calls": "boolean NO -",
			"updated_at": "timestamp with time zone NO now()",
		},
		"phone_quota_usage": {
			"scope_kind": "text NO -", "scope_id": "uuid NO -", "month": "date NO -", "kind": "text NO -",
			"used": "bigint NO 0", "warned": "smallint YES -", "refused_at": "timestamp with time zone YES -",
		},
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

	fp := schemaFingerprint(t, ctx, db)
	for _, line := range []string{
		"constraint notification_channels notification_channels_fallback_fkey FOREIGN KEY (fallback_channel_id, project_id) REFERENCES notification_channels(id, project_id) ON DELETE SET NULL (fallback_channel_id)",
		"constraint phone_deliveries phone_deliveries_fallback_channel_fkey FOREIGN KEY (fallback_channel_id, project_id) REFERENCES notification_channels(id, project_id) ON DELETE SET NULL (fallback_channel_id)",
		"constraint phone_quota_usage phone_quota_usage_pkey PRIMARY KEY (scope_kind, scope_id, month, kind)",
		"constraint project_telephony project_telephony_pkey PRIMARY KEY (project_id)",
		"index CREATE INDEX notification_channels_fallback_idx ON public.notification_channels USING btree (fallback_channel_id) WHERE (fallback_channel_id IS NOT NULL)",
		"index CREATE INDEX phone_quota_usage_month_idx ON public.phone_quota_usage USING btree (month, kind, scope_kind, scope_id)",
		"index CREATE INDEX phone_deliveries_fallback_channel_idx ON public.phone_deliveries USING btree (fallback_channel_id) WHERE (fallback_channel_id IS NOT NULL)",
	} {
		if !strings.Contains(fp+"\n", line+"\n") {
			t.Errorf("missing %s", line)
		}
	}

	var scope string
	var nulls int
	if err := db.QueryRowContext(ctx, `SELECT provider_scope, num_nulls(fallback_status, fallback_channel_id, fallback_claimed_at)
		  FROM phone_deliveries WHERE id = $1`, deliveryID).Scan(&scope, &nulls); err != nil {
		t.Fatal(err)
	}
	if scope != domain.PhoneProviderScopeInstance || nulls != 3 {
		t.Errorf("existing delivery: provider_scope=%q, %d of 3 fallback columns NULL", scope, nulls)
	}
	var withFallback int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM notification_channels WHERE fallback_channel_id IS NOT NULL`).
		Scan(&withFallback); err != nil || withFallback != 0 {
		t.Errorf("%d existing channels name a fallback (err %v)", withFallback, err)
	}
	// An insert by an older binary names none of the new columns.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO phone_deliveries (project_id, channel_id, number_hash, kind, alert_kind, reason)
		SELECT project_id, channel_id, 'hash', 'voice', 'monitor_down', 'sent' FROM phone_deliveries WHERE id = $1`,
		deliveryID); err != nil {
		t.Errorf("a delivery insert that names no new column: %v", err)
	}
}

// Every (c) guard refuses what it exists to refuse, and accepts its neighbour.
func TestPhoneAlertsCGuards(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	projectID, monitorID, _ := seedService(t, st, ctx)
	var otherProjectID string
	if err := st.pool.QueryRow(ctx, `INSERT INTO projects (org_id, slug, name)
		SELECT org_id, 'billing', 'Billing' FROM projects WHERE id = $1 RETURNING id`, projectID).Scan(&otherProjectID); err != nil {
		t.Fatal(err)
	}
	channel := func(project, typ, name string) string {
		t.Helper()
		var id string
		var err error
		if domain.IsPhoneChannelType(domain.ChannelType(typ)) {
			err = st.pool.QueryRow(ctx, `INSERT INTO notification_channels (project_id, type, name, recipient, number_enc, number_hash, number_masked)
				VALUES ($1,$2,$3,'number','enc','h-'||$3,'+1•••••0147') RETURNING id`, project, typ, name).Scan(&id)
		} else {
			err = st.pool.QueryRow(ctx, `INSERT INTO notification_channels (project_id, type, name, config)
				VALUES ($1,$2,$3,'{"url":"https://hook.example/x"}') RETURNING id`, project, typ, name).Scan(&id)
		}
		if err != nil {
			t.Fatalf("channel %s: %v", name, err)
		}
		return id
	}
	pager := channel(projectID, "sms", "pager")
	caller := channel(projectID, "voice", "caller")
	team := channel(projectID, "slack", "team")
	hook := channel(projectID, "webhook", "hook")
	foreign := channel(otherProjectID, "slack", "billing-team")

	setFallback := func(id string, fallback any) error {
		_, err := st.pool.Exec(ctx, `UPDATE notification_channels SET fallback_channel_id = $2 WHERE id = $1`, id, fallback)
		return err
	}

	// §6.3: a phone channel names a channel of its own project; never itself; only sms/voice carry one.
	if err := setFallback(pager, team); err != nil {
		t.Fatalf("an sms channel's fallback: %v", err)
	}
	if err := setFallback(caller, team); err != nil {
		t.Fatalf("a voice channel's fallback: %v", err)
	}
	pgCheck(t, "a fallback in another project", setFallback(pager, foreign), "23503", "notification_channels_fallback_fkey")
	pgCheck(t, "a fallback that does not exist", setFallback(pager, "00000000-0000-0000-0000-000000000001"),
		"23503", "notification_channels_fallback_fkey")
	pgCheck(t, "a phone channel as its own fallback", setFallback(caller, caller), "23514", "notification_channels_fallback_not_self_chk")
	pgCheck(t, "a webhook carrying a fallback", setFallback(hook, team), "23514", "notification_channels_fallback_phone_chk")
	// That the target is not itself a phone channel is the store's check (at write and at send), not
	// the schema's: a CHECK cannot read the other row.
	if err := setFallback(caller, pager); err != nil {
		t.Fatalf("the schema refused a phone fallback it cannot judge: %v", err)
	}
	if err := setFallback(caller, team); err != nil {
		t.Fatal(err)
	}

	// phone_deliveries: the two new reasons, the fallback outcome, the provider scope.
	deliver := func(cols map[string]any) (string, error) {
		names := []string{"project_id", "channel_id", "monitor_id", "number_hash", "kind", "alert_kind", "reason"}
		args := []any{projectID, pager, monitorID, "h1", "sms", "monitor_down", "telephony_disabled"}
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
	must := func(what string, cols map[string]any) string {
		t.Helper()
		id, err := deliver(cols)
		if err != nil {
			t.Fatalf("%s refused: %v", what, err)
		}
		return id
	}
	refused := func(what string, cols map[string]any, code, name string) {
		t.Helper()
		_, err := deliver(cols)
		pgCheck(t, what, err, code, name)
	}

	for _, r := range []string{domain.PhoneReasonQuotaExceeded, domain.PhoneReasonQuietHoursDeferred} {
		must("reason "+r, map[string]any{"reason": r})
	}
	refused("reason quota_project (a note, not a reason)", map[string]any{"reason": "quota_project"}, "23514", "phone_deliveries_reason_chk")
	for _, r := range domain.PhoneFallbackReasons() {
		for _, s := range []string{domain.PhoneFallbackNone, domain.PhoneFallbackFailed, domain.PhoneFallbackUnavailable} {
			must(r+" with fallback "+s, map[string]any{"reason": r, "fallback_status": s})
		}
	}
	refused("fallback status pending", map[string]any{"fallback_status": "pending"}, "23514", "phone_deliveries_fallback_status_chk")
	for _, r := range []string{domain.PhoneReasonSending, domain.PhoneReasonSent, domain.PhoneReasonProviderUnreachable,
		domain.PhoneReasonNotDeliverable, domain.PhoneReasonIncidentSettled} {
		refused("a fallback outcome on a "+r+" row", map[string]any{"reason": r, "fallback_status": domain.PhoneFallbackNone},
			"23514", "phone_deliveries_fallback_reason_chk")
	}
	tookIt := must("a delivered fallback naming its channel", map[string]any{
		"reason": domain.PhoneReasonQuotaExceeded, "fallback_status": domain.PhoneFallbackDelivered, "fallback_channel_id": team})
	refused("a fallback channel on a failed fallback", map[string]any{
		"fallback_status": domain.PhoneFallbackFailed, "fallback_channel_id": team}, "23514", "phone_deliveries_fallback_channel_chk")
	refused("a fallback channel with no outcome", map[string]any{"fallback_channel_id": team}, "23514", "phone_deliveries_fallback_channel_chk")
	refused("a fallback channel that does not exist", map[string]any{
		"fallback_status": domain.PhoneFallbackDelivered, "fallback_channel_id": "00000000-0000-0000-0000-000000000001"},
		"23503", "phone_deliveries_fallback_channel_fkey")
	// The row's fallback channel is a channel of the row's own project, by the same composite key.
	refused("a fallback channel of another project", map[string]any{
		"fallback_status": domain.PhoneFallbackDelivered, "fallback_channel_id": foreign},
		"23503", "phone_deliveries_fallback_channel_fkey")
	// A sender claims a row's fallback before sending it: only on a handed reason, like the outcome.
	for _, r := range domain.PhoneFallbackReasons() {
		must(r+" with a fallback claim", map[string]any{"reason": r, "fallback_claimed_at": "2026-11-23T10:00:00Z"})
	}
	for _, r := range []string{domain.PhoneReasonSending, domain.PhoneReasonSent, domain.PhoneReasonProviderUnreachable,
		domain.PhoneReasonNotDeliverable, domain.PhoneReasonIncidentSettled} {
		refused("a fallback claim on a "+r+" row", map[string]any{"reason": r, "fallback_claimed_at": "2026-11-23T10:00:00Z"},
			"23514", "phone_deliveries_fallback_claim_reason_chk")
	}
	byProject := must("a row sent through the project's account", map[string]any{"reason": "sent", "provider_scope": domain.PhoneProviderScopeProject})
	refused("provider scope org", map[string]any{"provider_scope": "org"}, "23514", "phone_deliveries_provider_scope_chk")
	refused("provider scope NULL", map[string]any{"provider_scope": nil}, "23502", "")
	var scope string
	if err := st.pool.QueryRow(ctx, `SELECT provider_scope FROM phone_deliveries WHERE id = $1`, byProject).Scan(&scope); err != nil || scope != "project" {
		t.Fatalf("provider scope %q, %v", scope, err)
	}

	// project_telephony (§6.5): a provider from the closed set, required while enabled; can_place_calls
	// generated exactly as 00120 generates the instance's.
	block := func(project string, enabled bool, provider any, doc string) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO project_telephony (project_id, enabled, provider, telephony)
			VALUES ($1,$2,$3,$4::jsonb) ON CONFLICT (project_id) DO UPDATE
			SET enabled = EXCLUDED.enabled, provider = EXCLUDED.provider, telephony = EXCLUDED.telephony`,
			project, enabled, provider, doc)
		return err
	}
	canCall := func(project string) bool {
		t.Helper()
		var v bool
		if err := st.pool.QueryRow(ctx, `SELECT can_place_calls FROM project_telephony WHERE project_id = $1`, project).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	pgCheck(t, "provider vonage", block(projectID, false, "vonage", `{}`), "23514", "project_telephony_provider_chk")
	pgCheck(t, "enabled without a provider", block(projectID, true, nil, `{}`), "23514", "project_telephony_enabled_provider_chk")
	pgCheck(t, "a document that is not an object", block(projectID, false, nil, `[]`), "23514", "project_telephony_doc_chk")
	pgCheck(t, "a block of no project", block("00000000-0000-0000-0000-000000000001", false, nil, `{}`), "23503", "")
	for _, c := range []struct {
		provider any
		doc      string
		want     bool
	}{
		{"twilio", `{"twilio":{"from":"+15550100147"}}`, true},
		{"twilio", `{"twilio":{"from":"MG` + strings.Repeat("x", 32) + `"}}`, false},
		{"generic_http", `{}`, false},
		{nil, `{}`, true}, // 00120's expression: no provider is not generic_http
	} {
		if err := block(projectID, c.provider != nil, c.provider, c.doc); err != nil {
			t.Fatalf("block %v %s: %v", c.provider, c.doc, err)
		}
		if got := canCall(projectID); got != c.want {
			t.Errorf("can_place_calls of %v %s = %v, want %v", c.provider, c.doc, got, c.want)
		}
	}
	if _, err := st.pool.Exec(ctx, `UPDATE project_telephony SET can_place_calls = true WHERE project_id = $1`, projectID); err == nil {
		t.Error("can_place_calls was written by hand")
	}

	// phone_quota_usage (§6.1): closed sets, the instance's fixed scope id, a month is its first day.
	usage := func(kind, scopeID, month, k string, used int64, warned any) error {
		_, err := st.pool.Exec(ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used, warned)
			VALUES ($1,$2,$3::date,$4,$5,$6)`, kind, scopeID, month, k, used, warned)
		return err
	}
	inst := domain.PhoneQuotaInstanceScopeID
	for _, ok := range []struct {
		kind, id, k string
		warned      any
	}{
		{"instance", inst, "sms_segments", nil}, {"instance", inst, "call_minutes", 80},
		{"project", projectID, "sms_segments", 100}, {"project", projectID, "call_minutes", nil},
	} {
		if err := usage(ok.kind, ok.id, "2026-11-01", ok.k, 3, ok.warned); err != nil {
			t.Fatalf("usage %+v refused: %v", ok, err)
		}
	}
	pgCheck(t, "the same counter twice", usage("instance", inst, "2026-11-01", "sms_segments", 1, nil), "23505", "phone_quota_usage_pkey")
	pgCheck(t, "scope org", usage("org", projectID, "2026-11-01", "sms_segments", 1, nil), "23514", "phone_quota_usage_scope_kind_chk")
	pgCheck(t, "kind mms", usage("project", projectID, "2026-10-01", "mms", 1, nil), "23514", "phone_quota_usage_kind_chk")
	pgCheck(t, "a negative usage", usage("project", projectID, "2026-10-01", "sms_segments", -1, nil), "23514", "phone_quota_usage_used_chk")
	pgCheck(t, "a 50 % warning", usage("project", projectID, "2026-10-01", "sms_segments", 1, 50), "23514", "phone_quota_usage_warned_chk")
	pgCheck(t, "a month that is not its first day", usage("project", projectID, "2026-10-02", "sms_segments", 1, nil), "23514", "phone_quota_usage_month_chk")
	pgCheck(t, "the instance under a project's id", usage("instance", projectID, "2026-10-01", "sms_segments", 1, nil), "23514", "phone_quota_usage_scope_id_chk")
	pgCheck(t, "a project under the instance's id", usage("project", inst, "2026-10-01", "sms_segments", 1, nil), "23514", "phone_quota_usage_scope_id_chk")

	// Deleting the fallback channel directly: the composite key's SET NULL nulls only the fallback —
	// the phone channels keep their project — and the delivery row forgets which channel took it.
	if _, err := st.pool.Exec(ctx, `DELETE FROM notification_channels WHERE id = $1`, team); err != nil {
		t.Fatalf("delete the fallback channel: %v", err)
	}
	for _, id := range []string{pager, caller} {
		var fb sql.NullString
		var proj string
		if err := st.pool.QueryRow(ctx, `SELECT fallback_channel_id, project_id FROM notification_channels WHERE id = $1`, id).
			Scan(&fb, &proj); err != nil {
			t.Fatalf("phone channel %s after its fallback's delete: %v", id, err)
		}
		if fb.Valid || proj != projectID {
			t.Errorf("phone channel %s: fallback %v, project %s; want NULL and %s", id, fb, proj, projectID)
		}
	}
	var fbStatus string
	var fbChannel sql.NullString
	if err := st.pool.QueryRow(ctx, `SELECT fallback_status, fallback_channel_id FROM phone_deliveries WHERE id = $1`, tookIt).
		Scan(&fbStatus, &fbChannel); err != nil {
		t.Fatal(err)
	}
	if fbStatus != domain.PhoneFallbackDelivered || fbChannel.Valid {
		t.Errorf("the delivered row after its fallback's delete: %q, %v; want delivered, NULL", fbStatus, fbChannel)
	}

	// Deleting the project takes its block, its channels (a phone channel and its fallback together)
	// and its rows. The usage counter has no foreign key (§6.1: it is about money already spent) and
	// stays until something purges it.
	newFallback := channel(projectID, "email", "mail")
	if err := setFallback(pager, newFallback); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `DELETE FROM projects WHERE id = $1`, projectID); err != nil {
		t.Fatalf("delete project: %v", err)
	}
	var blocks, channels, projectUsage, instanceUsage int
	if err := st.pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM project_telephony WHERE project_id = $1),
		(SELECT count(*) FROM notification_channels WHERE project_id = $1),
		(SELECT count(*) FROM phone_quota_usage WHERE scope_kind = 'project' AND scope_id = $1),
		(SELECT count(*) FROM phone_quota_usage WHERE scope_kind = 'instance')`, projectID).
		Scan(&blocks, &channels, &projectUsage, &instanceUsage); err != nil {
		t.Fatal(err)
	}
	if blocks != 0 || channels != 0 || projectUsage != 2 || instanceUsage != 2 {
		t.Errorf("after the project's delete: %d blocks, %d channels, %d project counters, %d instance counters; want 0, 0, 2, 2",
			blocks, channels, projectUsage, instanceUsage)
	}
}

// TruncateAll clears the two new tables: project_telephony through its key into projects, the usage
// counter — which has no key into anything — by name.
func TestTruncateAllClearsPhoneQuotaAndProjectTelephony(t *testing.T) {
	st, ctx := serviceSchemaStore(t)
	projectID, _, _ := seedService(t, st, ctx)
	if _, err := st.pool.Exec(ctx, `INSERT INTO project_telephony (project_id) VALUES ($1)`, projectID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.pool.Exec(ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
		VALUES ('instance', $1, '2026-11-01', 'sms_segments', 7), ('project', $2, '2026-11-01', 'call_minutes', 2)`,
		domain.PhoneQuotaInstanceScopeID, projectID); err != nil {
		t.Fatal(err)
	}
	if err := testdb.TruncateAll(ctx, st.pool); err != nil {
		t.Fatal(err)
	}
	var blocks, counters int
	if err := st.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM project_telephony), (SELECT count(*) FROM phone_quota_usage)`).
		Scan(&blocks, &counters); err != nil {
		t.Fatal(err)
	}
	if blocks != 0 || counters != 0 {
		t.Fatalf("after TruncateAll: %d blocks, %d counters", blocks, counters)
	}
}

// down122Refusal is the message of 00122's Down refusal in err. goose's error carries the whole DO
// block it ran — every table, column and key the checks name — so a check of the whole error passes
// whatever refusal fired; only the text from the RAISE's own prefix on is what the operator reads.
func down122Refusal(t *testing.T, err error) string {
	t.Helper()
	msg := err.Error()
	i := strings.LastIndex(msg, "ERROR: migration 00122 down:")
	if i < 0 {
		t.Fatalf("the Down's error %q carries no refusal of 00122", msg)
	}
	return msg[i:]
}

// §8, R1: the Down refuses while there is something to lose — a row with a part-(c) reason (the older
// check refuses it), a fallback outcome or the channel that took it, a channel naming a fallback, a
// project's own telephony block, a row sent through a project's account, a counter that has counted,
// a person's quiet hours — each with a
// message that says what to delete, and before anything is dropped; with none of them it runs, leaves
// 00121's shape, and the Up runs again.
func TestPhoneAlertsCMigrationDownRefusesWhatItWouldLose(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "phonecdown", 121)
	defer cleanup()
	before := schemaFingerprint(t, ctx, db)
	projID := seedProbeProject(t, ctx, db)
	_, deliveryID := seedProbeDelivery(t, ctx, db, projID)
	fallbackID := seedProbeFallback(t, ctx, db, projID)
	var userID string
	if err := db.QueryRowContext(ctx, `INSERT INTO users (email, display_name) VALUES ('ops@example.com','Ops') RETURNING id::text`).
		Scan(&userID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO user_phones (user_id, number_enc, number_hash, number_masked)
		VALUES ($1, 'enc', 'uh', '+1•••••0199')`, userID); err != nil {
		t.Fatal(err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 122); err != nil {
		t.Fatalf("up to 122: %v", err)
	}
	at122 := schemaFingerprint(t, ctx, db)
	// A counter that has counted, warned and refused nothing is not something to lose.
	if _, err := db.ExecContext(ctx, `INSERT INTO phone_quota_usage (scope_kind, scope_id, month, kind, used)
		VALUES ('project', $1, '2026-11-01', 'sms_segments', 0)`, projID); err != nil {
		t.Fatal(err)
	}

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
		{"a quota_exceeded row",
			`UPDATE phone_deliveries SET reason = 'quota_exceeded' WHERE id = $1`, []any{deliveryID},
			`UPDATE phone_deliveries SET reason = 'sent'`, "quota_exceeded"},
		{"a quiet_hours_deferred row",
			`UPDATE phone_deliveries SET reason = 'quiet_hours_deferred' WHERE id = $1`, []any{deliveryID},
			`UPDATE phone_deliveries SET reason = 'sent'`, "quiet_hours_deferred"},
		{"a fallback outcome",
			`UPDATE phone_deliveries SET reason = 'storm_limited', fallback_status = 'failed' WHERE id = $1`, []any{deliveryID},
			`UPDATE phone_deliveries SET reason = 'sent', fallback_status = NULL`, "phone_deliveries.fallback_status"},
		{"the channel that took a fallback",
			`UPDATE phone_deliveries SET reason = 'telephony_disabled', fallback_status = 'delivered', fallback_channel_id = $2 WHERE id = $1`,
			[]any{deliveryID, fallbackID},
			`UPDATE phone_deliveries SET reason = 'sent', fallback_status = NULL, fallback_channel_id = NULL`, "phone_deliveries.fallback_channel_id"},
		{"a channel naming a fallback",
			`UPDATE notification_channels SET fallback_channel_id = $1 WHERE type = 'sms'`, []any{fallbackID},
			`UPDATE notification_channels SET fallback_channel_id = NULL`, "notification_channels.fallback_channel_id"},
		{"a project telephony block",
			`INSERT INTO project_telephony (project_id, provider) VALUES ($1, 'twilio')`, []any{projID},
			`DELETE FROM project_telephony`, "project_telephony"},
		{"a counter that has counted",
			`UPDATE phone_quota_usage SET used = 4`, nil,
			`UPDATE phone_quota_usage SET used = 0`, "phone_quota_usage"},
		{"a counter that has warned",
			`UPDATE phone_quota_usage SET warned = 80`, nil,
			`UPDATE phone_quota_usage SET warned = NULL`, "phone_quota_usage"},
		{"a counter that has refused",
			`UPDATE phone_quota_usage SET refused_at = now()`, nil,
			`UPDATE phone_quota_usage SET refused_at = NULL`, "phone_quota_usage"},
		{"a claimed fallback",
			`UPDATE phone_deliveries SET reason = 'outcome_unknown', fallback_claimed_at = now() WHERE id = $1`, []any{deliveryID},
			`UPDATE phone_deliveries SET reason = 'sent', fallback_claimed_at = NULL`, "phone_deliveries.fallback_claimed_at"},
		// Final review: a row sent through a project's own account (a removed block leaves them) would
		// read 'instance' after Down→Up, and its give-back, minute adjustment and route would change.
		{"a row sent through a project's account",
			`UPDATE phone_deliveries SET provider_scope = 'project' WHERE id = $1`, []any{deliveryID},
			`UPDATE phone_deliveries SET provider_scope = 'instance'`, "phone_deliveries.provider_scope"},
		{"a person's quiet hours",
			`UPDATE user_phones SET quiet_hours = '{"tz":"Europe/Berlin","start":"23:00","end":"07:00"}' WHERE user_id = $1`,
			[]any{userID}, `UPDATE user_phones SET quiet_hours = NULL`, "user_phones.quiet_hours"},
	} {
		t.Run(c.name, func(t *testing.T) {
			exec(t, c.set, c.args...)
			err := goose.DownToContext(ctx, db, "migrations", 121)
			if err == nil {
				t.Fatalf("the Down ran with %s", c.name)
			}
			if msg := down122Refusal(t, err); !strings.Contains(msg, c.says) || !strings.Contains(msg, "first") {
				t.Fatalf("the Down's refusal %q does not say what to delete (%s)", msg, c.says)
			}
			if got := schemaFingerprint(t, ctx, db); got != at122 {
				t.Fatalf("a refused Down changed the schema:\n--- only at 122\n%s\n--- only after\n%s",
					linesMissingFrom(at122, got), linesMissingFrom(got, at122))
			}
			exec(t, c.clear)
		})
	}

	if err := goose.DownToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("down to 121 with nothing to lose: %v", err)
	}
	if after := schemaFingerprint(t, ctx, db); after != before {
		t.Fatalf("the Down left a shape other than 00121's:\n--- only at 121\n%s\n--- only after the Down\n%s",
			linesMissingFrom(before, after), linesMissingFrom(after, before))
	}
	// The older reason check is back; quiet_hours (00120's column) survived.
	if _, err := db.ExecContext(ctx, `UPDATE phone_deliveries SET reason = 'quota_exceeded' WHERE id = $1`, deliveryID); err == nil {
		t.Fatal("the Down left quota_exceeded in the reason check")
	}
	if _, err := db.ExecContext(ctx, `UPDATE user_phones SET quiet_hours = NULL`); err != nil {
		t.Fatalf("the Down took 00120's quiet_hours: %v", err)
	}
	if err := goose.UpToContext(ctx, db, "migrations", 122); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if got := schemaFingerprint(t, ctx, db); got != at122 {
		t.Fatalf("Up after Down is not the first Up:\n--- only first\n%s\n--- only second\n%s",
			linesMissingFrom(at122, got), linesMissingFrom(got, at122))
	}
}

// probeStoreOn opens a Store, with a cipher, on the probe database db is connected to — so that a
// migration test can write through the store's own save paths. Closed before the probe is dropped.
func probeStoreOn(t *testing.T, ctx context.Context, db *sql.DB) *Store {
	t.Helper()
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(os.Getenv("CERBIX_TEST_DATABASE_DSN"))
	if err != nil {
		t.Fatalf("CERBIX_TEST_DATABASE_DSN is not a URL: %v", err)
	}
	u.Path = "/" + name
	ps, err := Open(ctx, u.String())
	if err != nil {
		t.Fatalf("open the probe database: %v", err)
	}
	c, err := secret.New(randKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return ps.WithCipher(c)
}

// probeProjectBlock creates, through the store, an organization, a project, its admin and the
// project's own Twilio block — which gives the project its route key. It returns the project, the
// actor and that key.
func probeProjectBlock(t *testing.T, ctx context.Context, ps *Store) (string, AuditActor, string) {
	t.Helper()
	org, err := ps.CreateOrganization(ctx, "acme", "Acme")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := ps.CreateProject(ctx, org.ID, "payments", "Payments")
	if err != nil {
		t.Fatal(err)
	}
	actor := AuditActor{ActorUserID: phoneUser(t, ps, ctx, "padmin@example.com"), Label: "padmin@example.com"}
	return proj.ID, actor, saveProbeProjectBlock(t, ctx, ps, proj.ID, actor)
}

func saveProbeProjectBlock(t *testing.T, ctx context.Context, ps *Store, projectID string, actor AuditActor) string {
	t.Helper()
	if err := ps.SaveProjectTelephony(ctx, projectID, twilioBlockPT(false, tsAuthToken),
		domain.TelephonySaveOptions{ConfirmUnroutable: true}, actor); err != nil {
		t.Fatalf("save the project's block: %v", err)
	}
	key, err := projectRouteKeyTx(ctx, ps.pool, projectID)
	if err != nil || key == "" {
		t.Fatalf("the project's block has no route key (%q): %v", key, err)
	}
	return key
}

// §8 (c), review P1-1: the Down refuses while the instance's telephony settings hold a quota limit —
// a binary of part (b) does not read the four limits, and its first save of the settings would erase
// them. Each limit alone is refused; the refusal names exactly the limits that are set and says how
// to clear them; a limit saved as "no limit" (null) is not refused. The block is removed by hand as
// the block's own refusal asks, and with the limits cleared through the store's save the Down runs.
func TestPhoneAlertsCMigrationDownRefusesQuotaLimits(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "phoncquota", 122)
	defer cleanup()
	ps := probeStoreOn(t, ctx, db)
	defer ps.Close()
	at122 := schemaFingerprint(t, ctx, db)
	_, _, routeKey := probeProjectBlock(t, ctx, ps)

	instance := func(t *testing.T, set func(ts *domain.TelephonySettings)) {
		t.Helper()
		ts := twilioTS(false, tsAuthToken)
		set(&ts)
		if err := ps.SaveTelephonySettings(ctx, ts, domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
			t.Fatalf("instance save: %v", err)
		}
	}
	n := func(v int) *int { return &v }
	refused := func(t *testing.T, want, notWant []string) {
		t.Helper()
		err := goose.DownToContext(ctx, db, "migrations", 121)
		if err == nil {
			t.Fatalf("the Down ran with quota limit(s) %v set", want)
		}
		msg := down122Refusal(t, err)
		// Whole words: quota_sms_segments is inside project_quota_sms_segments.
		words := map[string]bool{}
		for _, w := range strings.FieldsFunc(msg, func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z') }) {
			words[w] = true
		}
		for _, k := range want {
			if !words[k] {
				t.Errorf("the Down's refusal %q does not name %s", msg, k)
			}
		}
		for _, k := range notWant {
			if words[k] {
				t.Errorf("the Down's refusal %q names %s, which is not set", msg, k)
			}
		}
		if !strings.Contains(msg, "00122") || !strings.Contains(msg, "first") {
			t.Errorf("the Down's refusal %q does not say what to clear", msg)
		}
		if got := schemaFingerprint(t, ctx, db); got != at122 {
			t.Fatalf("a refused Down changed the schema:\n--- only at 122\n%s\n--- only after\n%s",
				linesMissingFrom(at122, got), linesMissingFrom(got, at122))
		}
		// The project's key, left behind by the block removed by hand, goes only once every refusal
		// has passed: a refused Down deletes nothing (a DELETE run before the checks outside the
		// file's one transaction would take it here).
		var key string
		if err := db.QueryRowContext(ctx, `SELECT route_key FROM telephony_routes WHERE scope = 'project'`).Scan(&key); err != nil || key != routeKey {
			t.Fatalf("a refused Down did not keep the project's route key: %q, want %q (%v)", key, routeKey, err)
		}
	}

	// The block's refusal comes first; it is removed by hand, as that refusal says.
	if err := goose.DownToContext(ctx, db, "migrations", 121); err == nil || !strings.Contains(err.Error(), "project_telephony") {
		t.Fatalf("the Down with a project's block: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM project_telephony`); err != nil {
		t.Fatal(err)
	}

	keys := []string{"quota_sms_segments", "quota_call_minutes", "project_quota_sms_segments", "project_quota_call_minutes"}
	setters := map[string]func(ts *domain.TelephonySettings){
		"quota_sms_segments":         func(ts *domain.TelephonySettings) { ts.QuotaSMSSegments = n(1000) },
		"quota_call_minutes":         func(ts *domain.TelephonySettings) { ts.QuotaCallMinutes = n(200) },
		"project_quota_sms_segments": func(ts *domain.TelephonySettings) { ts.ProjectQuotaSMSSegments = n(100) },
		"project_quota_call_minutes": func(ts *domain.TelephonySettings) { ts.ProjectQuotaCallMinutes = n(20) },
	}
	for _, k := range keys {
		t.Run(k, func(t *testing.T) {
			instance(t, setters[k])
			var others []string
			for _, o := range keys {
				if o != k {
					others = append(others, o)
				}
			}
			refused(t, []string{k}, others)
		})
	}
	t.Run("two limits", func(t *testing.T) {
		instance(t, func(ts *domain.TelephonySettings) {
			setters["quota_call_minutes"](ts)
			setters["project_quota_sms_segments"](ts)
		})
		refused(t, []string{"quota_call_minutes", "project_quota_sms_segments"},
			[]string{"quota_sms_segments", "project_quota_call_minutes"})
	})

	// Cleared through the store's save — every limit null, as "no limit" in the settings stores it.
	instance(t, func(*domain.TelephonySettings) {})
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT telephony::text FROM instance_settings`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, `"quota_sms_segments": null`) {
		t.Fatalf("the save stores no limit as something other than a null key: %s", raw)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("down to 121 with no limit set and no block: %v", err)
	}
}

// §8 (c), review P1-1: a project's route key is not something to lose once its block is gone. A block
// removed by hand — as the Down's refusal asks — leaves its key in telephony_routes (00121's table);
// the Down deletes every project key itself, keeps the instance's, and a block saved after the Up runs
// again gets a NEW key, so a key taken out with its block can never answer again.
func TestPhoneAlertsCMigrationDownDropsProjectRouteKeys(t *testing.T) {
	st, _ := serviceSchemaStore(t)
	ctx := probeCtx(t)
	db, _, cleanup := probeDatabaseAt(t, st, ctx, "phoncroute", 122)
	defer cleanup()
	ps := probeStoreOn(t, ctx, db)
	defer ps.Close()
	if err := ps.SaveTelephonySettings(ctx, twilioTS(false, tsAuthToken), domain.TelephonySaveOptions{ConfirmUnroutable: true}, fixtureActor); err != nil {
		t.Fatalf("instance save: %v", err)
	}
	instanceKey, err := instanceRouteKeyTx(ctx, ps.pool)
	if err != nil || instanceKey == "" {
		t.Fatalf("the instance has no route key (%q): %v", instanceKey, err)
	}
	projectID, actor, oldKey := probeProjectBlock(t, ctx, ps)

	if _, err := db.ExecContext(ctx, `DELETE FROM project_telephony`); err != nil {
		t.Fatal(err)
	}
	if err := goose.DownToContext(ctx, db, "migrations", 121); err != nil {
		t.Fatalf("down to 121 with the block removed: %v", err)
	}
	var projectKeys int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM telephony_routes WHERE scope = 'project'`).Scan(&projectKeys); err != nil {
		t.Fatal(err)
	}
	if projectKeys != 0 {
		t.Errorf("the Down left %d project route key(s) in telephony_routes", projectKeys)
	}
	if got, err := instanceRouteKeyTx(ctx, ps.pool); err != nil || got != instanceKey {
		t.Errorf("the Down changed the instance's route key: %q, want %q (%v)", got, instanceKey, err)
	}

	if err := goose.UpToContext(ctx, db, "migrations", 122); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if newKey := saveProbeProjectBlock(t, ctx, ps, projectID, actor); newKey == oldKey {
		t.Fatalf("a block saved after Down and Up got the key its removed block had (%s)", oldKey)
	}
}
