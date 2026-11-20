-- FR-041b (func-phone-alerts §8, rows marked (b)): acknowledge, snooze and the voice retry.
--
--   phone_deliveries   the ACK code (§5.2), the provider's callback (§5.1) and the retry (§5.4); the
--                      reason set widened with `incident_settled`
--   incidents          the four snooze columns of §5.3; at their defaults `pause` is zero and both
--                      ladder queries compute what they compute today; and monitor_seq, the outage
--                      a monitor's auto-incident was opened for (§5.2, §8 revision 13)
--   phone_actions      an acknowledgement or a snooze made from a phone (§5.5, R26)
--   telephony_routes   the opaque key the inbound URLs carry (§5.1, R3); the instance's key is created
--                      here only for an instance whose telephony group is already saved (R2) — before
--                      the first save there is no key yet
--
-- Nothing of part (c) is here: no fallback status, no quota table, no project override. `heartbeats`
-- is untouched: every table below is an ordinary table in both storage modes.
--
-- The whole file runs in goose's transaction (R1).

-- +goose Up
-- gen_random_bytes (the route key below). 00053 created the extension; pgcrypto ships with
-- PostgreSQL, so it is present in both storage modes.
CREATE EXTENSION IF NOT EXISTS pgcrypto;

-- The ACK code (§5.2): six digits on a user-bound SMS row of an actionable kind (the store decides
-- which; the database refuses a code on a call), open only while it has one. "Open" is a column, not
-- a predicate on now() or on another table, so that uniqueness among open codes is DDL.
ALTER TABLE phone_deliveries ADD COLUMN ack_code text NULL;
ALTER TABLE phone_deliveries ADD COLUMN ack_open boolean NOT NULL DEFAULT false;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_ack_code_chk CHECK (ack_code ~ '^[0-9]{6}$');
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_ack_open_chk CHECK (NOT ack_open OR ack_code IS NOT NULL);
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_ack_kind_chk CHECK (ack_code IS NULL OR kind = 'sms');

-- The subject's name exactly as the SMS carrying the code rendered it (§5.2 revision 12): normalised,
-- transliterated or not, shortened as the text shortened it, without the "service " prefix — what a
-- reply names. Written with the provider's answer, cleared by a re-arm. An SMS's only, never empty,
-- and at most what four segments of 153 characters can carry (sms_max_segments is at most 4).
ALTER TABLE phone_deliveries ADD COLUMN sms_subject_name text NULL;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_sms_subject_chk
    CHECK (sms_subject_name IS NULL OR (kind = 'sms' AND char_length(sms_subject_name) BETWEEN 1 AND 612));

-- The provider's callback (§5.1, R22): the status as the provider spelled it, in D34's shape so that
-- no response text can be stored here; the seconds of an answered call, written once.
ALTER TABLE phone_deliveries ADD COLUMN callback_status text NULL;
ALTER TABLE phone_deliveries ADD COLUMN duration_s int NULL;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_callback_status_chk
    CHECK (callback_status ~ '^[A-Za-z0-9_.-]{1,32}$');
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_duration_chk CHECK (duration_s >= 0);

-- The voice retry (§5.4): due at retry_at, claimed by the leader (retry_claimed_at, committed before
-- the provider call), and its own row naming the first — one at most (P8). The first row outlives
-- nothing it is needed for: a purged parent leaves its child with retry_of NULL.
ALTER TABLE phone_deliveries ADD COLUMN retry_at timestamptz NULL;
ALTER TABLE phone_deliveries ADD COLUMN retry_claimed_at timestamptz NULL;
ALTER TABLE phone_deliveries ADD COLUMN retry_of uuid NULL
    CONSTRAINT phone_deliveries_retry_of_key UNIQUE
    CONSTRAINT phone_deliveries_retry_of_fkey REFERENCES phone_deliveries (id) ON DELETE SET NULL;

-- §4.5: the reason set gains incident_settled (the 00013 pattern: drop and re-add).
ALTER TABLE phone_deliveries DROP CONSTRAINT phone_deliveries_reason_chk;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_reason_chk CHECK (reason IN (
    'sending', 'sent', 'provider_unreachable', 'provider_rejected', 'outcome_unknown',
    'not_deliverable', 'voice_unsupported_by_provider', 'telephony_disabled', 'storm_limited',
    'incident_settled'));

