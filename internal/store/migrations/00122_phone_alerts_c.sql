-- FR-041c (func-phone-alerts §8, rows marked (c)): quotas, the fallback channel, quiet hours and a
-- project's own telephony block.
--
--   notification_channels  fallback_channel_id: a phone channel's fallback, a channel of the same
--                          project (§6.3), by a composite key whose SET NULL names only this column
--   phone_deliveries       fallback_status and the channel that took the fallback (§4.5, §6.3); which
--                          account sent the row, provider_scope (PLAN L1); the reason set widened with
--                          quota_exceeded and quiet_hours_deferred
--   project_telephony      a project's own telephony block (§6.5), the shape of instance_settings'
--   phone_quota_usage      the monthly counters (§6.1) and the warnings already sent
--
-- user_phones.quiet_hours (§6.4) is not here: 00120 created it, unused until now (R8). Nothing below
-- touches `heartbeats`; every table is an ordinary table in both storage modes.
--
-- The whole file runs in goose's transaction (R1).

-- +goose Up

-- §6.3: the fallback. The key is composite so that the database itself keeps the fallback inside the
-- phone channel's project (a tenant reference); notification_channels_id_project_key (00106) is the
-- referenced key. `ON DELETE SET NULL (fallback_channel_id)` — the column-list form — is required: a
-- bare SET NULL would also null project_id, which is NOT NULL. It serves the cascade of a project's
-- deletion, where every channel goes; deleting a channel that is still someone's fallback is refused
-- by the store (409 fallback_in_use), never by the key, so the cascade is not blocked. That the
-- target is not itself a phone channel cannot be a CHECK (it reads another row): the store checks it
-- at write and at send.
ALTER TABLE notification_channels ADD COLUMN fallback_channel_id uuid NULL;
ALTER TABLE notification_channels ADD CONSTRAINT notification_channels_fallback_fkey
    FOREIGN KEY (fallback_channel_id, project_id) REFERENCES notification_channels (id, project_id)
    ON DELETE SET NULL (fallback_channel_id);
ALTER TABLE notification_channels ADD CONSTRAINT notification_channels_fallback_not_self_chk
    CHECK (fallback_channel_id <> id);
ALTER TABLE notification_channels ADD CONSTRAINT notification_channels_fallback_phone_chk
    CHECK (fallback_channel_id IS NULL OR type IN ('sms', 'voice'));
-- A channel's phone channels: the 409 of its DELETE, and the key's SET NULL without a scan.
CREATE INDEX notification_channels_fallback_idx ON notification_channels (fallback_channel_id)
    WHERE fallback_channel_id IS NOT NULL;

-- §4.5, §6.3: the fallback's outcome, beside the reason and never instead of it — only on a row whose
-- reason is handed to the fallback (the seven below; domain.PhoneFallbackReasons spells the same),
-- NULL on every other. The channel that took it is stored only when it did (PLAN L3), and the row
-- stores it because the phone channel may name another fallback later and the read names the channel
-- as it is then. Its key is composite, like the channel's own fallback key: the channel that took a
-- row's fallback is a channel of the row's project, and its deletion nulls only this column.
-- fallback_claimed_at is a sender's claim on the row's fallback, taken by compare-and-set before the
-- send, so that two senders (two workers after a lease overlap, or a closer and a worker) never both
-- post it; it too exists only on a handed reason.
ALTER TABLE phone_deliveries ADD COLUMN fallback_status text NULL;
ALTER TABLE phone_deliveries ADD COLUMN fallback_channel_id uuid NULL;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_fallback_channel_fkey
    FOREIGN KEY (fallback_channel_id, project_id) REFERENCES notification_channels (id, project_id)
    ON DELETE SET NULL (fallback_channel_id);
ALTER TABLE phone_deliveries ADD COLUMN fallback_claimed_at timestamptz NULL;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_fallback_status_chk
    CHECK (fallback_status IN ('none', 'delivered', 'failed', 'unavailable'));
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_fallback_reason_chk
    CHECK (fallback_status IS NULL OR reason IN (
        'telephony_disabled', 'voice_unsupported_by_provider', 'storm_limited', 'quota_exceeded',
        'quiet_hours_deferred', 'provider_rejected', 'outcome_unknown'));
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_fallback_claim_reason_chk
    CHECK (fallback_claimed_at IS NULL OR reason IN (
        'telephony_disabled', 'voice_unsupported_by_provider', 'storm_limited', 'quota_exceeded',
        'quiet_hours_deferred', 'provider_rejected', 'outcome_unknown'));
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_fallback_channel_chk
    CHECK (fallback_channel_id IS NULL OR fallback_status IS NOT DISTINCT FROM 'delivered');
