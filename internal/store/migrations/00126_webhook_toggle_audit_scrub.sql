-- iter-0232 item 26 (D-0297): the webhook.toggle audit rows written before iter-0230 lose the URL.
--
-- Before iter-0230 (D-0295) a webhook.toggle row's target was `<url> → enabled=<bool>`: the webhook's
-- whole URL, whose path or query is often the incoming webhook's credential. Since then the product
-- writes domain.Webhook.ToggleAuditTarget:
--
--   webhook <id>[ · <host>][ · project <id>] → enabled=<bool>
--
-- with <host> exactly as Go's url.Parse gives it (u.Host: the port kept, the userinfo dropped). This
-- migration rewrites every older toggle row into that form, byte for byte:
--
--   * <id> and the project are the organization's ONE webhook with that URL created no later than
--     the row. None (deleted since) or more than one (which was toggled is not known): no id and no
--     project — the same rule the product follows for a host it cannot read, omitting what it does
--     not know rather than guessing.
--   * <host> is the URL's host when the URL is in the subset reproduced here exactly: `http://` or
--     `https://`, no control byte, valid %-escapes in the userinfo, path and fragment, userinfo of
--     url.Parse's characters (split at the LAST `@`), and a host that is a bracketed IPv6 literal or
--     a name of url.Parse's host characters with no `%` and at most one `:` followed by digits.
--     Every URL a webhook form takes in practice is in it.
--   * Any other URL — one url.Parse refuses, or the rare forms it accepts that this does not
--     reproduce (a %-escaped host, an empty host) — gets the fixed marker `url removed` in the
--     host's place. Nothing of the original text is kept.
--   * A row without the ` → enabled=<bool>` suffix (the product never wrote one) is scrubbed the
--     same way and keeps no suffix.
--
-- Idempotent and touches nothing else: only webhook.toggle rows NOT already in the form above are
-- read, so a row the current product wrote, or one this migration rewrote, is never matched again,
-- and no other action is read at all. A host in that form has no space, with one exception the
-- product can write (round 3, P3-2): a bracketed IPv6 literal with a zone, which url.Parse unescapes
-- into u.Host — `https://[fe80::1%25en%200]/` gives `[fe80::1%en 0]` — so a zone may hold a space,
-- a `]` or any non-ASCII byte. The whole file runs in goose's transaction.

-- +goose Up
-- +goose StatementBegin
DO $$
DECLARE
    uuid_re   constant text := '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}';
    bad_pct   constant text := '%(?![0-9A-Fa-f]{2})';
    r         record;
    m         text[];
    v_url     text;
    v_enabled text;
    v_auth    text;
    v_rest    text;
    v_user    text;
    v_host    text;
    v_ip      text;
    v_ok      boolean;
    v_count   integer;
    v_id      text;
    v_project text;
BEGIN
    FOR r IN
        SELECT a.id, a.org_id, a.created_at, a.target
          FROM audit_logs a
         WHERE a.action = 'webhook.toggle'
           AND a.target !~ ('^webhook( ' || uuid_re || ')?( · url removed| · [^ ]+'
                            || '| · \[[0-9A-Fa-f:.]+%.*\](:[0-9]*)?)?( · project '
                            || uuid_re || ')?( → enabled=(true|false))?$')
           FOR UPDATE
    LOOP
        m := regexp_match(r.target, '^(.*) → enabled=(true|false)$');
        IF m IS NULL THEN
            v_url := r.target;
            v_enabled := NULL;
        ELSE
            v_url := m[1];
            v_enabled := m[2];
        END IF;

        v_host := NULL;
        m := regexp_match(v_url, '^https?://([^/?#]*)(.*)$');
        IF m IS NOT NULL AND v_url !~ '[\x01-\x1f\x7f]' THEN
            v_auth := m[1];
            v_rest := m[2];
            -- The path ends at the first `?` or `#`; the fragment starts at the first `#`. The query
            -- is not checked: url.Parse keeps it raw.
            v_ok := substring(v_rest FROM '^[^?#]*') !~ bad_pct
                    AND coalesce(substring(v_rest FROM '#(.*)$'), '') !~ bad_pct;
            IF position('@' IN v_auth) > 0 THEN
                v_user := substring(v_auth FROM '^(.*)@');
                v_host := substring(v_auth FROM '@([^@]*)$');
                v_ok := v_ok AND v_user ~ '^[-A-Za-z0-9._:~!$&''()*+,;=%@]*$' AND v_user !~ bad_pct;
            ELSE
                v_host := v_auth;
            END IF;
            IF v_ok AND left(v_host, 1) = '[' THEN
                v_ip := substring(v_host FROM '^\[([0-9A-Fa-f:.]+)\](?::[0-9]*)?$');
                v_ok := v_ip IS NOT NULL;
                IF v_ok THEN
                    BEGIN
                        -- url.Parse takes an IPv6 address in brackets, never an IPv4 one.
                        v_ok := family(v_ip::inet) = 6 AND masklen(v_ip::inet) = 128;
                    EXCEPTION WHEN others THEN
                        v_ok := false;
                    END;
                END IF;
            ELSIF v_ok THEN
                v_ok := v_host ~ '^([]A-Za-z0-9._~!$&''()*+,;=<>"-]|[^\x01-\x7f])*(:[0-9]*)?$';
            END IF;
            IF NOT v_ok OR v_host = '' THEN
                v_host := NULL;
            END IF;
        END IF;

        SELECT count(*), min(w.id::text), min(w.project_id::text)
          INTO v_count, v_id, v_project
          FROM webhooks w
         WHERE w.org_id = r.org_id AND w.url = v_url AND w.created_at <= r.created_at;
        IF v_count <> 1 THEN
            v_id := NULL;
            v_project := NULL;
        END IF;

        UPDATE audit_logs
           SET target = 'webhook' || coalesce(' ' || v_id, '')
                        || ' · ' || coalesce(v_host, 'url removed')
                        || coalesce(' · project ' || v_project, '')
                        || coalesce(' → enabled=' || v_enabled, '')
         WHERE id = r.id;
    END LOOP;
END
$$;
-- +goose StatementEnd

-- +goose Down
-- Intentionally a no-op: the URLs this migration removed are not kept anywhere, so nothing can be
-- restored, and an older binary reads the rewritten rows as the text they are.
SELECT 1;