-- One open code per (number, code) (§8); the 24 h pass finds open codes by age; the retry pass finds
-- due, unclaimed retries.
CREATE UNIQUE INDEX phone_deliveries_ack_code_key ON phone_deliveries (number_hash, ack_code) WHERE ack_open;
CREATE INDEX phone_deliveries_ack_open_idx ON phone_deliveries (created_at) WHERE ack_open;
CREATE INDEX phone_deliveries_retry_due_idx ON phone_deliveries (retry_at)
    WHERE retry_at IS NOT NULL AND retry_claimed_at IS NULL;

-- §5.3: the current snooze (both or neither) and the pause, written under the incident's row lock.
-- A constant DEFAULT adds the NOT NULL columns without a table rewrite.
ALTER TABLE incidents ADD COLUMN escalation_snoozed_at timestamptz NULL;
ALTER TABLE incidents ADD COLUMN escalation_snoozed_until timestamptz NULL;
ALTER TABLE incidents ADD COLUMN escalation_paused_total interval NOT NULL DEFAULT '0';
ALTER TABLE incidents ADD COLUMN escalation_paused_at_step interval NOT NULL DEFAULT '0';
ALTER TABLE incidents ADD CONSTRAINT incidents_escalation_snooze_chk
    CHECK ((escalation_snoozed_at IS NULL) = (escalation_snoozed_until IS NULL));
ALTER TABLE incidents ADD CONSTRAINT incidents_escalation_pause_chk
    CHECK (escalation_paused_total >= interval '0' AND escalation_paused_at_step >= interval '0');

-- §5.2, §8 revision 13: the monitor's state_sequence when its auto-incident was opened, written under
-- the D32 lock by the opening itself; NULL for every other incident and for one opened before this
-- column existed. An unattached DOWN row belongs to the outage of its monitor_seq: the close of this
-- incident takes those whose number is not greater. Never serialised (P14).
ALTER TABLE incidents ADD COLUMN monitor_seq bigint NULL;

-- §5.5, R26: an action outlives its delivery row (purged at 90 days) and its person; it goes with its
-- incident and its project. A snooze states its minutes as granted (1–120), an acknowledgement none.
-- The delivery and user indexes keep the 90-day purge and a user's deletion from scanning this table
-- once per deleted row; the project index serves the project's cascade (FR-041a review P1-3).
CREATE TABLE phone_actions (
    id          uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    project_id  uuid        NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    incident_id uuid        NOT NULL REFERENCES incidents (id) ON DELETE CASCADE,
    user_id     uuid        NULL REFERENCES users (id) ON DELETE SET NULL,
    delivery_id uuid        NULL REFERENCES phone_deliveries (id) ON DELETE SET NULL,
    action      text        NOT NULL,
    via         text        NOT NULL,
    minutes     int         NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT phone_actions_action_chk CHECK (action IN ('ack', 'snooze')),
    CONSTRAINT phone_actions_via_chk CHECK (via IN ('sms', 'voice')),
    CONSTRAINT phone_actions_minutes_chk CHECK ((action = 'snooze') = (minutes IS NOT NULL)),
    CONSTRAINT phone_actions_minutes_range_chk CHECK (minutes BETWEEN 1 AND 120)
);
CREATE INDEX phone_actions_incident_idx ON phone_actions (incident_id, created_at);
CREATE INDEX phone_actions_project_idx ON phone_actions (project_id);
CREATE INDEX phone_actions_delivery_idx ON phone_actions (delivery_id) WHERE delivery_id IS NOT NULL;
CREATE INDEX phone_actions_user_idx ON phone_actions (user_id) WHERE user_id IS NOT NULL;