CREATE INDEX phone_deliveries_fallback_channel_idx ON phone_deliveries (fallback_channel_id)
    WHERE fallback_channel_id IS NOT NULL;

-- PLAN L1: the account that sent the row — the instance's provider or the project's own block (§6.5).
-- A quota give-back and a call's minute adjustment go to its scope (§6.1), a removed block closes the
-- codes it issued, and an inbound request is answered only on the matching route (§5.1). Every row
-- before this migration went through the instance's provider. A constant DEFAULT adds the column
-- without a table rewrite.
ALTER TABLE phone_deliveries ADD COLUMN provider_scope text NOT NULL DEFAULT 'instance';
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_provider_scope_chk
    CHECK (provider_scope IN ('instance', 'project'));

-- §6.1: what the row holds in the quota counters of the scopes provider_scope names (the project's,
-- and the instance's too through the instance's provider) — the segments or the minute its
-- reservation took, corrected to what was sent by its finish and to the minutes spoken by its call's
-- duration — in the month of its created_at. A give-back returns exactly that, and a row that
-- reserved nothing (an unsent row, a refusal, a row from before this migration) gives nothing back.
-- NULL: the row holds nothing.
ALTER TABLE phone_deliveries ADD COLUMN quota_reserved integer NULL;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_quota_reserved_chk CHECK (quota_reserved >= 0);

-- §4.5: the reason set gains quota_exceeded and quiet_hours_deferred (the 00013 pattern: drop and
-- re-add).
ALTER TABLE phone_deliveries DROP CONSTRAINT phone_deliveries_reason_chk;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_reason_chk CHECK (reason IN (
    'sending', 'sent', 'provider_unreachable', 'provider_rejected', 'outcome_unknown',
    'not_deliverable', 'voice_unsupported_by_provider', 'telephony_disabled', 'storm_limited',
    'incident_settled', 'quota_exceeded', 'quiet_hours_deferred'));

