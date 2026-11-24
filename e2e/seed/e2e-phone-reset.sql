-- The code budget of the phone-alert specs (FR-041a–c). The hourly limit counts the REQUESTER across
-- every number it verifies (3 an hour, phone_verifications.requested_by, review P2-3). Per suite run
-- the bootstrap admin asks for three codes — e2e/tests/phone-alerts.spec.ts two (its own number and a
-- fixed-number channel), phone-alerts-b.spec.ts one — and the Keycloak fixture user
-- (testuser@example.com) one, for its own number in phone-alerts-c.spec.ts. Without this a second
-- `make dev-test` within the hour would meet send_limited. Both users' phones and code rows are
-- removed, and the code rows of deleted channels.
-- The per-number daily limit is not reset: every run uses fresh random numbers.
--
-- `make dev-ready-single` applies it to the dev database before every dev-test; dev stacks only.
-- Idempotent, and a no-op on a database without migration 00120 (each table is guarded).
DO $$
BEGIN
    IF to_regclass('public.phone_verifications') IS NOT NULL THEN
        DELETE FROM phone_verifications v
         WHERE v.requested_by IN (SELECT u.id::text FROM users u
                                   WHERE u.email IN ('admin@cerbix.local', 'testuser@example.com'))
            OR (v.subject_kind = 'user'
                AND v.subject_id IN (SELECT u.id FROM users u
                                      WHERE u.email IN ('admin@cerbix.local', 'testuser@example.com')))
            OR (v.subject_kind = 'channel'
                AND NOT EXISTS (SELECT 1 FROM notification_channels c WHERE c.id = v.subject_id));
    END IF;
    IF to_regclass('public.user_phones') IS NOT NULL THEN
        DELETE FROM user_phones p
         WHERE p.user_id IN (SELECT u.id FROM users u
                              WHERE u.email IN ('admin@cerbix.local', 'testuser@example.com'));
    END IF;
END
$$;