-- §5.1, R3: a route key selects ONE provider configuration — the instance's, or (FR-041c) a
-- project's. One instance key; one key per project.
CREATE TABLE telephony_routes (
    route_key  text NOT NULL,
    scope      text NOT NULL,
    project_id uuid NULL,
    CONSTRAINT telephony_routes_pkey PRIMARY KEY (route_key),
    CONSTRAINT telephony_routes_key_chk CHECK (route_key ~ '^[A-Za-z0-9]{22}$'),
    CONSTRAINT telephony_routes_scope_chk CHECK (scope IN ('instance', 'project')
        AND (scope = 'instance') = (project_id IS NULL)),
    CONSTRAINT telephony_routes_project_id_key UNIQUE (project_id),
    CONSTRAINT telephony_routes_project_id_fkey FOREIGN KEY (project_id) REFERENCES projects (id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX telephony_routes_instance_key ON telephony_routes (scope) WHERE scope = 'instance';

-- R2: the instance key, for an instance whose telephony group was saved under part (a). 22 characters
-- of [A-Za-z0-9] (~131 bits): one per random byte below 248, the largest multiple of 62 a byte holds,
-- so `% 62` is uniform; a byte of 248 or more is drawn again.
-- +goose StatementBegin
DO $$
DECLARE
    alphabet constant text := '0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz';
    key text := '';
    b bytea;
    v int;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM instance_settings WHERE telephony ->> 'configured' = 'true') THEN
        RETURN;
    END IF;
    WHILE length(key) < 22 LOOP
        b := gen_random_bytes(32);
        FOR i IN 0..31 LOOP
            EXIT WHEN length(key) = 22;
            v := get_byte(b, i);
            IF v < 248 THEN
                key := key || substr(alphabet, (v % 62) + 1, 1);
            END IF;
        END LOOP;
    END LOOP;
    INSERT INTO telephony_routes (route_key, scope) VALUES (key, 'instance');
END
$$;
-- +goose StatementEnd

-- +goose Down
-- The Down refuses while there is something to lose (§8 revision 13, R1, 00120's pattern), and checks
-- all of it before anything is dropped: what people did from their phones (phone_actions), an
-- incident's snooze or accumulated pause — dropped, an open incident's ladder would fire the steps it
-- was holding — and a retry closed as incident_settled, which the older reason check refuses. A
-- rollback after any of them needs that deleted by hand first; each message says what.
-- +goose StatementBegin
DO $$
DECLARE
    n bigint;
BEGIN
    SELECT count(*) INTO n FROM phone_actions;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00121 down: % phone_actions row(s) record acknowledgements and snoozes made from phones; delete them first (DELETE FROM phone_actions)', n;
    END IF;
    SELECT count(*) INTO n FROM incidents WHERE escalation_snoozed_at IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00121 down: % incident(s) have an escalation snooze; delete it first (SET escalation_snoozed_at = NULL, escalation_snoozed_until = NULL)', n;
    END IF;
    SELECT count(*) INTO n FROM incidents
     WHERE escalation_paused_total > interval '0' OR escalation_paused_at_step > interval '0';
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00121 down: % incident(s) have an accumulated escalation pause; delete it first (SET escalation_paused_total = interval ''0'', escalation_paused_at_step = interval ''0'')', n;
    END IF;
    SELECT count(*) INTO n FROM phone_deliveries WHERE reason = 'incident_settled';
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00121 down: % phone delivery row(s) have reason incident_settled; delete them first', n;
    END IF;
END
$$;
-- +goose StatementEnd

DROP TABLE IF EXISTS telephony_routes;
DROP TABLE IF EXISTS phone_actions;

ALTER TABLE incidents DROP COLUMN IF EXISTS monitor_seq;
ALTER TABLE incidents DROP CONSTRAINT IF EXISTS incidents_escalation_pause_chk;
ALTER TABLE incidents DROP CONSTRAINT IF EXISTS incidents_escalation_snooze_chk;
ALTER TABLE incidents DROP COLUMN IF EXISTS escalation_paused_at_step;
ALTER TABLE incidents DROP COLUMN IF EXISTS escalation_paused_total;
ALTER TABLE incidents DROP COLUMN IF EXISTS escalation_snoozed_until;
ALTER TABLE incidents DROP COLUMN IF EXISTS escalation_snoozed_at;

DROP INDEX IF EXISTS phone_deliveries_retry_due_idx;
DROP INDEX IF EXISTS phone_deliveries_ack_open_idx;
DROP INDEX IF EXISTS phone_deliveries_ack_code_key;

ALTER TABLE phone_deliveries DROP CONSTRAINT phone_deliveries_reason_chk;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_reason_chk CHECK (reason IN (
    'sending', 'sent', 'provider_unreachable', 'provider_rejected', 'outcome_unknown',
    'not_deliverable', 'voice_unsupported_by_provider', 'telephony_disabled', 'storm_limited'));

ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS retry_of;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS retry_claimed_at;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS retry_at;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS duration_s;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS sms_subject_name;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS callback_status;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS ack_open;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS ack_code;