-- §6.5: a project's own block, R1's shape — a jsonb document (secrets encrypted inside it, AEAD-bound
-- to the project id; the project's own quota pair and storm limits) plus the typed columns the SQL
-- predicates read, written by one statement. can_place_calls is generated exactly as 00120 generates
-- instance_settings.telephony_can_place_calls (D3), so the two can never disagree on what "can call"
-- means. A block that is enabled names its provider (the rule domain.TelephonySettings.Validate
-- applies to the instance's). It goes with its project.
CREATE TABLE project_telephony (
    project_id      uuid        PRIMARY KEY REFERENCES projects (id) ON DELETE CASCADE,
    telephony       jsonb       NOT NULL DEFAULT '{}',
    enabled         boolean     NOT NULL DEFAULT false,
    provider        text        NULL,
    can_place_calls boolean     NOT NULL GENERATED ALWAYS AS (
        provider IS DISTINCT FROM 'generic_http'
        AND NOT (provider IS NOT DISTINCT FROM 'twilio'
                 AND COALESCE(telephony #>> '{twilio,from}', '') LIKE 'MG%')
    ) STORED,
    updated_at      timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT project_telephony_provider_chk CHECK (provider IN ('twilio', 'generic_http')),
    CONSTRAINT project_telephony_enabled_provider_chk CHECK (NOT enabled OR provider IS NOT NULL),
    CONSTRAINT project_telephony_doc_chk CHECK (jsonb_typeof(telephony) = 'object')
);

-- §6.1: one counter per (scope, month, kind), reserved with one conditional UPDATE before the
-- provider is called (P13); `month` is the first day of the UTC month; `warned` is the highest warning
-- sent this month (80, then 100), each once; `refused_at` is the first refusal of this scope and kind
-- this month — the 100 % warning goes when usage reaches the limit or a quota first refuses, whichever
-- comes first (owner, O4), and a refused verification code or test SMS writes no delivery row, so the
-- counter itself records it.
--
-- The key is NOT NULL, so the instance's counters carry a fixed scope_id, the nil UUID
-- 00000000-0000-0000-0000-000000000000 (domain.PhoneQuotaInstanceScopeID); the CHECK holds the
-- instance to it and keeps every project off it (a project's id is a version-4 UUID, never nil).
--
-- A project's counter has NO foreign key to projects, on purpose: the counter is about money already
-- spent, not about the project's configuration, and the instance's counter cannot have one. Its rows
-- outlive a deleted project until something purges them; no reader joins them without the project.
CREATE TABLE phone_quota_usage (
    scope_kind text     NOT NULL,
    scope_id   uuid     NOT NULL,
    month      date     NOT NULL,
    kind       text     NOT NULL,
    used       bigint   NOT NULL DEFAULT 0,
    warned     smallint NULL,
    refused_at timestamptz NULL,
    CONSTRAINT phone_quota_usage_pkey PRIMARY KEY (scope_kind, scope_id, month, kind),
    CONSTRAINT phone_quota_usage_scope_kind_chk CHECK (scope_kind IN ('instance', 'project')),
    CONSTRAINT phone_quota_usage_scope_id_chk
        CHECK ((scope_kind = 'instance') = (scope_id = '00000000-0000-0000-0000-000000000000'::uuid)),
    CONSTRAINT phone_quota_usage_kind_chk CHECK (kind IN ('sms_segments', 'call_minutes')),
    CONSTRAINT phone_quota_usage_month_chk CHECK (EXTRACT(DAY FROM month) = 1),
    CONSTRAINT phone_quota_usage_used_chk CHECK (used >= 0),
    CONSTRAINT phone_quota_usage_warned_chk CHECK (warned IN (80, 100))
);

-- One month and kind of counters, in scope order: what a changed limit locks and judges anew — every
-- project on the instance's provider (rejudgePhoneQuotaTx) — and what the warning pass reads. The key
-- leads with scope_kind, so without it both would walk the counters of every month the table holds.
CREATE INDEX phone_quota_usage_month_idx ON phone_quota_usage (month, kind, scope_kind, scope_id);

-- +goose Down
-- The Down refuses while there is something to lose (§8, R1, the pattern of 00120 and 00121), and
-- checks all of it before anything is dropped: a row with a part-(c) reason (the older check refuses
-- it), what a fallback did, a phone channel's fallback, a project's own provider account and its
-- secrets, a delivery sent through a project's own account (provider_scope 'project' — it would read
-- as the instance's after a rollback and a re-run Up), a counter that has counted money spent, and a person's quiet hours — the column is
-- 00120's and stays, but nothing older than this release reads it, so a person's quiet hours would be
-- silently ignored — and any of the four quota limits in the instance's telephony settings: a binary
-- of part (b) does not read them, and its first save of those settings would erase them. A rollback
-- after any of them needs that deleted by hand first; each message says what. A counter at zero that
-- has warned and refused nothing is not refused: it holds nothing; nor is a limit stored as null, "no
-- limit".
-- +goose StatementBegin
DO $$
DECLARE
    n    bigint;
    keys text;
BEGIN
    SELECT count(*) INTO n FROM phone_deliveries WHERE reason = 'quota_exceeded';
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone delivery row(s) have reason quota_exceeded; delete them first', n;
    END IF;
    SELECT count(*) INTO n FROM phone_deliveries WHERE reason = 'quiet_hours_deferred';
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone delivery row(s) have reason quiet_hours_deferred; delete them first', n;
    END IF;
    SELECT count(*) INTO n FROM phone_deliveries WHERE fallback_channel_id IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone delivery row(s) name the channel that took their fallback (phone_deliveries.fallback_channel_id); delete it first (SET fallback_channel_id = NULL)', n;
    END IF;
    SELECT count(*) INTO n FROM phone_deliveries WHERE fallback_status IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone delivery row(s) have a fallback outcome (phone_deliveries.fallback_status); delete it first (SET fallback_status = NULL)', n;
    END IF;
    SELECT count(*) INTO n FROM phone_deliveries WHERE fallback_claimed_at IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone delivery row(s) have a claimed fallback (phone_deliveries.fallback_claimed_at); delete it first (SET fallback_claimed_at = NULL)', n;
    END IF;
    SELECT count(*) INTO n FROM notification_channels WHERE fallback_channel_id IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone channel(s) name a fallback channel (notification_channels.fallback_channel_id); delete it first (SET fallback_channel_id = NULL)', n;
    END IF;
    SELECT count(*) INTO n FROM project_telephony;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % project(s) have their own telephony settings (project_telephony); delete them first (DELETE FROM project_telephony)', n;
    END IF;
    SELECT count(*) INTO n FROM phone_deliveries WHERE provider_scope = 'project';
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone delivery row(s) were sent through a project''s own account (phone_deliveries.provider_scope = ''project''); after a rollback they would read as the instance''s, and a quota give-back, a call''s minute adjustment or a reply would go to the wrong account; delete them first', n;
    END IF;
    SELECT count(*) INTO n FROM phone_quota_usage WHERE used > 0 OR warned IS NOT NULL OR refused_at IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % phone quota counter(s) have counted usage, sent a warning or refused (phone_quota_usage); delete them first (DELETE FROM phone_quota_usage)', n;
    END IF;
    SELECT count(*) INTO n FROM user_phones WHERE quiet_hours IS NOT NULL;
    IF n > 0 THEN
        RAISE EXCEPTION 'migration 00122 down: % person(s) have quiet hours (user_phones.quiet_hours); delete them first (SET quiet_hours = NULL)', n;
    END IF;
    -- A key that is absent and a key holding JSON null are both "no limit": jsonb_typeof is NULL for
    -- the first and 'null' for the second, and neither passes the test below.
    SELECT string_agg(q.k, ', ' ORDER BY q.ord) INTO keys
      FROM instance_settings s,
           unnest(ARRAY['quota_sms_segments', 'quota_call_minutes',
                        'project_quota_sms_segments', 'project_quota_call_minutes']) WITH ORDINALITY AS q (k, ord)
     WHERE jsonb_typeof(s.telephony -> q.k) <> 'null';
    IF keys IS NOT NULL THEN
        RAISE EXCEPTION 'migration 00122 down: the instance''s telephony settings hold quota limit(s) %; an older cerbix release does not read them, and its first save of the telephony settings would erase them; clear them first (empty each of those fields, which means no limit, in Settings → Administration → Telephony, or remove each key: UPDATE instance_settings SET telephony = telephony - ''<key>'')', keys;
    END IF;
END
$$;
-- +goose StatementEnd

-- §8 (c): with every refusal passed, no project has a block (project_telephony is empty), and a
-- project's route key left in telephony_routes (00121's table, which stays) belongs to a block
-- removed by hand. It is not something to lose; kept, a block saved after the Up runs again would
-- get it back (ensureProjectRouteKeyTx never replaces a key), and a key taken out with its block
-- would answer again. Nothing references a route key: the codes issued through a project's account
-- are rows with provider_scope 'project', refused above. The instance's key stays.
DELETE FROM telephony_routes WHERE scope = 'project';

DROP TABLE IF EXISTS phone_quota_usage;
DROP TABLE IF EXISTS project_telephony;

ALTER TABLE phone_deliveries DROP CONSTRAINT phone_deliveries_reason_chk;
ALTER TABLE phone_deliveries ADD CONSTRAINT phone_deliveries_reason_chk CHECK (reason IN (
    'sending', 'sent', 'provider_unreachable', 'provider_rejected', 'outcome_unknown',
    'not_deliverable', 'voice_unsupported_by_provider', 'telephony_disabled', 'storm_limited',
    'incident_settled'));

ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_quota_reserved_chk;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS quota_reserved;
ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_provider_scope_chk;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS provider_scope;
DROP INDEX IF EXISTS phone_deliveries_fallback_channel_idx;
ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_fallback_channel_chk;
ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_fallback_claim_reason_chk;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS fallback_claimed_at;
ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_fallback_channel_fkey;
ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_fallback_reason_chk;
ALTER TABLE phone_deliveries DROP CONSTRAINT IF EXISTS phone_deliveries_fallback_status_chk;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS fallback_channel_id;
ALTER TABLE phone_deliveries DROP COLUMN IF EXISTS fallback_status;

DROP INDEX IF EXISTS notification_channels_fallback_idx;
ALTER TABLE notification_channels DROP CONSTRAINT IF EXISTS notification_channels_fallback_phone_chk;
ALTER TABLE notification_channels DROP CONSTRAINT IF EXISTS notification_channels_fallback_not_self_chk;
ALTER TABLE notification_channels DROP CONSTRAINT IF EXISTS notification_channels_fallback_fkey;
ALTER TABLE notification_channels DROP COLUMN IF EXISTS fallback_channel_id;
