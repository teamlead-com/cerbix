# cerbix Runbook

Operational guide. Grows as capabilities land.

## Inherited reliability-gate policy

When a gate decision surprises an operator, inspect `policy_source`, `policy_owner_id`,
`policy_revision` and `window_mode` in the ledger first. `service` means an explicit service override won;
`project` means no live service policy existed at that snapshot; `none` accompanies
`NOT_CONFIGURED`. Do not copy the project document into a service to diagnose it.

For `window_mode=all`, read `evaluated_windows` before the flattened `reasons`: it is the immutable,
canonical `24h`, `7d`, `30d`, `90d` target inventory captured by the decision snapshot. Each entry
names its `target_id`, objective/update time, `sealed_through`/`seal_lag`, fact-revision digest,
burn-rule leases, `facts_fresh_until`, and window-scoped reasons, including healthy windows with an
empty reason list. A target present there but absent from current `sla_targets` was deleted after the
decision; a current target absent there was created after it. The flattened reasons preserve the
same `window`/`target_id` attribution and show which known BLOCK or unavailable constraining fact
determined the worst outcome. `service_incident_open` remains service-scoped and appears only once.
Top-level `facts_fresh_until` is the earliest per-window constraining horizon. A
`gate_budget_exceeded` response with four targets means the bounded transaction itself missed its
budget; inventory size must not increase SQL statement count, so inspect PostgreSQL latency/locks
rather than adding a per-window timeout or retry loop.

To return one service to inheritance, delete only its explicit service policy using that service
revision. The next effective read and decision will show the project tuple. A project policy mutation
revokes only active overrides bound to `policy_source=project` on currently inheriting services;
explicit-service-policy overrides remain active. A `revision_conflict` means reload the source tuple
before retrying—never reuse a project revision as a service CAS token.

## Audit-log retention

**Post-close verification (iter-0188).** The reproducible PostgreSQL 16 matrix passes normally and
under `-race`: exact cutoff/mixed scopes, continuation across bounded batches, `SKIP LOCKED` resume,
atomic statement rollback, two-node fencing/failover, poisoned-owner connection discard, a 2500-row
live backlog drain, and migration 107 down/up with retained-row preservation. The retention alerts
derive stale/backlog thresholds from `cerbix_audit_retention_purge_interval_seconds` and include
absence branches, so a missing health gauge cannot be mistaken for a healthy quiet rule.

`audit.retention_days` is one instance-wide horizon for organization and global audit rows. A row
at the PostgreSQL cutoff is retained; rows strictly before it become eligible and remain readable
until a successful bounded purge batch deletes them. Under a healthy maintenance owner, removal
normally completes by `retention_days + purge_every + 30s`.

Watch `cerbix_audit_retention_last_success_timestamp_seconds` and
`cerbix_audit_retention_oldest_expired_seconds`. A stale success or backlog older than two purge
cadences means the fenced retention owner, PostgreSQL, or its advisory lock needs investigation.
Check scheduler logs for `audit_retention_pass`; `lock_busy` is normal during leader overlap, while
`error` or `budget` requires database/lock diagnosis. Do not run manual bulk deletes: the retention
pass is the only automatic deletion path and preserves cutoff/batch semantics. Reducing the horizon
can create backlog; increasing it affects only surviving rows and never restores deleted evidence.

## Run locally (single process)

```bash
make build
./bin/cerbix serve --config docker/config.example.yaml --role all
```

Probes:

```bash
curl -s localhost:8080/healthz   # {"status":"ok"}
curl -s localhost:8080/readyz    # {"status":"ready"}
curl -s localhost:8080/metrics   # cerbix_* series
```

With `server.ops_listen` set (the production example sets `:9091`) `/readyz` and `/metrics` live on
that port instead and the application port answers them 404; see [Endpoints](#endpoints).

## Run the dev stack

`docker/config.dev.yaml` contains a fixed, public development-only at-rest key so the persistent
local database remains readable after E2E creates encrypted bearer values. Treat it like the other
well-known local credentials: never reuse it or this file outside the disposable development stack.
Production must inject its own random key and follow the rotation procedure below.

```bash
make dev-init  # once, and only when no retained base broker volume exists
make dev-up
# Postgres :5432 · RabbitMQ :5672 (mgmt :15672) · Keycloak :8081 · cerbix :8080
```

Available non-production lifecycle gates:

| Topology | Build | Start + ready | Browser/smoke gate | Stop |
| --- | --- | --- | --- | --- |
| Single (`all`, SSO, mail) | `make dev-build` | `make dev-up` | `make dev-test` | `make dev-down` |
| Distributed (`api`/`scheduler`/`worker`) | `make dev-build-distributed` | `make dev-up-distributed` | `make dev-test-distributed` | `make dev-down` |
| Geo central only | `make geo-build` | `make geo-up` | readiness only | `make geo-down` |
| Geo central + geo1/geo2 | `make geo-build` | `make geo-up-all` | `make geo-test` | `make geo-down` |

For a fresh geo broker volume, run `make geo-init` once. Base and geo use separate
`docker/.env.dev` and `docker/.env.geo` pins because their retained RabbitMQ volumes may be on
different upgrade checkpoints. Every `up` refuses a conflicting live topology; switch explicitly
with its `down` goal. `down` never passes `-v` and preserves Postgres, RabbitMQ, and MariaDB data.
The Make facade is not broker-upgrade tooling: use the raw staged procedure below for D-0157.

## Endpoints

| Endpoint | Meaning |
| --- | --- |
| `/healthz` | Process liveness (always 200 while serving). |
| `/readyz` | Readiness; 503 `{"status":"not_ready","error":"<code>"}` when not ready — the codes below. |
| `/metrics` | Prometheus text (`cerbix_*`). |

**Where they are served (sec-hardening-2 H-11, D-0279).** Without `server.ops_listen` (the default,
and every dev stack) one port serves all three and the application. With `server.ops_listen` set — the
production example sets `":9091"` — `/readyz` and `/metrics` are served **only** on the ops port, the
application port answers both with an explicit 404 (not the SPA's 200), and `/healthz` answers on both.
Point Prometheus and readiness probes at the ops port; keep it off the public interface. **Where the
loopback comes from:** `":9091"` listens on every interface inside the container, and it is
`docker-compose.prod.yml` that publishes it on the host's loopback only (`CERBIX_OPS_BIND`). Outside
Docker, or with `network_mode: host`, nothing narrows it — write `ops_listen: "127.0.0.1:9091"`.
`config.Validate` parses both as `host:port` with a port written in digits, 1–65535 (`08080` is port
8080; `:0`, `:99999` and a service name such as `:http` are refused), a bracketed host must be an IP
address, and it refuses an `ops_listen` on `listen`'s port when either host is a wildcard (`""`, or any
IP that is unspecified — `0.0.0.0`, `::`, `[0:0:0:0:0:0:0:0]`) or the hosts are the same: IPs compare
as unmapped addresses (`[::ffff:127.0.0.1]` is `127.0.0.1`), names case-insensitively, and a name
never equals an IP (nothing is resolved). One with surrounding whitespace is refused too. The ops port serves nothing else (404).

**Readiness is one predicate (H-12).** `/readyz`, `cerbix_ready` and the reason all come from the same
check, in this order — the 503 body carries the code, never a raw error; the raw reason (a driver
message, an address) is logged once per change as `not_ready` with `reason` and `detail`:

| Code | Meaning |
| --- | --- |
| `starting` | The process has not finished starting. |
| `shutting_down` | Graceful shutdown in progress. |
| `database_unreachable` | The periodic database ping failed (`cerbix_database_up` 0). |
| `broker_unreachable` | The AMQP broker connection is lost (`cerbix_broker_up` 0) — api, scheduler and worker roles of the distributed topology. |
| `credential_unavailable` | An executor cannot open credential envelopes (see FR-020 below). |
| `service_wedged` | Service-reliability work is wedged (FR-021 §21). |
| `alert_evaluation_stalled` | A service alert evaluator is stalled (FR-021 §16.6b). |

Before this release the body carried the raw reason text and the broker was not part of readiness: a
probe that matched on the old text (`database unreachable`) must match the code.

**HTTP server bounds (H-8).** `ReadTimeout` 15 s, `ReadHeaderTimeout` 5 s, `IdleTimeout` 60 s, no
`WriteTimeout` — the SSE stream (`/api/v1/events`) and the agents' long-poll are not cut by any of
them. A proxy in front should keep its own idle timeout for upstream keep-alive connections below 60 s
or it may reuse a connection cerbix has just closed.

## Config

Strict YAML (`docker/config.example.yaml`). Unknown keys or invalid values cause a
fail-fast startup error logged at `CRITICAL` — the process exits non-zero. There is no
self-healing; fix the config and restart.

> **⚠ Breaking upgrade — notification egress (D-0141).** Outbound alert delivery
> (webhooks, Slack/notify HTTP, SMTP) is now governed by a separate `notification_egress`
> policy that **denies private IPs by default** (previously it inherited the allow-private
> prober policy). If any webhook or `mail.smtp_host` points at an INTERNAL address
> (`mail.internal`, a `10.x`/`192.168.x` proxy, a private Alertmanager), delivery will
> start failing after upgrade. Opt back in explicitly:
> ```yaml
> notification_egress:
>   allow_private_ips: true
> ```
> OIDC (`oidc.issuer`) is unaffected — an internal Keycloak stays supported; identity
> egress is operator-trusted and not routed through this guard.

## Roles

- `all` — every role in one process (dev; inproc transport, no broker needed).
- `api` — REST + SSE, serves the SPA, consumes results, delivers the outbox.
- `scheduler` — leader-elected job scheduler (Postgres advisory lock).
- `worker` — stateless AMQP prober pool (DB-less; region-scoped via `--region`).
- `agent` — DB-less **and** broker-less HTTP-pull prober for broker-less geos (outbound HTTPS only).

## Database & migrations

When `database.dsn` is set, `serve` runs migrations at startup, connects, and gates
readiness on live connectivity (a background ping every 10s updates `/readyz` and the
`cerbix_database_up` metric). When `database.dsn` is empty, cerbix runs in scaffold mode
(no DB, ready immediately).

Apply migrations explicitly (e.g. before a deploy):

```bash
./bin/cerbix migrate --config docker/config.example.yaml   # requires database.dsn
```

Migrations are embedded (`internal/store/migrations/*.sql`, goose format) — no external
goose CLI is needed. On any migration/connection error at startup the process fails fast
(CRITICAL log, exit 1); there is no self-healing.

Run store integration tests against a throwaway Postgres:

```bash
docker run -d --name pg -e POSTGRES_PASSWORD=test -e POSTGRES_USER=test \
  -e POSTGRES_DB=cerbixtest -p 55432:5432 postgres:16-alpine
CERBIX_TEST_DATABASE_DSN="postgres://test:test@localhost:55432/cerbixtest?sslmode=disable" \
  go test ./internal/store/...
```

Storage is adaptive (migration 00043): on a TimescaleDB-enabled database the
suite runs in hypertable mode (declarative-partition tests skip, hypertable and
compression tests run); on plain Postgres — the reverse. To cover the hypertable
side locally, point `CERBIX_TEST_DATABASE_DSN` at a database created on the
`timescale/timescaledb` image (the dev compose Postgres qualifies — the image
pre-creates the extension in `template1`, so fresh databases inherit it).

## Authentication (Keycloak OIDC)

Auth activates when `oidc.issuer` is set (config validation then also requires
`database.dsn`). At `serve` startup cerbix performs OIDC discovery against the issuer and
fails fast if it is unreachable (`oidc_init_failed`, exit 1). When enabled, these routes
are served:

| Route | Purpose |
| --- | --- |
| `GET /auth/login?redirect=/path` | Start Authorization Code + PKCE; redirects to Keycloak. |
| `GET /auth/callback` | Verify ID token, JIT-provision user, create session, set cookie. |
| `POST /auth/logout` | Revoke session, clear cookie, answer **200 `{"redirect_to": …}`** (since D-0279; it was a 302). The SPA navigates there itself. `redirect_to` is the post-logout URL when it is a local path or an http(s) URL with a host, else `/`. `GET` is 405 since D-0278: no GET changes state. |
| `/api/v1/*` | Requires a valid session cookie or a Bearer credential (401 otherwise). |

### Request forgery, the Bearer rule and `Referer` (sec-hardening-2 H-4, H-9a, D-0278)

- **Cross-origin mutations are refused before any handler.** A `POST`/`PUT`/`PATCH`/`DELETE` on
  `/api/*` or `/auth/*` is judged in this order, and a refusal is 403
  `{"error":"cross-origin request refused"}`:
  1. With `Sec-Fetch-Site`: `same-origin` or `none` passes; `same-site` and `cross-site` are refused.
  2. Without it, with `Origin`: the host and port of `Origin` are compared with the request's `Host`
     header **as cerbix receives it**. Equal passes, different is refused. The scheme is not compared,
     so `https://` in `Origin` against a plain-HTTP hop from a TLS-terminating proxy is fine.
  3. With neither header (curl, the CLI, scripts): not a browser, passes.
- **Behind a reverse proxy, keep the browser's `Host`.** Browsers send `Sec-Fetch-Site` only to
  potentially trustworthy origins — HTTPS, and `localhost`. So:
  - **Browser on HTTPS:** `Sec-Fetch-Site: same-origin` decides (step 1), and a proxy that replaces
    `Host` with its upstream name (`cerbix:8080`) does no harm.
  - **Browser on plain HTTP** (for example `http://cerbix.company.com` through a proxy): there is no
    `Sec-Fetch-Site`, step 2 compares `Origin: http://cerbix.company.com` with `Host: cerbix:8080`, and
    **every change is refused — sign-in (`POST /auth/local/login`) included**. The symptom is 403
    `cross-origin request refused` on the login form.
  - **Fix:** make the proxy pass the browser's `Host` through, or serve cerbix to browsers over HTTPS
    (or both). nginx's `proxy_pass` sends the upstream's name unless told otherwise:

    ```nginx
    location / {
        proxy_pass http://cerbix:8080;
        proxy_set_header Host $http_host;   # the browser's Host exactly, port included
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }
    ```

    Traefik and Caddy pass `Host` through by default (`passHostHeader`, Caddy's `reverse_proxy`).
- **A proxy that adds `Authorization: Bearer …` breaks the web app.** An authenticating proxy that
  forwards its own token to cerbix in `Authorization` turns every SPA request into a Bearer request:
  cerbix then never reads the session cookie and answers 401 to the whole SPA (unless that token is
  itself a cerbix credential). With oauth2-proxy this is `--pass-authorization-header` (proxy mode),
  or `--set-authorization-header` in `auth_request` mode when nginx copies the header upstream
  (`auth_request_set $auth $upstream_http_authorization; proxy_set_header Authorization $auth;`).
  **Fix:** do not forward it to cerbix — turn those options off, or drop the header at the proxy
  (nginx: `proxy_set_header Authorization "";`). `--pass-access-token` is harmless here: it sends
  `X-Forwarded-Access-Token`, which cerbix ignores. A proxy's `Basic` or `Negotiate` header is not
  affected (see the Bearer point below).
- **Exempt:** `/api/*` requests that present `Authorization: Bearer …` (a token is not an ambient
  credential), the public routes under `/api/v1/public/` and the agent routes under `/api/v1/agent/`.
  `POST /auth/logout` is never exempt.
- **A Bearer request is authenticated by its Bearer alone.** Its session cookie is never read: a
  missing, empty, unknown or duplicated Bearer is 401 even beside a live session. A proxy's
  `Authorization: Basic …` or `Negotiate …` beside the cookie is not a Bearer — the cookie
  authenticates, and the request is checked for forgery like any other.
- **JSON bodies need `Content-Type: application/json`** on every API route that decodes one and on
  `/auth/local/*`: anything else is 415 (parameters such as `charset` are fine; body-less requests need
  no type).
- **`Referrer-Policy`:** the application handler sets `no-referrer` on `/status/*` and
  `/api/v1/public/*`, in any letter case — an unlisted page's `?token=` never leaves in a `Referer` —
  and `strict-origin-when-cross-origin` on every other response it serves, refusals and 404s included.
  "Public" is one predicate (`isPublicPage` in `internal/appmux`) for every header that differs there
  (below). Two kinds of response do not pass through the application handler and carry none of these
  headers but `nosniff`: the operational endpoints — `/healthz` always, `/readyz` and `/metrics` when
  `server.ops_listen` is unset (with it set, their 404 on the application port and their answers on the
  ops port both come from `internal/httpsrv`) — and the redirects that canonicalize a path (`//x`,
  `/a/../b`). The outer multiplexer of `internal/httpsrv` answers them before the application handler
  runs; none renders a page. The support link carries `rel="noopener noreferrer"`.

### Security headers and the Content-Security-Policy (sec-hardening-2 H-9b, D-0279)

Every response of the application handler carries `X-Content-Type-Options: nosniff`,
`X-Frame-Options: DENY` (`SAMEORIGIN` on the public status pages) and this policy, with
`frame-ancestors 'self'` on the public pages:

```
default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: https:;
font-src 'self'; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'
```

- **This release sends it as `Content-Security-Policy-Report-Only`**: a violation is reported in the
  browser console and blocks nothing. **The next release enforces it** (`Content-Security-Policy`).
  Before upgrading to that release, open the SPA and a public status page with the browser's console
  open; any `[Report Only]` violation there is what enforcement will block — typically a `logo_url`
  that is not `https:`/`data:`, or a reverse proxy or browser extension injecting a script.
- `img-src` admits any `https:` image because `branding.logo_url` is a documented external URL. An
  `http://` logo will stop loading under enforcement — serve it over HTTPS.
- A public status page can be framed only by the instance's own pages; embedding it in another site
  is refused (`X-Frame-Options: SAMEORIGIN`, `frame-ancestors 'self'`).
- The E2E suite fails any test during which a cerbix page reports a violation
  (`e2e/tests/fixtures.ts`), so the shipped SPA reports none.

**Sign-out.** `POST /auth/logout` answers 200 `{"redirect_to": …}` instead of a 302: the SPA calls it
with `fetch`, which would follow a redirect to an external post-logout URL as a cross-origin request
`connect-src 'self'` refuses; the SPA now navigates with `window.location.assign`. Because that
executes a `javascript:` URL where a `Location` header never did, the OIDC `post_logout_url` is
checked when saved (400 otherwise) and again when served: a local path (`/…`, not `//…`, no backslash
or control character) or an `http(s)://` URL with a host; anything else is served as `/` and logged
(`post_logout_url_refused`). A script that relied on the 302 reads `redirect_to` from the JSON.

**Branding `support_url` (H-10)** must be an `http(s)` URL with a host or a `mailto:` with an address
(400 otherwise). A value saved before this release that fails the rule is served as empty by
`/api/v1/public/branding` — re-save it from Settings → Branding.

### Local login (no Keycloak)

cerbix also supports a built-in username/password login, enabled with `local.enabled: true`
(requires `database.dsn`). It can run alone or alongside OIDC. Routes registered when
enabled: `POST /auth/local/login` (`{"username","password"}`, sent as `Content-Type: application/json`
→ session cookie; any other content type is 415 before every limiter, so it spends no attempt — D-0278),
`POST /api/v1/me/password` (change own password). Passwords are argon2id-hashed; only the
hash is stored; failures return a uniform 401.

Bootstrap the first admin without Keycloak: set `security.admin_email` and
`security.admin_password`; on an empty system a global admin is created at startup
(`bootstrap_admin_created`). The password is taken from config and **never generated or
logged** — if it is unset, no admin is created (`bootstrap_admin_skipped`). Rotate it via
`/api/v1/me/password` after first login. Local-login brute-force protection is a per-client-IP
sliding-window limiter (`login_rate_limit_per_minute`, default 10; 0 disables) — D-0031.
Since D-0276 that setting (L) drives three limiters on `/auth/local/*`:
- L per client IP per minute, checked before the body is read. Login has its own bucket; reset
  request and confirm share one.
- min(L, max(2, (L+1)/2)) per (IP, email): never below 2, so the two-step TOTP sign-in fits.
- 5L **failed** logins per email, so failures from other addresses cannot lock a user out of a
  clean address.

A TOTP code signs in **once** (sec-hardening-2 H-7): the accepted 30-second step is recorded, and the
same code — or an older one — is refused afterwards, also when two sign-ins race. Enabling 2FA does
not spend the code: the code that confirmed enrollment may still sign in once. A person who signs in
twice inside 30 s waits for the next code. Recovery codes are single-use as before.

Bodies are capped at 4 KiB and passwords at 1024 bytes. A password **reset** ends every session of
the account, including the browser that requested it. A password **change** keeps the caller's
session and ends the others. Neither touches API tokens.

**Residual risk of the per-email limiter.** One address can drive at most about L/2 failures for
an email. It therefore never locks a user out of a clean address on its own. About **ten addresses
together** (5L ÷ L/2) can keep sign-in to that email blocked for as long as they keep failing, and
the obvious target is the instance's only local administrator, `security.admin_email`. While it
lasts, only new local sign-ins to that email are refused (429). Sessions already open, SSO sign-in
and API tokens are unaffected. Three measures reduce it:
1. **Keep `security.admin_email` non-public.** Use an address that appears nowhere else: not on
   the status page, in mail headers, or as a support contact.
2. **Set `server.trusted_proxy_cidrs` correctly.** Without it, every client behind your proxy shares
   the proxy's address. With the wrong value, a forged `X-Forwarded-For` mints fresh addresses.
   Either way the per-address limits stop meaning what they say.
3. **Close `/auth/local/*` at the perimeter when SSO is the sign-in path.** Allow it only from an
   admin network or VPN, and keep the local admin for break-glass.

### Machine clients (OIDC client-credentials, D-0034 as amended by D-0276)

A service can call the API with a client-credentials JWT from your IdP, but only from a client
listed in **Machine clients** (Settings → Authentication, or `oidc.machine_clients`). An empty list
(the default) turns the JWT bearer path off. cerbix's own interactive `client_id` cannot be listed.
Rules for a listed client:
- **Service-account-only at the IdP — a requirement, not advice.** A listed client must allow no user
  flow (authorization code, password grant, token exchange): such a flow mints tokens with the same
  client id and a person's subject.
  - cerbix refuses tokens with a `nonce`, a `sid`, or an Okta `cid` that differs from `sub`, and
    never authenticates an existing person's account on this path.
  - **Entra ID delegated (user) access tokens carry neither `nonce` nor `sid` by default, so those
    markers do not stop them.** A dual-purpose Entra client is held back only by this IdP rule and
    by the refusal of a known person's subject. A person who has not signed in to cerbix yet would
    get a machine row under their subject, which their first sign-in then strips. Register a
    separate app registration for client credentials.
- **Keycloak:** keep "Use refresh tokens for client credentials grant" off (the default since
  12). With it on, the grant opens a user session and its tokens carry `sid`, which is refused.
- **Okta:** use a custom authorization server and keep its default `sub` (the client id).
- **Entra ID:** v1 tokens name the client in `appid`, v2 tokens in `azp`. Both are understood.
- **Google:** list the service account's unique id (its tokens' `azp`).

A token's first call creates a **machine** user (`<sub>@clients` when the token has no email) with
no access. Grant it memberships like anyone else; the member lists show a `machine` badge. A
machine cannot be made a global admin: global administration is for people; automation gets
organization or project rights. A token — a service-account token or a machine JWT — cannot create
or revoke API tokens either (403, D-0277). If a
person ever signs in to an identity a machine token created, it becomes their account: every
membership the machine held is removed, its global-admin flag is cleared, and the change is
written to the audit log (`user.kind_human`, and `member.revoke_machine_grants` per
organization) and logged as `oidc_machine_became_human`.

**Diagnosing a 401 on the bearer path.** Every refused token logs `oidc_bearer_refused` with
`reason`, `client_claim`, `client`, `issuer` and `sub`, and counts
`cerbix_oidc_bearer_refused_total{reason}`. `client` and `sub` are logged cut to their first 255 bytes,
never inside a character; a value that was cut is followed by its full length in bytes, `client_bytes` or
`sub_bytes` (D-0292). `subject_too_long` and `identity_too_long` log an empty `sub`, as before:

| `reason` | Meaning and fix |
| --- | --- |
| `machine_clients_empty` | The path is off. List the client. |
| `client_not_listed` | The `client` is not in the list (or it is cerbix's own interactive client). |
| `client_claim_missing` / `client_claims_disagree` | The token names no client, or `azp`/`client_id`/`cid`/`appid` disagree. |
| `delegated_nonce` / `delegated_sid` / `delegated_cid_sub` | A user-session token. Check the client is service-only (Keycloak: the refresh-token switch). |
| `subject_is_human` | The token's subject is a person's account. For a service account whose token carries a real email (e.g. GCP) and was filed as human by the 0.4 upgrade, delete that user in Settings → Users and let the next token re-create it, then re-grant its memberships. |
| `invalid_claims` | A client or session claim is not a string. |
| `invalid_token` | Not a valid JWT of the configured issuer (logged at debug: any unknown bearer string lands here). |

### Keycloak bootstrap

Bootstrap the first global admin by listing their email in `oidc.admin_emails`;
they are promoted on their next login. Sessions live in Postgres (`sessions`, hashed
tokens); expired sessions and `auth_flows` can be swept via
`DeleteExpiredSessions`/`DeleteExpiredAuthFlows` (wired to a scheduled sweep in a later
iteration). Without OIDC, cerbix runs in scaffold mode and the `/api` and `/auth` routes
are not mounted.

## Monitoring pipeline

When a database is configured and `--role=all`, `serve` starts the checking pipeline:

- **scheduler** — contends for leadership via a Postgres advisory lock; the leader scans
  enabled monitors every second and publishes a job when one is due (`scheduler_leader_acquired`).
- **worker pool** — executes the probe (http/tcp/icmp/dns/tls/grpc/websocket/ssh, plus the
  DB/PromQL/RabbitMQ/composite/synthetic probers) with per-check timeout + retries.
- **ingestion** — writes each result as a heartbeat, updates the monitor's `status`, and
  increments `cerbix_checks_total{result="up|down"}`.

**Probe targets and TLS (sec-hardening-2 H-2, D-0277).** Every write surface parses a target with
its protocol's parser, and the prober parses it again before it dials. A refusal names the rule
and never repeats the target.
- **Every type:** no control byte (CR, LF, tab, NUL, DEL…) anywhere in the raw target.
  Migration 00115 trimmed such bytes, and spaces, from the edges of existing websocket, ssh,
  redis, rabbitmq, postgres and mysql targets, because those probes used to trim them. For http
  it removed them from the fragment (after `#`), the one place they ever probed: the fragment is
  never sent.
- **WebSocket:** a `ws`, `wss`, `http` or `https` URL. A target without a scheme is refused;
  migration 00113 gave existing ones the `ws://` they were dialled with.
- **SSH, Redis and RabbitMQ AMQP:** `host` or `host:port`, where the port is optional.
- **HTTP:** an `http(s)://` URL with a host that parses, and a written port of 1–65535 (`host:`
  with an empty port is fine). A query and a fragment are allowed. The probe parses its target too:
  a refused one fails with `bad target: …` before any request, and no probe message ever carries
  the request URL.
- **PromQL:** the Prometheus base URL: `http(s)://`, a host, no query or fragment. A path
  prefix (`https://gw/prometheus`) is kept, and the probe asks `<base>/api/v1/query`. A prefix
  ending in an escaped slash (`/vhosts/%2F`) is kept as written, for PromQL and RabbitMQ
  management alike.
- **RabbitMQ management target:** `host[:port]` (port 15672, or 15671 with `tls: "true"`), or an
  `http(s)://` base URL with any letter case. A written port is 1–65535; credentials, a query and
  a fragment are not allowed. With `tls: "true"` the URL must be `https://`.
- **RabbitMQ management `path`:** starts with one `/`, contains no `@`, `\`, whitespace or
  control bytes, and uses valid percent-encoding. It reaches the server exactly as written:
  `/api/aliveness-test/%2F` checks the default vhost. A relative path (`api/overview`) is refused
  on save and by the probe. Migration 00114 gave existing rows their `/`; a Monitoring-as-Code
  bundle with a relative path is refused (`domain_invalid`) until it is edited.
- **URL credentials:** `user:password@` in a target is refused on save (D-0145). A promql or
  http row stored before that rule keeps probing until its next edit.

The WebSocket handshake over `wss://`/`https://` now **verifies the certificate** unless the
monitor sets `tls_skip_verify: "true"`. Migration 00113 set that for existing wss/https monitors,
so none went DOWN. A Monitoring-as-Code bundle must declare it in `settings`, or the next apply
resets it and a self-signed endpoint goes DOWN with a `tls:` message.

**Redirects (H-13).** On a redirect to another origin (scheme, host or port), a probe drops every
header the first request carried. Coming back to the first host does not restore them. It never
sends `Referer`, and it refuses (`redirect refused: …`) an `https → http` downgrade, a `Location`
with credentials or a non-http scheme, and any 307/308 that would carry a request body to another
origin. The one exception is `http://host` → `https://host` on ports 80 → 443. A synthetic step
that must POST to another origin names that origin in its own `url`. The canary keeps its stricter
D3c1 rules and refuses only a **secret-bearing** body across origins.

Monitors are managed via the API (requires auth): `POST /api/v1/projects/{id}/monitors`,
`GET /api/v1/monitors/{id}`, `GET /api/v1/monitors/{id}/heartbeats`, `DELETE`. Condition
syntax (declarative): `[STATUS] == 200`, `[RESPONSE_TIME] < 500`, `[BODY] contains "UP"`,
`[CONNECTED] == 1`.

Distributed roles run as separate processes over the RabbitMQ dispatcher (`--role=scheduler` /
`--role=worker`, per-region `checks.jobs.<region>`); broker-less regions use the HTTP-pull
`--role=agent` transport. `--role=all` remains the single-process dev mode. All MVP monitor
types are implemented, including ICMP (`internal/prober/icmp.go`, D-0032; unprivileged-first
socket) and push (dead-man's-switch, D-0028).

**A push that could not be recorded** (`POST /api/v1/public/push/{token}`) answers
`503 {"error":"could not record the result"}`, without `Retry-After` (D-0292). A write that lost a deadlock on
each of the three runs `RecordPushResult` makes logs `api_deadlock op=record_push_result` (WARN), and one whose
record was deleted meanwhile `api_reference_gone op=record_push_result` (WARN, with `constraint`), neither with the
database's text (iter-0232 round 8); any other failure logs `record_push_result_failed` (ERROR) with the monitor id
and the store's error. Nothing was stored: the sender should push again, and an ordinary cron-style
pusher does so on its next interval. Earlier builds answered 200, so a lost ping looked accepted and the
dead-man's switch could later mark the monitor DOWN. A push for a monitor deleted since its token was read
(`push_result_for_deleted_monitor`) and one dropped because the monitor was disabled or changed type in
between (`push_result_dropped`) still answer 200. Repeated 503s point at the database: check its health
and the API's log for the error.

### Stop the outbox owners before migrating across 00088

**This is a step, not a precaution, and the rolling upgrade elsewhere in this document does not cover
it.** Migration 00088 makes the fenced class the database's rule so that a producer of any version
cannot write an incident's events where an old worker would claim them. It fixes ROWS. It cannot fix a
CALL already in flight: a worker that claimed a legacy row seconds before the migration ran is holding
that payload in memory, and nothing in the database recalls an HTTP request or an SMTP session it has
already started (D-0177). The migration replaces such a worker's claim token, so it can no longer
settle the row or release the event behind it — but the delivery it may already have made stands.

So, when upgrading a deployment across 00088:

1. **Stop every role that runs the outbox worker**: `all`, `api` and `scheduler`. A `worker` (prober)
   and an `agent` do not deliver outbox events and can keep running — probing continues, results
   queue, nothing is lost.
2. Wait for those processes to exit. In-flight deliveries finish or fail on their own; either is fine,
   because the rows they did not settle stay claimable.
3. `cerbix migrate` with the NEW binary.
4. Start the new `scheduler`, then `api` (or `all`).

Skipping the stop does not corrupt anything and loses no event. What it risks is one thing —
an incident's events delivered out of order to a webhook or a subscriber, the defect 00088 exists to
end — and the BOUND on it is worth stating plainly, because "once" would be wrong. Each old owner may
already hold a claimed batch of up to 50 rows, and it works through that batch even after losing the
claim-token CAS on a row (it has already sent; the log line is `outbox_cas_lost`). Several
`all`/`api`/`scheduler` replicas may each hold one, and a single `incident_event` fans out to every
webhook and every confirmed subscriber of the pages that surface it. So the honest bound is: one
already-claimed batch per old outbox owner at the moment of the barrier, after which the class fencing
stops those workers claiming any more.

If a deployment cannot take the pause, the honest expectation is that the ordering guarantee begins
after the last old owner exits, not when the migration commits.

### Migration `00104` can refuse an upgrade, on purpose

`00104` narrows the `pull_tests` carrier ceiling to `(1, 2, 3)` and refuses to run if the table holds
a row at `protocol_version = 4`:

    refusing to narrow the pull_tests carrier ceiling: N row(s) at protocol_version 4. No build emits
    a generation-4 test carrier, so these rows were not written by this product; inspect them, then
    delete them explicitly. This migration will not discard them for you.

This is a fail-fast, not a bug, and it is deliberate that the migration does not clean up for you: no
build emits a generation-4 TEST carrier, so such a row was not written by this product, and silently
deleting an unexplained row is how a migration destroys the evidence of the thing that wrote it.
Nothing is lost — the DO block raises inside its own transaction — and the database stays at `00103`,
with the process failing fast at startup exactly as any other migration error does.

To clear it, look before deleting:

```sql
SELECT id, region, protocol_version, created_at FROM pull_tests WHERE protocol_version = 4;
-- then, once you know what wrote them:
DELETE FROM pull_tests WHERE protocol_version = 4;
```

Note the asymmetry with `pull_jobs`, which still accepts generation 4 and must: jobs ride the ledger
carrier, test-connections do not. A rollback of `00104` widens the ceiling again and drains nothing,
which is the same rule §13.0 of `func-expected-run-ledger.md` states for every V4-capable pull
surface.

### PostgreSQL 15 is a hard requirement (learned in production)

An upgrade to `v0.1.5-beta.1` on **PostgreSQL 14** applies migrations `00061`…`00069` and then dies on
`00070` with `syntax error at or near "("` — seven migrations (`00070`, `00080`, `00081`, `00082`, `00084`,
`00093`, `00122`)
use the column-list `ON DELETE SET NULL (col)` form that arrived in PostgreSQL 15. The plain form cannot
substitute: on a composite FK it nulls EVERY referencing column including the NOT NULL `project_id`,
which is the bug `00070` exists to fix.

Nothing is lost when this happens — `00070` is transactional and rolls back, leaving the database at
`00069` — but the state is a PARTIAL upgrade, and one applied migration matters for it: `00065` sets
`monitors.slug` NOT NULL with no default, and a pre-`00065` binary does not write that column. So a
rolled-back-but-partially-migrated system on an OLD binary **cannot create monitors** until either the
upgrade completes or the constraint is relaxed:

```sql
-- temporary, only while an old binary must keep creating monitors; 00065 re-applies it later
ALTER TABLE monitors ALTER COLUMN slug DROP NOT NULL;
```

`cerbix migrate` now reads `server_version_num` BEFORE the first file and refuses with the version, the
requirement and the fact that nothing was applied. Upgrade the server to 15+ (16 matches every image and
CI job here) rather than working around the syntax.

Supporting 14 was considered and **declined** (D-0183, owner, 2026-08-27): the compatibility path means
emulating column-list `ON DELETE SET NULL` with triggers across seven migrations and maintaining them
indefinitely, inside the code path whose correctness the composite foreign keys exist to guarantee. 15
is the floor and there is no plan to lower it, so an operator reading this should budget the server
upgrade rather than wait for a release that removes the requirement.

### RabbitMQ baseline and upgrade

Compose requires `CERBIX_RABBITMQ_IMAGE` on every invocation: no default can safely describe both
an old 3.12 data volume and one already upgraded to 4.3. A fresh base-dev install uses the guarded
initializer, which refuses to overwrite a pin or attach the template to an existing broker volume:

```bash
make dev-init
make dev-up
```

For retained queues/messages, first set the env file to the image that already owns the volume.
Before every hop, quiesce all Cerbix publishers/consumers, record and accept/drain the remaining
queue depth per the maintenance plan, cleanly stop RabbitMQ, and take a storage-consistent volume
snapshot (or prepare a Rabbit-supported blue/green old-cluster switchback). Never snapshot a live,
mutating broker and call it a rollback point. RabbitMQ does **not** support downgrade or a direct
3.12→4.3 jump.
See the vendor [upgrade guide](https://www.rabbitmq.com/docs/upgrade) and
[release support table](https://www.rabbitmq.com/release-information).

First migrate the Cerbix test-queue shape while the broker is still 3.12:

1. Stop new Test Connection requests and drain/stop every old worker in the region.
2. Run `docker compose --env-file <deployment.env> -f <compose.yml> exec rabbitmq rabbitmqctl
   list_queues name durable auto_delete exclusive consumers messages` and wait until
   `checks.tests.<region>` / `checks.tests.v2.<region>` / `checks.tests.v3.<region>` have no
   consumers and auto-delete. The v3 test carrier is served whenever `secrets.dispatch_envelope`
   is `enforced`, alongside v2 and by the same consumer code.
   If an empty stale queue remains, delete only that named empty test queue; never delete a queue
   with messages.
3. Deploy the new worker binary against 3.12. Worker readiness now waits for both enabled test
   consumers. Verify each test queue reports `durable=true auto_delete=true exclusive=false`.
4. Run the live v1/v2 gate:

```bash
CERBIX_TEST_RABBITMQ_URL='amqp://user:pass@broker:5672/' \
  go test -race ./internal/dispatch -run 'TestAMQPRoundTrip|TestEveryTestCarrierAnswersOnItsOwnQueue' -count=1 -v
```

The second test publishes a Test Connection on **every** carrier an executor serves — v1, v2 with
envelope v1, v3 with envelope v2 — and fails if any of them does not answer. It exists because the
v3 carrier once had a consumer that admitted nothing (D-0246): the queue was declared and bound,
and every delivery on it was dead-lettered.

Then advance the broker one supported hop at a time. The commands below use `docker/.env.dev`;
production uses its filled `docker/.env`. Before each next image, enable all stable feature flags,
stop every Cerbix role, cleanly stop the broker, take the offline snapshot, persist the next image
in the env file, and start it. After start, repeat health/feature/queue checks before starting roles:

```bash
DC='docker compose --env-file docker/.env.dev -f docker/docker-compose.yml'
$DC exec rabbitmq rabbitmqctl enable_feature_flag all
$DC exec rabbitmq rabbitmq-diagnostics -q ping
$DC exec rabbitmq rabbitmqctl list_feature_flags
$DC exec rabbitmq rabbitmqctl list_queues name messages consumers durable auto_delete
$DC stop cerbix api scheduler worker
$DC exec rabbitmq rabbitmqctl stop
# take an offline/storage-consistent snapshot now

# Persist the next supported hop in docker/.env.dev, then:
$DC up -d rabbitmq  # 3.12→3.13, then repeat for 3.13→4.2 and 4.2→4.3
```

The geo stack has an independent volume and pin. Perform the same queue, feature-flag, clean-stop,
snapshot, and per-hop checks using its own explicit command surface; do not reuse `.env.dev`:

```bash
GEO_DC='docker compose --env-file docker/.env.geo -f docker/docker-compose.geo.yml --profile geo1 --profile geo2'
$GEO_DC exec rabbitmq rabbitmqctl enable_feature_flag all
$GEO_DC stop scheduler api worker-core worker-geo1 worker-geo2
$GEO_DC exec rabbitmq rabbitmqctl stop
# take an offline/storage-consistent snapshot, persist the next image in docker/.env.geo, then:
$GEO_DC up -d rabbitmq
```

The env-file update is part of the commit point: every later Compose command must use that same
file. A one-shot shell override is forbidden because the next unqualified command could attempt an
unsupported downgrade against the upgraded volume.

Do not roll an upgraded data directory back by starting an older image. On a failed hop, stop the
new node and restore that hop's volume snapshot with its old image, or switch clients back to the
untouched blue/green cluster. To roll the *application* back across the durable test-queue change,
stop new workers, confirm both test queues are empty, delete those two named queues, then start the
old workers. A disposable dev broker may be recreated only after explicitly accepting loss of its
queued messages.

On 4.3, `checks.tests.<region>` and `checks.tests.v2.<region>` must report `durable=true`,
`auto_delete=true`, `exclusive=false`. Do not enable the deprecated
`transient_nonexcl_queues` compatibility switch: Cerbix no longer needs it. The queue remains
shared by workers in the region and disappears after its last consumer leaves. Its definition,
not an in-flight RPC message, is durable. A repeating
`INTERNAL_ERROR - Feature transient_nonexcl_queues is deprecated` means an old worker binary is
still declaring the former queue shape; finish the worker rollout before treating the region as
ready.

## SLA / SLI

Availability is computed from heartbeats over rolling windows (24h / 7d / 30d / 90d):

- `GET /api/v1/monitors/{id}/sla` — per-window uptime %, avg latency, and (if an SLO target
  is set) the error budget.
- `PUT /api/v1/monitors/{id}/sla-target` — `{"objective":99.9,"window":"30d"}` sets the SLO.
- `GET /api/v1/projects/{id}/sla` — project-level SLI across its monitors.
- `POST /api/v1/projects/{id}/maintenance` — `{"monitor_id"?,"starts_at","ends_at","reason"}`
  schedules a window; `GET` lists; `DELETE /api/v1/maintenance/{id}` removes.

Heartbeats inside a maintenance window (monitor- or project-scoped) are **excluded** from
SLI numerator and denominator. SLI is computed by direct SQL over `heartbeats`; a
TimescaleDB hypertable + continuous aggregates is a future optimization for large volumes.

## Troubleshooting

| Symptom | Check |
| --- | --- |
| Exit code 1 on start, `config_load_failed` log | Config path/keys/values; see `docker/config.example.yaml`. |
| Exit code 1, `db_migrate_failed` / `db_connect_failed` | DSN, DB reachability, credentials, migration SQL. |
| Exit code 1, `oidc_init_failed` | Keycloak issuer URL reachable? discovery endpoint correct? |
| `/api/*` returns 401 | Missing/expired session cookie; log in via `/auth/login`. |
| `/auth/callback` 400 `invalid or expired login state` | Flow expired (>10m) or reused; retry login. |
| `/readyz` returns 503 `database_unreachable` | DB down or network; check `cerbix_database_up` and the `db_ping_failed` / `not_ready` log lines. |
| `/readyz` returns 503 `broker_unreachable` | RabbitMQ down or unreachable from this process; check `cerbix_broker_up` and the `broker_lost` log. Readiness recovers on reconnect. |
| `/readyz` returns 503 `shutting_down` | Expected during graceful shutdown. |
| `/readyz` or `/metrics` returns 404 | `server.ops_listen` is set: they are served on the ops port only. |
| Port already in use | Change `server.listen` in config. |

> Sections for broker outages, scheduler failover, and SLA backfill are added as those
> subsystems land.

## Monitoring as Code file providers (FR-017)

Static `providers.file.<name>` blocks reconcile ProjectBundle YAML into provider-owned
monitors without a restart/reload. Owned by `--role api`/`all` only (scheduler/worker/agent
parse the config but never watch the directory).

**Deployment invariant (HA):** every `api`/`all` replica MUST see identical provider-directory
content (shared read-only volume, identical ConfigMap, or identical git-sync checkout). One
replica per provider applies at a time (a PostgreSQL advisory lock, distinct per provider);
the lock prevents concurrent apply but cannot tell a stale local directory from a fresh one,
so divergent content across replicas is an operator error. Alert if replicas disagree.
Since iter-0231 the provider's leader holds its lock on a connection of its own and fences every
apply and attempt record by an epoch in `leader_epochs`; a deposed leader logs
`file_provider_leadership_lost` (see "Leadership: the lock connection and the epoch fence", which also
gives the pool's required size per provider count).

**Alerting (fleet-level):** local follower readiness cannot prove an active provider leader.
Alert on `time() - cerbix_file_provider_last_success_timestamp_seconds{provider=...}` exceeding
an operator window (e.g. 3× `resync_interval`), and on a rising
`cerbix_file_provider_bundle_errors{provider=...}` — a persistently invalid or half-written
bundle keeps last-known-good running while the desired generation is rejected (degraded).

**A bundle slug another monitor holds (`slug_taken`).** A monitor the bundle creates with a slug that a
monitor of the same project already holds (one made in the interface, or by another provider) is
refused by name: the bundle's status is `rejected`, its `last_error` reads `slug_taken [<uid>]: the slug
"<s>" is held by another monitor of the project`, the throttled WARN `file_provider_apply_failed` carries
`reason=slug_taken` and `slug`, and it counts in `bundle_errors`. The other projects of the scan apply.
Like any other refusal of the scan, it holds `last_success` back until the conflict is gone. The slug of
an existing monitor cannot be changed, so resolve it on one of two sides: change the bundle monitor's
`slug` (it defaults to its uid) to one no monitor of the project holds, or delete the monitor that holds
the slug and, if it is still needed, recreate it after the next scan has applied the bundle (a monitor
created in the interface then takes the next free slug). The next clean scan advances `last_success`.

**Degraded vs down:** an invalid dynamic bundle, a duplicate-project file, or a temporarily
unreadable directory rejects the desired generation and marks the provider degraded — it never
restarts the process or mutates the committed runtime. A directory that disappears is NOT a
desired deletion (last-known-good is kept, orphaning is suspended). A truly-absent valid bundle
orphans then disables after `orphan_grace_period` (0 = immediate); history is never hard-deleted.

**Diagnostics API:** `GET /api/v1/admin/file-providers` (global admin) returns
`{bundles, providers}` — persisted per-bundle status/last-error/generation AND this process's
live runtime view of every configured provider (leadership, last scan, last success, counts),
including configured-but-idle providers. Leadership/scan times are process-local: query each
`api`/`all` replica to see which one currently leads. `?provider=<name>` narrows to one provider.
`GET /api/v1/organizations/{orgID}/file-providers` (org admin) returns `{bundles}` scoped to that
organization only (no cross-tenant path/error). Collection keys are stable: an empty result is
`[]`, never `null` or an omitted key.

**Startup wiring:** every role that owns file providers (`api`/`all`) must mount every configured
provider root at the exact static-config path and read-only. The shipped single and distributed
Compose profiles mount `./monitoring.d` at `/etc/cerbix/monitoring.d:ro`. A missing or unreadable
root is a fail-fast `file_provider_startup_failed`: the process cancels and drains started
background work before closing the dispatcher/database and exits non-zero. Fix the mount or
permissions; do not create the directory at runtime or downgrade the provider silently.

**Smoke:** `e2e/mac-smoke.sh` proves the full live lifecycle on a throwaway DB with the process
never restarting: create → scheduler executes the file-managed monitor → in-place semantic
update (generation bump, same DB id) → last-known-good on invalid input → orphan-disable (no
hard delete) → restore (same DB id and push token). It starts a Postgres container of its own, or
creates and drops a database of its own in the container `PG_CONTAINER` names (`PG_USER`,
`PG_PASSWORD`); every container, database, role and port is the run's own (`e2e/smoke-lib.sh`), so
two runs — two worktrees — do not meet, and it removes only what it made.

## Notification channels: editing and credential rotation

A channel is edited in place — Settings → Notification channels → **Edit** on the row, or
`PATCH /api/v1/notification-channels/{id}` (editor+) with any of `name`, `config`, `enabled`.
A body naming none of the three is a 400 rather than a silent no-op.

Rotating a credential does NOT mean deleting and recreating the channel any more, so the
monitors, escalation steps and service alert routes that point at it keep pointing at it:

```bash
curl -sS -X PATCH "$CERBIX_URL/api/v1/notification-channels/$ID" \
  -H 'Content-Type: application/json' -b "$COOKIE" \
  -d '{"config":{"bot_token":"NEW-TOKEN","chat_id":"1000"}}'
```

Two rules explain every surprise here:

- **A blank secret keeps the stored one.** `url`, `bot_token` and `smtp_password` are never
  returned by the API (`internal/domain/notification.go`, `SecretChannelConfigKeys`), so an
  edit form is not given them; sending one empty — or omitting it — leaves the stored value
  alone, and only a non-empty value replaces it. Every other key is stored exactly as sent,
  which is how an optional field such as `smtp_username` is cleared.
- **The merged config still has to satisfy the type.** Clearing `chat_id` on a Telegram
  channel is a 400 naming the required keys, and the stored row is untouched — an edit
  cannot leave a channel undeliverable.

The channel TYPE is not editable: another type requires another config, which is a new
channel. A body carrying `type` is refused as an unknown field. Pausing is unchanged —
`{"enabled":false}` keeps the config and delivery skips the channel.

## Alert-routing tenant guard (migration 00106)

Alert routing can wake a human, so monitor/channel links, escalation targets, on-call
participants and overrides are constrained to one project at both the store and schema layers.
The API returns a generic `400` for a missing, malformed or foreign routing reference; it does
not reveal whether the id exists in another tenant.

Migration `00106_alert_routing_tenancy.sql` is deliberately fail-fast and deletes nothing. It
backfills `project_id` on monitor links and overrides, installs composite foreign keys, and
validates JSONB policy/schedule references. If deployment stops on this migration, keep the old
application version running, identify and correct the invalid references after confirming the
intended project ownership, then rerun the migration. Do not drop the guard, fabricate a project
id, or add runtime fallback.

Useful read-only checks before retrying are:

```sql
SELECT mn.monitor_id, mn.channel_id, m.project_id AS monitor_project, c.project_id AS channel_project
  FROM monitor_notifications mn
  JOIN monitors m ON m.id = mn.monitor_id
  JOIN notification_channels c ON c.id = mn.channel_id
 WHERE m.project_id <> c.project_id;

SELECT o.id, o.schedule_id, o.channel_id, s.project_id AS schedule_project, c.project_id AS channel_project
  FROM oncall_overrides o
  JOIN oncall_schedules s ON s.id = o.schedule_id
  JOIN notification_channels c ON c.id = o.channel_id
 WHERE s.project_id <> c.project_id;
```

For JSONB references, inspect escalation `steps` and schedule `participants` against
`notification_channels.project_id` / `oncall_schedules.project_id`; repair through the
project-scoped API where possible. A successful retry needs no manual backfill and emits no new
high-cardinality metric; migration failure and existing API error telemetry are the operational
signals.

## Status pages bound to another organization's project (iter-0227, D-0292 K)

Before iter-0227, an organization admin could create a status page in their own organization with
another organization's `project_id`. `status_pages.project_id` references only `projects(id)`, and the
scope trigger fires only on UPDATE, so nothing stopped it. The create door and the store now refuse
such a project with the answer a nonexistent project gets. The reads ignore a foreign binding that is
already stored, so the page shows and mails nothing of that project. Since iter-0229 (D-0294) the schema
refuses it too: migration 00124 adds the foreign key `status_pages_project_org_fkey`, `(project_id,
org_id) → projects (id, org_id)`, and every new page and every change of a page's `project_id` or
`org_id` to another organization's project fails with SQLSTATE 23503 on that constraint. The key is
added `NOT VALID`, so an upgrade over such a row does not fail. Rows already stored are **not
changed** by the upgrade and stay editable. Run this read-only query once after upgrading:

```sql
SELECT kind, page_id, page_slug, page_org, component_id, ref_id, ref_org
  FROM (
    SELECT 'page_project' AS kind, sp.id AS page_id, sp.slug AS page_slug, sp.org_id AS page_org,
           NULL::uuid AS component_id, sp.project_id AS ref_id, p.org_id AS ref_org
      FROM status_pages sp JOIN projects p ON p.id = sp.project_id
     WHERE p.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_org', sp.id, sp.slug, sp.org_id, c.id, c.org_id, c.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
     WHERE c.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_project', sp.id, sp.slug, sp.org_id, c.id, c.source_project, p.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
      JOIN projects p ON p.id = c.source_project
     WHERE p.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_monitor', sp.id, sp.slug, sp.org_id, c.id, c.monitor_id, p.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
      JOIN monitors m ON m.id = c.monitor_id JOIN projects p ON p.id = m.project_id
     WHERE p.org_id <> sp.org_id
    UNION ALL
    SELECT 'component_service', sp.id, sp.slug, sp.org_id, c.id, c.service_id, p.org_id
      FROM components c JOIN status_pages sp ON sp.id = c.status_page_id
      JOIN services s ON s.id = c.service_id JOIN projects p ON p.id = s.project_id
     WHERE p.org_id <> sp.org_id
  ) found
 ORDER BY kind, page_slug, component_id;
```

`TestTheForeignPageBindingQueryFindsExactlyThePlantedRows` runs this query. Its only difference is text
casts for the test's scan. No rows means there is nothing to do.

**A `page_project` row** means the page `page_slug` of organization `page_org` was bound to project
`ref_id` of organization `ref_org`. Until the upgrade, that page exposed the foreign project to anyone
who could open the page:
- through the render, the history and the RSS feed: the project's incidents (title, status, impact,
  timeline, and the postmortems of incidents resolved in the last 90 days) and its active and upcoming
  maintenance;
- by mail: the page's confirmed subscribers were sent the foreign project's incident notifications;
- by deletion: deleting the project in `ref_org` cascade-deleted the page.

After the upgrade the page shows and mails nothing of that project. What to do:

1. Treat it as a confidentiality incident of `ref_org` and inform its owners.
2. Find who created the page. Use `status_pages.created_at` and the `http_request` access log lines for
   `POST /api/v1/organizations/<page_org>/status-pages` with status 201. A page created before iter-0229
   has no audit row; since then creating, editing and deleting a page write `statuspage.create`,
   `statuspage.update` and `statuspage.delete` to `page_org`'s audit log, with the target
   `page <slug> · id <page_id> …`.
3. Find who read it. Use the `http_request` lines for `GET /api/v1/public/status-pages/<page_slug>` and
   its `/history` and `/feed`, and for `/api/v1/status-pages/<page_id>/render`, `/history` and `/feed`.
4. Find who was mailed. List the page's confirmed subscribers. Where `outbox_deliveries` exists
   (migration 00123), this query lists the foreign project's incident mails that reached them, matched
   by the address hash that table keeps:

   ```sql
   SELECT sp.org_id, sp.slug, sub.email, e.id AS event_id,
          e.payload->'incident'->>'title' AS incident, d.delivered_at
     FROM status_pages sp
     JOIN projects p ON p.id = sp.project_id AND p.org_id <> sp.org_id
     JOIN subscribers sub ON sub.status_page_id = sp.id
     JOIN outbox_deliveries d ON d.target_kind = 'subscriber'
          AND d.target_key = encode(sha256(convert_to(sub.email, 'UTF8')), 'hex')
     JOIN outbox_events e ON e.id = d.outbox_event_id
    WHERE e.topic = 'incident_event'
      AND e.payload->'incident'->>'project_id' = sp.project_id::text
    ORDER BY d.delivered_at;
   ```

5. Remove the binding. Either the page's organization deletes the page
   (`DELETE /api/v1/status-pages/<page_id>`), or an operator unbinds it:
   `UPDATE status_pages SET project_id = NULL WHERE id = '<page_id>';`. An operator can also set it to a
   project of `page_org` that the page's owners name, with the statement below. Since migration 00124 the
   schema refuses a mistyped id of another organization's project (23503 on
   `status_pages_project_org_fkey`); the statement also changes no row unless the project is the page's
   organization's (`UPDATE 0` means the id is wrong); the scope trigger refuses it if a component
   conflicts with the new scope.

   ```sql
   UPDATE status_pages
      SET project_id = '<project_id>'
    WHERE id = '<page_id>'
      AND EXISTS (SELECT 1 FROM projects p
                   WHERE p.id = '<project_id>' AND p.org_id = status_pages.org_id);
   ```

6. Validate the key. When the query above returns no `page_project` row, on a database migrated to
   00124 or later, run once:

   ```sql
   ALTER TABLE status_pages VALIDATE CONSTRAINT status_pages_project_org_fkey;
   ```

   It reads every page and changes none; it takes a `SHARE UPDATE EXCLUSIVE` lock on `status_pages` and
   a `ROW SHARE` lock on `projects`, so pages and projects stay readable and writable while it runs.
   From then on the key covers every row and `pg_constraint.convalidated` is `true` for it. An error
   `insert or update on table "status_pages" violates foreign key constraint
   "status_pages_project_org_fkey"` (SQLSTATE 23503) means a page is still bound to another
   organization's project: the error's `DETAIL` names the `(project_id, org_id)` pair. Nothing was
   changed; run the query again, handle the row it finds with steps 1–5 and validate again. Until it is
   validated, the key still checks every new write; only the rows stored before 00124 are unchecked.

**A `component_*` row** should be impossible: migration 00081's composite foreign keys refuse it. If one
appears, those constraints were dropped or bypassed. Restore them before anything else, then handle the
row like a `page_project` row.

## Synthetic scenarios and their secrets (FR-028)

A synthetic monitor's scenario is a credential-bearing document, and since 2026-09-02 it is
treated as one:

- **At rest** it is ciphertext in `monitors.config`, covered by key rotation and by an
  idempotent startup backfill (`BackfillMonitorConfigEnc`). The backfill is NON-fatal — an
  instance with no `security.encryption_key` starts, stays ready and keeps probing; what it
  refuses is a scenario WRITE it cannot protect. Legacy plaintext scenarios stay plaintext
  until a key is supplied, which is the stated cost of not trading a leak for an outage.
- **On read** a principal who cannot write the monitor receives no scenario at all — not
  plaintext, not ciphertext.
- **In the record** no probe result carries a request URL, for any monitor type: a failure is
  a bounded class plus a host.
- **In the document** a declared credential is a NAMED BINDING: `{{secret:<binding>}}` in the
  scenario, and the project secret's name in the config key
  `scenario_secret_<binding>_ref`. The value is resolved server-side and delivered in the
  credential envelope; it is never stored beside the scenario.

**What is refused, and what is not.** A header whose name is credential-bearing
(`authorization`, `cookie`, `x-api-key`, …) must hold exactly one placeholder and nothing
else; no placeholder may resolve into a URL. A literal pasted into an ordinary header or into
a body is NOT detectable and is not refused — it is protected by encryption at rest and by
read scoping only. Two consequences for an upgrade: a synthetic monitor whose
`authorization`-class header holds a literal fails validation on its next WRITE (it keeps
probing — nothing re-validates on read), and a monitor target carrying credentials in its URL
userinfo is now refused on every surface.

**Testing a scenario before saving it.** A scenario that declares bindings is not testable
before the monitor is saved: that path has no envelope to carry the credential, and the API
answers 400 naming the binding. Build and test the journey first, add the binding, save. The
editor says this at the Test button rather than letting an operator discover it.

**Declaring a binding in the UI** (since iter-0167). On the synthetic monitor form, the
**Scenario secrets** panel sits above the steps: `+ binding` picks a project secret and names
the binding, and the row then shows which secret fills it, where it is used, and the flat key
it is stored as. In a credential-bearing header the value field becomes a binding picker — the
rule is met before a token is pasted rather than after a failed save. Removing a binding on an
ordinary save clears its `monitor_secret_refs` row with it, which is what makes the secret
deletable again. Creating a secret is NOT part of this form: that stays in
**Settings → Secrets**, deliberately.

**A `scenario_secret_*` key on a monitor that is not synthetic.** It is refused at every write
surface, and no released build ever accepted one — as of 2026-09-02 the key exists
only in unreleased builds, and there it is synthetic-only. If a row from a pre-release build somehow exists, it does
not stop the monitor from probing, but it does count against deleting its secret and it blocks
the monitor's next edit. Detect and repair:

```sql
-- Detect (run per instance database):
SELECT m.id, m.project_id, m.type, k AS stale_key
  FROM monitors m, LATERAL jsonb_object_keys(m.config) k
 WHERE m.type <> 'synthetic' AND k LIKE 'scenario\_secret\_%';
```

Repair is an ordinary edit, not a migration: PATCH the monitor with a `config` that omits the
key (the editor already sends the full config on save). The stale `monitor_secret_refs` row is
cleared by that same write, after which the secret is deletable again.

## Async canary monitors (FR-029)

An `async_canary` runs ONE typed asynchronous transaction end to end — submit, correlate, await a
terminal result, assert, validate the cleanup boundary — and reports it as an ordinary monitor. It is
declared in a Monitoring-as-Code bundle as a nested `workflow:` block, **or through the typed form in
the SPA** (Monitors → New → Async canary, since 2026-09-03). The form is typed only: there is no JSON
editor on the create view or the read view, and every refusal appears at the field that caused it
rather than as a 400 after Create. A saved canary reads back into the same form, with the binding
halves recombined from the document's `secret_ref` marker and the flat reference key's name.

**Deployment.** No new role. The executor is a capability of the roles that already exist, so a canary
runs on an ordinary `worker` or `agent` in the monitor's region. Running it on its own host — a VPS in
another provider, outbound HTTPS only — is a DEPLOYMENT choice: start another `agent` for that region.

**A canary reaches only an executor that ANNOUNCED it can run one** (FR-029 invariant 6, built at
iter-0171). An executor announces `<workflow kind>@<version>` — `async_transaction_v1@1` today — and it
announces it from the runner it actually has, three ways depending on the transport:

| Transport | How the executor announces | What an operator checks |
| --- | --- | --- |
| AMQP `worker` | it consumes `checks.canary.<token>.<region>` (and `checks.canary.v3.<token>.<region>` when secrets are enabled) | the queue exists and has a consumer, in the RabbitMQ management UI |
| HTTP-pull `agent` | `workflow_kinds` in its heartbeat, and `X-Cerbix-Workflow-Kinds` on every claim | `SELECT region, capabilities FROM agent_heartbeats` |
| `--role=all` | the in-process runner is this binary | nothing to check — it is announced by construction |

**What a region that cannot run it does.** The scheduler refuses the run and writes ONE ordinary DOWN
heartbeat with a bounded reason, and the two reasons are different because the fix is:

- `no_capable_runner` — nothing in that region announced a canary runner at all. **Start or upgrade an
  executor there.** This is also what you get while a capability lookup is failing (the broker's
  management API is unreachable, the database is down): core refuses rather than dispatching into a
  region it could not verify.
- `capability_mismatch` — a runner IS there and announced another version. **Finish the upgrade**, in
  either direction: core does not send an older contract to a newer runner either.

Both are per-monitor, bounded, and self-healing the moment the fleet is current — nothing queues up,
no other monitor is affected, and the monitor's own `failure_threshold` decides whether it flips. The
old advice ("upgrade the region BEFORE declaring a canary there") is no longer needed: a canary
declared into an un-upgraded region reads DOWN with a reason that names the fix, and starts working by
itself when the executors arrive.

An older `worker` or `agent` binary is not merely filtered by the scheduler — it is physically unable to
receive the job. The AMQP canary queue is one it does not bind; on the pull transport the job carries
the capability it requires and the claim only takes what it declared. That matters in a MIXED fleet,
where the region does announce (its new executor did) and the old one would otherwise get there first.

**The URL policy is not configurable.** HTTPS only; loopback, link-local, private ranges and cloud
metadata are refused after DNS resolution and re-validated on every redirect hop. There is no setting
that relaxes it, in v1 or as a hidden flag, because a flag reachable in production is the policy's own
bypass. A canary cannot be pointed at a LAN service.

**Secrets.** A credential is a BINDING declared once under `workflow.secrets` and referenced by name
at each position. The bundle carries the project secret's NAME; the value is resolved at dispatch,
delivered in the credential envelope, held in memory for one execution and wiped. A credential-bearing
header (`authorization`, `cookie`, `x-api-key`, …) accepts a `secret_ref` and nothing else. **What is
NOT protected, stated plainly:** a credential pasted into an ordinary header or under an innocuous
body key is not detectable and is not refused — the same residual as FR-028's D7.

**Idempotency, and whose half it is.** Every submit carries an `Idempotency-Key` derived from the
monitor, its execution revision and the scheduled WINDOW, so a redelivered message, a re-claimed pull
job and a transport retry carry the same key. **Whether a second submit with that key creates a second
task is the TARGET's contract.** If the target ignores the header, retries duplicate and no cerbix
setting prevents it.

**Artifacts accumulate, and nothing here sweeps them.** `cleanup.kind: lifecycle_prefix` only VALIDATES
that the result path begins with the declared prefix — cerbix has no rights on the object store and
never deletes what it did not create. The reaping policy is the operator's, on the target side; if
nothing sweeps them, a canary running every five minutes creates an object every five minutes forever
and somebody pays for it quietly. `cleanup.kind: none` is legal only with `acknowledged: true`, and
that acknowledgement is visible in the API and the audit trail.

**Concurrency and shortages.** One execution per monitor and at most four per region, both decided by
the scheduler at dispatch. A refused run writes ONE ordinary DOWN heartbeat with a bounded reason —
`region_saturated`, `already_in_flight`, `no_capable_runner`, `capability_mismatch` — and the monitor's own `failure_threshold` decides whether
that flips its status. Those samples **count as unavailable in the service SLI**, like any other DOWN;
the attribution lives in the reason, in `cerbix_canary_dispatch_refused_total` and in the region alert,
not in a silent exclusion from the number.

**Recovery after an executor crash** is bounded by the in-flight lease: `timeout + 60s`. Until it
lapses the monitor does not run, and no operator action is needed to free it. On a pull region the
job's own claim lease is `timeout + 60s` as well, so a journey is never re-claimed while it is still
running.

**Troubleshooting by stage.** A failure names its stage and a bounded class and NOTHING else — no URL,
no body, no header, no secret, no correlation id, no object path. That is deliberate, and it means the
diagnosis path is the stage plus the target's own logs:

| Stage | What it means |
| --- | --- |
| `submit` | the transaction was never created: transport class, or a status outside `accepted_status` |
| `correlate` | the response arrived and carried no usable correlation id (missing, repeated, over-long, malformed) |
| `await_result` | no terminal outcome: a declared failure state or event, a poll attempt limit, a stream that ended, a timeout |
| `assert_result` | the result arrived and did not say what the contract requires — a missing field, or a journey slower than `max_latency` |
| `cleanup_validation` | the result landed outside the declared lifecycle prefix |

**Fixture rotation is a RELEASE.** `fixture_ref` names an entry compiled into the binary with its
SHA-256 pinned, so an operator cannot point the canary at a file of their choosing — that would be an
exfiltration primitive. Changing a fixture means changing the pin and shipping a new binary.

**Secret rotation** needs no monitor edit: rotate the value in the project inventory. Renaming a secret
a FILE-MANAGED canary references is refused, as it is for every file-managed monitor.

## Project secret inventory and credential dispatch (FR-020)

Secret values are write-only project data. Core materializing roles (`all`, `api`,
`scheduler`) hold the at-rest master and dispatch public configuration; executor roles
(`worker`, `agent`) must hold only their own region's dispatch keyring. Startup rejects an
executor config containing `security.encryption_key` or `previous_keys`.

### Enable or roll out

Use an expand-then-enable rollout; never temporarily send credentialed jobs through v1:

1. Configure `security.dispatch` on every process and set
   `secrets.dispatch_envelope: enforced`, while leaving `secrets.enabled: false`. Core roles
   also need `security.encryption_key`; executor configs must not contain it.
2. Roll all workers/agents. Confirm that every credentialed region has a live consumer for
   the carrier generation core will emit into it — a worker consuming
   `checks.jobs.v2.<region>`, or a pull agent whose heartbeat declares
   `credential_envelope` — and that `/readyz` is 200 on executors. Core will not emit a
   generation a region has not proven it can open, so a region that stays silent here goes
   to the §4.4.4 operational rejection rather than to DOWN.
3. Roll core roles, then set `secrets.enabled: true`. The Secrets API and `*_ref` writes are
   unavailable until this final switch; there is no accepted-but-undispatchable legacy mode.

`security.dispatch.default` is a single trust-domain fallback. Combining it with explicit
regional keyrings requires `shared_trust_acknowledged: true`; this deliberately sets
`cerbix_dispatch_shared_trust 1` and fires the informational posture alert.

### Rotate the at-rest master

1. Put the new key in `security.encryption_key` and retain the old key in
   `security.previous_keys` on every core role. Do not place either on executors.
2. Roll core roles so all readers can decrypt old rows while writers use the new primary.
3. Run `cerbix reencrypt --config <core-config>`. A zero exit is a bounded fixed-point proof
   that no `project_secrets` row remains under an old key; an exhausted convergence budget
   exits non-zero. Exact-ciphertext CAS prevents a concurrent secret rotation from being
   overwritten. The command also re-encrypts the older secret-bearing tables.
   A person's phone number that two replicas accepted for two people under the two keys is
   settled by the yield rule and logged as `user_phone_released` (user ids only). One that
   cannot be settled while its row is in use is logged as `user_phone_rehash_skipped` and left
   under the old key; the run still processes every other table and then exits `3`
   (completed, rows skipped). Exit `3` means: keep the old key and run the command again.
4. Remove the old key only after an exit `0` and once every core replica has the new config. Run
   the command again after concurrent rotations if it reports non-convergence, and after any
   exit `3`.

### Carrier generations: roll forward, and drain before support is dropped

A carrier generation is the pair of physically separate queues and claim endpoints that
carries one envelope generation: generation 2 (`checks.{jobs,tests}.v2.<region>`,
`/api/v1/agent/v2/*`) carries envelope v1, generation 3 (`…v3…`) carries envelope v2, which
is the one that binds the execution body. Envelope and carrier are numbered separately on
purpose: to every already-deployed executor, generation 2 already MEANS envelope v1, so a
new binding has to arrive on a new carrier rather than redefine an old one.

Three separate things, which this runbook previously ran together:

**1. Rolling forward — executors before core, no manual drain.** Upgrade executors first, as
in "Enable or roll out" above. Nothing else is required: a capable executor consumes and
claims EVERY generation at or below its capability, so a mixed fleet is a supported steady
state and ordinary monitors keep running throughout.

**2. Which generation core emits is an EXISTENTIAL check, not a fleet-wide one.** A region
moves to generation 3 as soon as ONE credential-ready capability-2 executor exists there —
a capability-1 straggler does not hold it back. The consequence to plan for is therefore the
opposite of "the rollout stalls": credentialed work in that region concentrates on the
capable executors, and if the last of them goes away, generation-3 rows sit unclaimed until
its heartbeat ages out (45s) and core falls back to generation 2. Size the capable set
accordingly rather than relying on one upgraded replica.

**3. Dropping support for an old generation is a RELEASE, not an operator action.** The
current binary always consumes every generation it can open; there is no switch that stops
the old consumer. Support is removed by a future version that no longer declares it. What an
operator must do is prove the old generation is drained BEFORE deploying such a version:

1. Compare the capable executor count with the inventory you expect, not with itself:
   `SELECT region, agent_id, capabilities->>'credential_envelope' FROM agent_heartbeats
   WHERE seen_at > now() - interval '2 min' ORDER BY region, agent_id` for pull, and the
   consumer count on `checks.jobs.v3.<region>` against the replica count you deployed for
   AMQP. A consumer count alone says how many are attached, not that every expected worker
   was upgraded.
2. Confirm core has stopped emitting the old generation into that region: no NEW rows appear
   at it over several scheduler ticks —
   `SELECT protocol_version, count(*) FILTER (WHERE expires_at > now()) AS live,
           count(*) FILTER (WHERE expires_at <= now()) AS expired
      FROM pull_jobs GROUP BY 1 ORDER BY 1` — and the same query against `pull_tests`. Both
   tables matter: a Test Connection leaves a `pull_tests` row exactly like a scheduled probe
   leaves a `pull_jobs` one.
3. Wait out the maximum job/test TTL so live rows expire and in-flight AMQP work drains,
   then inspect and explicitly purge `checks.dead` (for example
   `rabbitmqctl purge_queue checks.dead`), or record that any retained old-generation payload
   is intentionally unrecoverable.
4. Expired rows are removed by the leader's housekeeping tick, which runs **hourly** — so
   `live = 0` is not the same as "no rows". Either wait for that tick, or remove only rows
   that have ALREADY expired:
   `DELETE FROM pull_jobs WHERE protocol_version = 3 AND expires_at <= now();`
   `DELETE FROM pull_tests WHERE protocol_version = 3 AND expires_at <= now();`
   Never delete unexpired rows: those are work an executor may still legitimately claim.
5. Prove zero in BOTH tables before deploying the version that drops support, because the
   rollback fence counts them together:
   `SELECT (SELECT count(*) FROM pull_jobs WHERE protocol_version = 3)
         + (SELECT count(*) FROM pull_tests WHERE protocol_version = 3);`

Migration `00063` refuses to roll back while any generation-3 row exists in either table and
reports the total. That refusal is step 5 enforced where a rollback would otherwise discard
pending jobs and in-flight Test Connections.

### Carrier generation 4 — the expected-run ledger, and what a rollback costs

Generation 4 (`checks.jobs.v4.<region>`, `/api/v1/agent/v4/jobs`) carries JOB IDENTITY: the job id,
its issue instant, and the DUE WINDOW the run answers (FR-032). It is not an envelope generation —
it adds identity on top of what generation 3 carries, and its envelope is still v2 — so everything
in "Carrier generations" above applies to it unchanged, with three additions.

**1. Selection needs an announcement AND the flag.** A region is emitted at generation 4 only when
its executors announce the capability — an AMQP worker by consuming the v4 queue, a pull agent by
declaring `capabilities.ledger` on its heartbeat, an in-process `role=all` runner by being this
binary — and `ledger.carrier_enabled` is on. Check both before concluding the ledger is broken:

```sql
SELECT region, agent_id, capabilities->>'ledger' AS ledger
  FROM agent_heartbeats WHERE seen_at > now() - interval '2 min' ORDER BY region, agent_id;
```

and the consumer count on `checks.jobs.v4.<region>` for AMQP. An agent announces the capability
only after a v4 claim has actually SERVED it, so a fresh agent advertises nothing until its first
successful claim — that is deliberate: announcing what you do not claim authorizes core to place a
row nobody will take, and the monitor then has no outcome until the row's TTL.

**2. With the flag OFF the ledger still records, and every window reads `unknown`.** Recording what
was EXPECTED is not gated; only the carrier is. So turning the flag on starts producing truth from
the next tick with no backfill, and turning it off costs TRUTH rather than correctness — windows
stop being answerable, and nothing is lost or double-probed.

**3. A rollback drains through paths that already exist, and TTL is the bounded fallback rather
than the drain.** On rollback the scheduler stops selecting 4 and immediately resumes publishing at
the region's previous generation. In-flight work then reaches a terminal state on FOUR paths across
two surfaces, which is worth stating because every earlier version of this rule named one:

| Surface | The ordinary path | The bounded fallback |
| --- | --- | --- |
| `pull_jobs` | `AckPullJobs` deletes the row once the agent has reported | `PurgeExpiredPullJobs` removes it past its TTL |
| `pull_tests` | `GetPullTestResult` deletes the row as its caller CONSUMES the result | `PurgeExpiredPullTests` removes it past its TTL |

On `pull_tests` that distinction has teeth: a row whose probe has finished holds an answer nobody
has read yet, so treating expiry as the drain describes discarding it as routine. Follow steps 1–5
of "Dropping support for an old generation" with `protocol_version = 4`, and note that migration
`00102`'s rollback drops `expected_runs` and `monitor_schedule` — the ledger's own history — while
`00101`'s refuses while any generation-4 pull row is pending. The second is boundary safety; the
first is a deliberate data loss you are accepting when you roll back past the ledger, and the
windows it drops cannot be reconstructed.

**Async canaries have no generation-4 carrier in this release**, so their windows read `unknown`
permanently rather than transiently. That is a stated limitation, not a symptom.

### A window that says `reserved`, and what an operator does about it

FR-032 phase F (spec §7.4, `D-0243`) put the ledger's write BEFORE the dispatch: the core records the
window with its minted identity, then hands the job to the transport, then records what the transport
did. A window that reaches the second step and not the third reads **`reserved`** — the identity was
minted and committed, and no dispatch is recorded for it.

**It is neither absence verdict, and that is the point.** `expected_never_issued` asserts that no run
happened, which is not what is known here; `issued_never_claimed` asserts that a job was PUBLISHED,
which is exactly what a reserved window cannot say. On the panel it is a neutral outline — not the
missed-run outline — and it licenses no stroke and is excluded from the coverage numerator while
counting in its denominator.

**Where it comes from, in decreasing order of how much you should care:**

| Cause | What you see | What to do |
| --- | --- | --- |
| the publish failed | `withheld_reason = publish_failed` — the ONLY value this column takes besides empty, enforced by the CHECK and by the store method, so a reason you do not recognise cannot come from cerbix | the transport is the subject — check the broker or the region's executors. The ledger is telling you the truth about a run that did not go out |
| the process died between the two steps | `reserved` with an empty `withheld_reason` | expected after a crash or a leadership handover; a NEW leader deliberately does not republish a reserved window, so exactly one probe is lost per reserved window |
| a steady trickle on a healthy stack | many `reserved` with no reason | this is not normal. It means the confirm statement is failing — look for `confirm_expectations_failed` in the leader's log |

```sql
SELECT withheld_reason, count(*)
  FROM expected_runs
 WHERE reserved_at IS NOT NULL AND issued_at IS NULL AND terminal_at IS NULL AND claimed_at IS NULL
 GROUP BY 1;
```

**A late-arriving result still completes a reserved window.** The terminal outranks the missing
confirm, so a run whose result comes back before the confirm reads `covered`; `issued_at` stays NULL
because it belongs to the confirm and to nothing else — an executor's echo may never set it.

**One operational cost is stated rather than discovered: a failed publish now costs one INTERVAL,
not one tick.** The expectation has already moved when the transport refuses the job, so the
in-memory instant moves with it. Before phase F the monitor retried within a second; it now waits for
its next window. During a broker outage that is the difference between one reserved window per
interval and one per tick.

**Migration `00103` and its rollback.** It adds `reserved_at` and `withheld_reason`. Its DOWN is
deliberately not guarded the way `00101`'s is, and the reason is directional: rolling it back does
not discard in-flight work, it makes every window currently between reserve and confirm
indistinguishable from one that was published — the reading phase F exists to end. Rolling back past
it means accepting the pre-phase-F reading of the ledger.

### The expected-run ledger: what to watch, and what a number there means

`expected_run_retention_days` (14, bounds 2–90) is the ledger's own window and is deliberately below
the heartbeats' 30 and the gate ledger's 90: a window's evidentiary value decays faster than a
heartbeat's. The leader's hourly maintenance pass creates tomorrow's partitions, drops those whose
whole range is past the cutoff, and purges rows that leaked into the DEFAULT partition — the last of
which the gate ledger's retention never has to do, because this table has a default partition
precisely so an insert is never lost and having one means retention must reach into it.

`cerbix_expected_runs_hot_update_ratio` is the storage design's own gate (spec §11). It is ONE
unlabelled gauge over the retention window — partition names are unbounded over time, so labelling
by them would be a high-cardinality mistake — and it is **not published at all** while nothing has
updated: the ratio is undefined then, and 0 or 1 would be a lie in whichever direction happened to
be convenient. Its two inputs, `cerbix_expected_runs_updates` and
`cerbix_expected_runs_hot_updates`, are exported once the pass has sampled.

**Both inputs are GAUGES and not `_total` counters, and the difference matters when you graph
them.** They are `pg_stat_user_tables` sums across the RETAINED partitions, so when retention drops
a partition the series falls by that partition's share. A `_total` counter that falls is read by
Prometheus as a process restart, and `rate()` over it then reports traffic that never happened.
Graph them as levels, or take the ratio, which is what the gate is about.

**All three appear only while a LEADER is running**, because the maintenance pass that samples them
is the leader's. On an `api`-only or `worker` process they are absent, and that absence is not a
fault. If they are absent on the process holding the leader lock, the sampler is not wired — which
is the shape this section documented for a release in which no binary exported them at all.

**A ratio below 0.90, sustained past 1,000 updates, is a design signal rather than an incident.**
It says HOT pruning is not reclaiming versions fast enough at this installation's arrival spread,
and the response is the append-only variant the spec keeps specified for exactly this outcome — a
storage-layer swap behind the same read API. Do not respond by lowering `fillfactor` expectations or
by widening retention; neither addresses what the number says.

**Reading a window's verdict.** `covered` is the only verdict that licenses a stroke on the Response
time panel. `covered_late` means a run happened and produced an admissible outcome but was issued
later than the interval that spaced its window, so the observation is too far away to prove it — it
is not a failure and not an alert. `unknown` means the window was dispatched below the ledger
carrier, which is the ordinary reading during a rollout and permanent for async canaries.
`expected_never_issued` covers both a window nothing ran in and one cerbix deliberately skipped,
with `skip_reason` telling them apart. And **before `ledger_from` a surface may claim nothing at
all** — not covered, and not never-issued either.

### Rotate a regional dispatch key

At-rest `reencrypt` does not touch broker or pull payloads. For one region:

1. Deploy `{primary: new, previous: [old]}` to materializers and executors. Executors must
   receive the overlap before materializers begin sealing with the new primary.
2. Verify executor readiness and that
   `cerbix_executor_probe_error_total{reason=~"unknown_key_id|decrypt_auth_failed"}` is not
   increasing.
3. Retain the old key for at least the maximum job/test TTL and until pull leases have
   drained. Also inspect and explicitly purge `checks.dead` (for example
   `rabbitmqctl purge_queue checks.dead`) or record that any retained old-key poison payload
   is intentionally unrecoverable.
4. Only then remove the old entry from `previous` everywhere.

A leaked regional key opens all retained payloads for that region until ACK/TTL/dead-queue
purge. Rotating a Cerbix inventory value fences results through `execution_revision`, but it
cannot recall a job already materialized; immediate revocation requires changing the
credential at the monitored target.

### Diagnose failures

| Symptom | Meaning / action |
| --- | --- |
| `CerbixCredentialDispatchUnavailable` or rising `cerbix_secret_resolution_failed_total{reason="no_capable_executor"}` | The scheduler withheld a credentialed job because its authoritative region has no credential-ready executor for the carrier generation core would emit. Check region routing, consumer counts on that region's `checks.jobs.v2`/`v3` queues, pull-agent heartbeat `credential_envelope` capability, and keyring presence. Capability is GENERATIONAL: an executor that only opens envelope v1 is not evidence of readiness for a region core is about to emit envelope v2 into. This is not DOWN. |
| `CerbixCredentialEnvelopeFailures`, executor `/readyz` 503 | A job could not be opened. Readiness degrades on a PERSISTENT mismatch, so a 503 means repeated failures; a single mismatch does not by itself degrade readiness but is still actionable, never expected. During a CORRECT rotation the old key is still in `previous`, so its envelopes open normally and produce no error at all — an `unknown_key_id` means the key was removed too early or a payload was left undrained, which is a real fault. Compare region and key ids across core/executor configs; retain both rotation keys. Values and ciphertext must never be copied into tickets or logs. A successful decrypt restores readiness. |
| Monitor detail shows `last_probe_error` | Typed execution diagnostic only: no heartbeat/status/SLA mutation occurred. A revision-valid live UP or DOWN result clears it; stale or SLA-only results do not. |
| Secret ref bundle is rejected/frozen | Create the named secret in the bundle's project, or correct `password_ref`. The file provider preserves last-known-good and never resolves across projects. |
| Test Connection answers `no worker queue for region "R" (AMQP 312 NO_ROUTE)` **immediately** | The API published on a carrier NOBODY in that region has bound. The commonest cause is not a dead region but a fleet that disagrees with itself: the API enforces credential envelopes (`secrets.dispatch_envelope: "enforced"`) and the region's executor does not, so the executor started only the v1 test consumer while the API published on v2/v3. Compare `secrets.dispatch_envelope` across the API/scheduler config and every executor config for that region, then `rabbitmqctl list_queues name consumers` and look for `checks.tests.v2.R` / `checks.tests.v3.R` with a consumer. An executor that enforces MUST also hold that region's `security.dispatch` key — and MUST NOT hold `security.encryption_key`, which `ValidateSecretsForRole` refuses. |
| Test Connection answers `probe_error: <reason>` **immediately** | The queue exists, a consumer took the delivery and REFUSED it, and it told you so. The reason comes from the bounded executor vocabulary — `decrypt_auth_failed` covers every structural rejection (a wrong or missing envelope, a mismatched carrier, a forbidden field set) and `unsupported_version` an envelope generation this executor does not implement at all. It is deliberately non-oracular: it never says which way a forgery was wrong. **The poison body is also on `checks.dead`**, tagged with the carrier that dropped it, and that is where the detail is. When a body IS dead-lettered, read it through the management API and look at its `x-cerbix-source` header (`tests.v1`/`tests.v2`/`tests.v3`, `jobs.v2`…) and its `credential_envelope`. A generation >= 2 carrier admits only a delivery that carries the envelope THAT carrier defines; anything else is dead-lettered for exactly this inspection. Do not read the delivery's own `protocol_version` as the carrier — the queue is the carrier (§4.7, D-0160). |
| Test Connection answers `no worker responded in region "R"` **after the full timeout** | Read it as what it says: NOBODY ANSWERED. Since 2026-09-06 a refusal is ANSWERED — see the row above — so a full timeout no longer means the delivery was refused. It means the consumer took the message and produced nothing: an executor that died mid-probe, a probe that outran the RPC deadline, or a reply that could not be published. Check the executor's log and `rabbitmqctl list_queues name consumers` for that region's carrier queues; `checks.dead` will be EMPTY for this case, because nothing was dead-lettered. |
| PostgreSQL `sslmode=require` | Intended: transport encrypted, server identity not verified; `verify-ca`/`verify-full` verify it. **Not true in v0.1.0-beta.1 through v0.3.9** (sec-hardening-3 T-1a, found 2026-11-14): the probe connected in plaintext under every `sslmode`, and `verify-*` verified nothing. **Fixed in iter-0213 (D-0280);** see "PostgreSQL monitor TLS" below. On a version older than the one that carries the fix (v0.4.0), treat every postgres monitor's credential as sent over plaintext. MySQL/Redis ref monitors default to verified TLS; disabling TLS or `tls_skip_verify` is an explicit audited posture. |

Prometheus rules are in `docker/alerts/secret-inventory.rules.yml`. The live smoke
`e2e/secret-inventory-smoke.sh` covers inventory → MaC ref → wrong-key pull-agent degradation
→ correctly keyed recovery/JIT decrypt → real PostgreSQL UP → rotation fence and guards.

## PostgreSQL monitor TLS, delivery redirects and alert mail (sec-hardening-3, D-0280)

### PostgreSQL monitor TLS

Since iter-0213 the PostgreSQL probe does what `sslmode` says. Before, every mode connected in plaintext.

| `sslmode` | Behaviour |
| --- | --- |
| `disable` | plaintext |
| `require` | TLS, server not verified; DOWN with `the server does not offer TLS, and sslmode is "require": …` against a server without TLS |
| `verify-ca` | TLS, chain verified against the system roots, name not checked |
| `verify-full` | TLS, chain and target name or IP verified; DOWN with `TLS certificate not accepted (sslmode "verify-full"): …` otherwise |
| `prefer`, absent (rows from the v0.1.0 betas) | TLS when the server offers it, plaintext otherwise — to the same host and port only; no protection against an active interceptor |
| anything else | DOWN with `bad config: unsupported sslmode`; set one of the four |

A private CA has no setting yet: use `require` against such a server.

**Query 1 — every postgres monitor and its `sslmode`**, to run before upgrading:

```sql
SELECT m.id, m.project_id, m.name, m.target, m.region, m.enabled,
       COALESCE(m.config->>'sslmode', '(absent)') AS sslmode,
       (mm.monitor_id IS NOT NULL) AS file_managed
  FROM monitors m
  LEFT JOIN managed_monitors mm ON mm.monitor_id = m.id
 WHERE m.type = 'postgres'
   AND m.retired_at IS NULL
 ORDER BY m.project_id, m.name;
```

How to act on the result:
- Check TLS from the monitor's `region`.
- Fix a `file_managed` monitor in its file; the API refuses to edit it.
- Disabled monitors are listed because they go DOWN when re-enabled.

**Do not set `PG*` variables for the cerbix process.**
- **What the probe ignores.** It takes nothing from `PGHOST`, `PGSSLROOTCERT`, `~/.pgpass` and the like.
- **The exception: `PGSERVICE`.** pgx reads the service file before anything else. A missing file or service
  then makes every postgres probe end with `bad config: the PG* environment of the prober breaks the
  PostgreSQL client`.
- **Why nothing is lost.** cerbix's own database connection takes its DSN from the configuration.

**Rolling upgrade.** A new executor refuses a body-bound job that omits a defaulted setting (`sslmode`,
`tls`, `query`, `path`); only a new core states those for the v0.1.0-beta rows that lack them.
- **Order.**
  1. Upgrade the core roles (`api`, `scheduler`, `all`).
  2. Wait `pause_seconds` from query 4.
  3. Upgrade `worker` and `agent`.
- **Query 4 — the pause.** A job lives in the AMQP queue or in `pull_jobs` for at most its monitor's
  interval:

  ```sql
  SELECT COALESCE(max(m.interval_seconds), 0) AS pause_seconds
    FROM monitors m
   WHERE m.enabled AND m.retired_at IS NULL
     AND (   (m.type = 'postgres' AND NOT (m.config ? 'sslmode' AND m.config ? 'query'))
          OR (m.type = 'mysql'    AND NOT (m.config ? 'tls' AND m.config ? 'query'))
          OR (m.type = 'redis'    AND NOT m.config ? 'tls')
          OR (m.type = 'rabbitmq' AND m.config->>'mode' = 'management'
                                  AND NOT (m.config ? 'tls' AND m.config ? 'path')));
  ```

- **Signal if the order is broken.** Those monitors show `probe_error` `unsupported_version`, and the
  executor logs it with the same reason: `credential_job_rejected` from a worker,
  `agent_credential_job_rejected` from a pull agent. Both stop on their own when the old jobs expire.
- **Readiness.** The refusal never marks the executor credential-unready. If a region does show
  `credential_ready=false` and the scheduler logs `credential_materialization_rejected` with
  `no_capable_executor`, something else is failing to open envelopes, such as a wrong dispatch key. Fix
  that, then restart the region's executors: readiness is set from the keyring at startup.

### Delivery redirects and failure text

**Redirects.** Alert delivery (webhook, Slack, Telegram channels and org webhooks) and the pull agent follow
no redirect.
- **What fails.** A URL that answers 3xx fails with `non-2xx status 30x`; it is retried and dead-lettered.
- **The fix.** Set the URL to its `Location`. An agent's `--server` must be the URL core answers on.
- **Retries.** While one channel of a monitor fails, the event is retried, up to 10 attempts, and since
  FR-045 (iter-0224) each retry goes only to the channels that have not accepted it; the others are not
  sent the alert again. The same holds for the webhooks and the status-page subscribers of one incident
  event (§ Outbox: one delivery per target). Fix the URL or disable the failing channel: the event is
  dead-lettered after its tenth attempt.

**Failure text.** Where to read it:
- a dead-letter's `last_error` in Admin → Outbox (`GET /api/v1/admin/outbox/dead`);
- the `outbox_delivery_retry` and `outbox_dead` log lines.

It never contains the URL. A failure before any response reads `channel <id>: post failed: <reason>` (or
`webhook <id>: …`):

| Reason | Meaning |
| --- | --- |
| `destination refused by the delivery egress policy` | the address is private or metadata and `notification_egress` refuses it |
| `certificate not accepted` | the receiver's certificate is not trusted or not valid for its name |
| `the server does not speak TLS` | an `https://` URL answered in plain HTTP |
| `TLS handshake failed` | a TLS alert, or bytes that are neither TLS nor HTTP |
| `timeout`, `DNS lookup failed`, `connection refused`, `connection failed` | as named |
| `invalid URL` (no `post failed:`) | the stored URL cannot be parsed |

**Query 3 — blank stored text that quoted a URL.** Run it once after the upgrade:

```sql
UPDATE outbox_events
   SET last_error = 'delivery failed (text removed on upgrade: it quoted the delivery URL)'
 WHERE status IN ('pending', 'pending_fenced', 'dead')
   AND last_error ~* '"\s*https?://';
```

Log lines written before the upgrade may hold channel URLs and Telegram bot tokens. Rotate those whose logs
left your control.

### Alert mail: subjects and addresses

**Subject.** Every mail has the same five headers. Its subject is the first non-blank line of the text, at
most 200 characters, RFC 2047-encoded; the full text, an SLA report's every line included, is in the body.

**Addresses.** Every address must be single, unnamed, printable ASCII and at most 254 octets
(`alerts@example.com`); an email channel's `to` must name at least one:
- **At write.** The subscribe form, the email channel (`from`, each `to` element) and Settings → Mail answer
  400 otherwise.
- **At send.** Such an address ends the send before any connection, naming the field and its position.
- **At startup.** `mail.smtp_host` with an empty or refused `mail.from` stops the process, even when
  Settings → Mail has superseded the YAML block. Correct or clear `mail.from` there.

**Query 2 — stored addresses the rule refuses.** It is an approximation; the application's check is
authoritative:

```sql
SELECT 'subscriber' AS kind, s.id::text, s.status_page_id::text AS owner, s.email AS address
  FROM subscribers s
 WHERE s.email !~ '^[A-Za-z0-9!#$%&''*+/=?^_`{|}~.-]+@([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])$'
    OR octet_length(s.email) > 254
UNION ALL
SELECT 'channel ' || a.field, c.id::text, c.project_id::text, a.address
  FROM notification_channels c
  CROSS JOIN LATERAL (
        SELECT 'from' AS field, btrim(c.config->>'from') AS address
        UNION ALL
        SELECT 'to', btrim(t) FROM regexp_split_to_table(c.config->>'to', ',') AS t
       ) a
 WHERE c.type = 'email' AND a.address <> ''
   AND (a.address !~ '^[A-Za-z0-9!#$%&''*+/=?^_`{|}~.-]+@([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])$'
        OR octet_length(a.address) > 254)
UNION ALL
SELECT 'instance mail from', 'instance_settings', '', btrim(i.mail->>'from')
  FROM instance_settings i
 WHERE COALESCE(btrim(i.mail->>'from'), '') <> ''
   AND (btrim(i.mail->>'from') !~ '^[A-Za-z0-9!#$%&''*+/=?^_`{|}~.-]+@([A-Za-z0-9.-]+|\[[0-9A-Fa-f:.]+\])$'
        OR octet_length(btrim(i.mail->>'from')) > 254);
```

Fix each row where it lives:
- **Subscriber:** delete it (`DELETE /api/v1/status-pages/{pageID}/subscribers/{subscriberID}`); its incident
  mail is skipped with a `subscriber_email_failed` log line until then, and the others still receive theirs.
- **Email channel:** edit the channel.
- **Instance sender:** Settings → Mail.

### Names and alert texts (FR-044 / NFR-037)

**The limits.** Counted in characters (Unicode code points), of the value as the door stores it:

| Field | Maximum |
| --- | --- |
| The name of a monitor, a service, a project, an organization, a notification channel, a component, an escalation policy, an on-call schedule; a status page's title | 120 |
| An incident's title | 200 |
| An incident update's body, the opening one included | 10000 |
| A user's display name | 120 |

**Refused or cut.**
- **Typed by a person or written in a file** (the API, the web app, a Monitoring-as-Code bundle): a longer
  value is refused with 400 `name must be at most 120 characters` (`title …`, `body …`; the number has no
  separator). A bundle is refused with `domain_invalid [<uid>]: name must be at most 120 characters` and
  keeps its last applied state. A bundle's service name is counted in characters now, not bytes.
- **Supplied by a machine** — the Alertmanager receiver's title and opening body, the titles and bodies of
  automatic incidents, a display name from an identity provider's token, the service a composite monitor is
  converted to — the value is cut instead: white space at its ends removed, then the first N − 1 characters
  and `…`. An alert, an incident or a sign-in is never refused for its length.

**Names that are already longer.** No row is rewritten by the upgrade. An entity whose stored name is over
the limit keeps it and can still be edited in every other field: a write that sends the name back as it
is, or with other white space at its ends, keeps the stored bytes. Changing the name itself must bring it
within the limit. The forms say so under the field (`This name is longer than 120 characters. Shorten it
to change it.`). A managed monitor in a bundle keeps its old long name for as long as the file does not
change it.

**What an alert shows.** Every name in a chat, mail or webhook text is one line (a line break or a tab
becomes a space, invisible format characters are dropped, an emoji sequence stays whole) and at most 120
characters (an incident's title 200), ending in `…` when cut; a name that is nothing but white space reads
`?`. The pages and the API still show the stored name in full. A webhook channel's `monitor` key carries
the stored name; its `text` key the cleaned one. The finished text is bounded per channel: Telegram 4,096
UTF-16 units, Slack and a webhook's `text` 4,000 characters, a mail subject 200 characters (the body is not
cut). A call cuts each name to 60 characters and each sentence to 250 and always fits the provider's 4,000
characters (§ Phone alerts); a reply naming a person cuts that name to 60.

**A failing channel.** Since FR-044 an over-long text is no longer a reason for a channel to fail. A
channel that fails for another reason still makes the outbox retry the event; since FR-045 (iter-0224)
the retry goes only to the channels that have not accepted it (§ Outbox: one delivery per target).

### Field bounds (FR-046 / NFR-039)

Since iter-0225 the typed fields FR-044 left have a maximum too, and no value of any length written
through these doors answers 500. The contract is [`func-field-bounds.md`](specs/func-field-bounds.md)
(D-0290).

**The limits.** In characters (Unicode code points) of the value as the door stores it, unless the row
says bytes:

| Field | Maximum |
| --- | --- |
| Organization, project and status page slug | 63 |
| Postmortem body (the text the incident page sends) | 100000 |
| Maintenance window reason | 500 |
| Component description / group | 500 / 120 |
| Service description (API and Monitoring-as-Code bundle) | 500 |
| API token name, agent token name | 120 |
| Branding: product name / footer text, announcement text | 60 / 500 |
| SSO button label | 60 |
| Branding support URL, Settings → Mail public base URL, Settings → Telephony public base URL, an organization webhook's URL | 2000 |
| Branding logo URL | 2000; a `data:` URI (any case) 100000 |
| A new agent token's region | 1 to 40 lower-case letters, digits or hyphens |
| An agent's id (`agent_id` of the heartbeat) | 300 |
| OIDC subject of a user signing in for the first time | 255 bytes |
| OIDC issuer (Settings → SSO) | 1024 bytes |
| Check message stored with a heartbeat | 2000 |

A longer value is refused with 400 `<field> must be at most <N> characters` (`… bytes` for the issuer),
the field being the request's JSON key (`slug`, `body`, `reason`, `logo_url`, `announcement.text`, …). A
URL over its length gets this sentence; one within it gets the format answer it got before. A new agent
token's region gets `region must be 1 to 40 lower-case letters, digits or hyphens` — a refusal that did not
exist before; the region of an existing token is not checked. A bundle whose service description is too
long is refused at apply with `domain_invalid [<slug>]: description must be at most 500 characters` and
keeps its last applied state. The product name and a bundle's service description are counted in
characters now, not bytes, so more is accepted than before.

**Old longer values.** No row is rewritten. A postmortem, a component's description or group longer than
the limit is kept when it is sent back as it is (or with other white space at its ends); only a change must
bring it within the limit. A settings form (branding, SSO, mail, telephony) may send back, byte for byte,
any value its `GET` returns, however long; that value then goes through the save path as before. SSO
settings that exist only in the YAML are returned empty by the `GET` until first saved, so their first save
is measured like new values. A bundle that repeats a stored long service description applies and changes
nothing. The public status page and the public branding read serve what is stored, whole.

**A check message** longer than 2,000 characters — a push's `msg`, an agent's or a worker's result — is
stored as its first 1,999 characters and `…`, and an automatic incident opened from it carries the cut
text. The result itself is recorded as before.

**The Alertmanager key.** An alert's key is its `fingerprint`, else its `alertname`. A key longer than 200
characters, or one that begins with `sha256:`, is stored, answered by the incident API, shown on the
incident page and sent in incident webhooks as `sha256:` followed by 64 lower-case hexadecimal digits — the
SHA-256 of the whole key, for example `sha256:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08`.
To find the incident of a long key, compute it: `printf '%s' "$KEY" | sha256sum`. An incident opened before
the upgrade under a long raw key is still found and resolved by the same alert; a new one is opened under
the hash only after it is resolved.

**A first sign-in with a long subject.** A user already stored signs in as before, whatever the length of
the subject. An identity provider whose `sub` claim is longer than 255 bytes for a user not yet stored is
refused: the browser sign-in answers `401 invalid id token` and logs `user_provision_refused
reason=subject_too_long`; a client-credentials bearer token answers 401, logs `oidc_bearer_refused` with
`reason=subject_too_long` and an empty `sub`, and counts in
`cerbix_oidc_bearer_refused_total{reason="subject_too_long"}`. Neither writes the subject. The remedy is on
the provider's side (a shorter subject claim for that client or user).

**The safety net: `api_value_too_long`.** Any other API write whose value overflows a database index entry
answers `400 {"error":"a value is too long"}` instead of 500, and logs at error level
`api_value_too_long op=<operation> constraint=<index>` (`constraint` is absent for an entry over 8,191
bytes, which PostgreSQL does not attribute). The value and the database's message are not logged. The line
means a field without a limit of its own took a value too long for its index: find the request by `op`,
tell the client to shorten it, and report the field — it needs a limit at its door. Every other `54000`
(a row or an array too large) stays a 500 `api_error`.

The net recognises the case by SQLSTATE `54000` and the routine that raised it, never by the message,
which follows the server's language. The routine names are PostgreSQL 16's: `_bt_check_third_page` (an
entry up to 8,191 bytes) and `index_form_tuple_context` (above). `TestFR046IndexEntryTooLargeIsA400`
asserts both on the suite's PostgreSQL; if a later version renames them, that test fails and the net
must be taught the new names before that version is supported — until then such a write answers 500 as
before.

### Notification channel settings (FR-047 / NFR-040)

Since iter-0226 every key of a text notification channel's `config` has a rule, and a key its type does
not have is refused. The contract is [`func-channel-config-bounds.md`](specs/func-channel-config-bounds.md)
(D-0291).

**The limits.** In characters (Unicode code points) of the value as sent — the API does not trim it:

| Type | Key | Rule |
| --- | --- | --- |
| webhook, Slack | `url` | at most 2000 |
| Telegram | `bot_token` / `chat_id` | at most 200 / 100 |
| email | `to` | at most 15000, and at most 50 addresses (non-empty elements between commas) |
| email | `from` | at most 320 |
| email | `smtp_host` | at most 253 |
| email | `smtp_port` | empty (587), or a whole number from 1 to 65535 written without a leading zero |
| email | `smtp_username` / `smtp_password` | at most 255 / 1024 |

`POST /api/v1/projects/{projectID}/notification-channels` and `PATCH /api/v1/notification-channels/{id}`
answer 400 with the first rule broken: `config holds a key that <a webhook|a slack|a telegram|an email>
channel does not have` (the key is not named), then the keys in the table's order — `config.<key> must be
at most <N> characters`, `config.to must name at most 50 addresses`, `config.smtp_port must be a number from
1 to 65535`. A `url`, `from` or `to` within its length gets the format answer it got before. No answer and
no log line carries a value of `config`. The `sms` and `voice` channels keep their own rule (no key at
all). The port has no leading zero because the mailer uses implicit TLS only for the string `465`: `0465`
would open port 465 without it.

**Stored channels.** No row is rewritten. A `PATCH` judges only the keys it names whose value differs from
the stored one: a key it does not name, or repeats byte for byte, keeps its stored value whatever it holds
— an over-long URL, a non-numeric port, an unknown key. A secret (`url`, `bot_token`, `smtp_password`) sent
blank still keeps the stored value, but it is measured: three spaces are fine, 2,001 are refused. A stored
channel whose URL is too long to be delivered keeps failing at send as before — every attempt dies the same
way; repair it by editing the channel in Settings → Notification channels and sending a working URL. The settings form
sends an untouched loaded value as it was loaded and shows a hint under it (`This SMTP port is not a number
from 1 to 65535. Correct it to change it.`, `This recipient list names more than 50 addresses. …`); once
the field is edited, it is judged.

**A sign-in whose identity does not fit its index.** The OIDC issuer typed in Settings is bounded at 1024
bytes (FR-046), but one from the YAML or from a settings row saved before FR-046 is not. With an issuer of
a few thousand bytes the pair (issuer, subject) of a user signing in for the first time — or of a legacy
user being claimed — no longer fits its database index. Such a sign-in is refused and nothing is written:
the browser answers `401 invalid id token` and logs `user_provision_refused reason=identity_too_long`; a
client-credentials bearer token answers 401, logs `oidc_bearer_refused` with `reason=identity_too_long` and
an empty `sub`, and counts in `cerbix_oidc_bearer_refused_total{reason="identity_too_long"}`. Neither writes
the subject. A user already stored keeps signing in.

Every time SSO is activated — at start and after each save of the SSO settings — with an effective issuer
over 1024 bytes, the server logs one warning `oidc_issuer_too_long issuer_bytes=<n> max_bytes=1024`. Nothing
refuses the start or the save. The remedy is a shorter issuer: fix it in Settings → Authentication (which overrides
the YAML once saved) or at the identity provider.

## Leadership: the lock connection and the epoch fence (FR-049 / NFR-042)

Since iter-0231 a slow database costs the scheduler's leader a slice, not its leadership. The contract is
[`func-leader-epoch-fence.md`](specs/func-leader-epoch-fence.md) (D-0296). Before it, the leader held its
advisory lock on the same connection that ran its budgeted work — the service slice, the repair claim, the
service alert and burn evaluations. When the slice's client deadline fired before the server answered, the
driver closed that connection and the lock went with it: about 10 s without a leader, the deposed node
dispatching for up to 5 s more, and every such refusal logged at ERROR.

The two **long-lived** leaders — the scheduler, and each Monitoring-as-Code file provider — now hold two
connections:

- **The lock connection** takes the advisory lock, writes the epoch once, answers the liveness check every
  5 s and runs the unlock. No budgeted statement runs on it. It never goes back to the pool: a release
  closes it.
- **The work connection** carries every fenced transaction. The scheduler keeps one between calls; a file
  provider takes one from the pool for each fenced call and gives it back. A work connection closed by a
  client deadline, or by anything else, costs a reconnect and never the leadership. When a leader releases
  its session — it steps down or shuts down — a work connection still inside a transaction has its socket
  closed and never goes back to the pool, also when its transaction answered just before; only the
  scheduler's idle work connection does. The pool opens a new one when it needs it.
- **The epoch is the fence.** Every acquisition increments the row of its lock key in `leader_epochs` and
  the session keeps the number. Every fenced transaction sets its server-side bounds (`statement_timeout`,
  `lock_timeout`, `idle_in_transaction_session_timeout`, as `SET LOCAL`) and then reads that row with
  `FOR SHARE`, asking for its own epoch. A successor's increment waits for that share lock, so once a
  successor holds its epoch no transaction of an earlier epoch commits; the predecessor's next transaction
  finds the epoch moved and the predecessor steps down in that tick.

The pass-scoped holders — gate-ledger maintenance and audit retention — are unchanged: one connection per
pass, no epoch, no row in `leader_epochs`. The leader's other writes (dispatch, the expectation ledger,
reminders, escalations, purges) still go through the pool and are not fenced by the epoch; a deposed
scheduler now learns of its loss at its next fenced call, about a second, or at its next check, 5 s.

### `leader_epochs`

One row per lock key that a long-lived leader has ever held (migration 00125):

| Column | Meaning |
| --- | --- |
| `lock_key` | The advisory lock key. The scheduler's is `7162256549404475393` (`0x6365726269780001`, slot 1 of the `"cerbix" + slot` namespace); a file provider's begins with `46` in hex and is derived from the provider's name. |
| `epoch` | The **last epoch issued** for the key. It grows by one at every acquisition, never at a release. |
| `acquired_at` | When that epoch was issued. |

**The row does not say who holds the lock.** A leader that stopped, crashed or stepped down leaves its row
as it was, and the epoch moves only when the next leader is elected. The holder is the backend that has the
advisory lock in `pg_locks`. PostgreSQL stores a lock taken with one `bigint` key as two 32-bit halves —
`classid` the high half and `objid` the low half, both as `oid` — with `objsubid = 1` (a lock taken with two
`int4` keys has `objsubid = 2`). Advisory locks belong to one database, so the queries read the current one:

```sql
-- every long-lived leader key, its last epoch, and the backend that holds it now (none: an empty pid)
SELECT e.lock_key, to_hex(e.lock_key) AS key_hex, e.epoch, e.acquired_at,
       l.pid, a.client_addr, a.application_name, a.backend_start, a.state, a.state_change
  FROM leader_epochs e
  LEFT JOIN pg_locks l
         ON l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
        AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
        AND l.classid  = ((e.lock_key >> 32) & 4294967295)::oid
        AND l.objid    = (e.lock_key & 4294967295)::oid
  LEFT JOIN pg_stat_activity a ON a.pid = l.pid
 ORDER BY e.lock_key;

-- the holder of any one advisory key, with or without a row (here the scheduler's)
SELECT l.pid, a.client_addr, a.application_name, a.backend_start, a.state, a.state_change
  FROM pg_locks l JOIN pg_stat_activity a ON a.pid = l.pid
 WHERE l.locktype = 'advisory' AND l.granted AND l.objsubid = 1
   AND l.database = (SELECT oid FROM pg_database WHERE datname = current_database())
   AND l.classid  = ((7162256549404475393::bigint >> 32) & 4294967295)::oid
   AND l.objid    = (7162256549404475393::bigint & 4294967295)::oid;
```

The `& 4294967295` keeps the halves right for a negative key too. The backend found is the leader's lock
connection: `client_addr` names the node, and its `state` is usually `idle`, between two checks.

**Never edit `leader_epochs` by hand.** Lowering an epoch, or deleting a row while a leader runs, can let a
deposed leader's transaction pass the fence; raising one deposes the current leader. Nothing needs it: a
release leaves the row alone, the next acquisition moves it, and a leader whose row no longer carries its
epoch steps down at its next check.

### The pool's required size, and `max_connections`

Each long-lived leader pins its lock connection for the whole leadership, and its fenced work takes a second
connection, so the pool's required size (`RequiredMaxConns`, checked at start) grew:

```
required = file_providers + 2 × min(file_providers, 4) + 5 + 2      never below 12
```

- `file_providers` — one lock connection each. Only the roles `api` and `all` run file providers; a process
  of the role `scheduler`, `worker` or `agent` counts 0.
- `2 × min(file_providers, 4)` — a reconcile's work connection and its pool queries, for every reconcile
  that can run at once (the process-wide reconcile concurrency is 4).
- `5` — the scheduler's lock connection, its work connection and three listeners.
- `2` — headroom for short queries.

| File providers | Before iter-0231 | From iter-0231 |
| --- | --- | --- |
| 0 | 12 (floor) | 12 (floor; the sum is 7) |
| 1 | 12 (floor) | 12 (floor; the sum is 10) |
| 3 | 13 | 16 |
| 15 | 25 | 30 |
| 64 | 74 | 79 |

The start-up line `db_pool_sized` logs the pool's `actual` size, the `required_min` and both inputs of the
formula, `file_providers` and `reconcile_concurrency`, so the minimum can be recomputed from the line. A
`pool_max_conns` in the DSN below the required number stops the start with `db_connect_failed`
(`store: pool_max_conns=<n> is too small for <k> file provider(s): need at least <m> connections …`): **an installation that set
`pool_max_conns` to the old requirement and runs file providers must raise it before the upgrade.** A
process without file providers keeps starting with `pool_max_conns=12`.

The server's `max_connections` must hold the sum of the pools of every process that has a DSN (each up to
the required size above, or the `pool_max_conns` you set if larger), plus `superuser_reserved_connections`,
a one-off `cerbix migrate`, and whatever else uses the server. Keep a little more: a work connection that a
client deadline closed leaves its backend on the server until the server notices, at the latest when the
statement it ran reaches its own bound, while the pool already opens a replacement.

### Logs and metrics

- `scheduler_leadership_lost` (WARN; keys `reason`, and `error` only for a check that answered an error) —
  the scheduler's leader steps down. `reason` says why:
  - `epoch` — a fenced call found the epoch moved: another node was elected, or `leader_epochs` was dropped;
  - `lock_connection_closed` — the lock connection reports itself closed;
  - `check_failed` — the 5 s check answered that the lock or the epoch is no longer this node's, or could
    not answer within its 2 s bound; for a check that answered an error, `error` carries it.
    A leader that is stopping (a shutdown, a deploy) does not log it: since iter-0232 a check its own stop
    interrupted is not a lost leadership (§ Small defects, fourth round).

  `scheduler_leader_lost_recontending` follows, as before. A slice or evaluation refused for a lost
  leadership logs nothing else: no `service_slice_*`, no `service_alert_eval_failed` or
  `service_burn_eval_failed`, no counter and no readiness error.
- **`scheduler_leadership_check_failed` is gone.** It was logged at ERROR when the check failed. A failed
  check is now `scheduler_leadership_lost` at WARN with `reason=check_failed`: **move any log alert on the
  old name to `scheduler_leadership_lost`.** A check that cannot answer on a slow database is the case
  FR-049 is about, not a program error. To page on a fleet without a leader, keep alerting on
  `cerbix_scheduler_leader` (exactly one `1` across the fleet), not on this line.
- `file_provider_leadership_lost` (WARN; keys `provider`, `reason`, and `error` only for a check that
  answered an error) — a file provider's leader steps down, for the same three reasons. A reconcile cut by it logs no apply or attempt failure, publishes no metrics and leaves the
  provider to the next leader.
- `service_slice_budget` (WARN; key `error`, the store's answer) — a service slice was refused for its time
  budget: the slice's statement or
  lock timeout, or its own client deadline, a work connection not acquired in time included, and a write that
  deadline cut at the socket (`write failed: … i/o timeout` once the deadline has passed; iter-0232). Counted as
  `cerbix_service_slices_total{outcome="budget"}`. The next slice resumes the work; a repair range is
  released at its cursor without a counted failure. `service_slice_failed` (ERROR) and `outcome="error"`
  stay for every other failure, a repair range the store failed included. A lost leadership counts no
  slice outcome.
- `leader_keepalive_unsupported` (WARN; keys `setting`, `error`) — the database server refused one of the
  lock connection's four TCP settings as unsupported on its platform (SQLSTATE 22023). Logged once per
  process and setting, whichever leader met it first. The leader still leads (below).
- `store_close_timeout` (WARN; keys `acquired`, `constructing`, `total`, the pool's connection counts) — at
  shutdown the pool did not finish closing within 10 s. Shutdown goes on, and the pool's close
  continues in the background. Seen at every shutdown, it points at a connection that a holder never
  released, or at a server that does not answer.

### A leader that vanished: keepalive on the lock connection

A leader cut off without a FIN (a host that lost power, a network partition) keeps its advisory lock until
the database server gives the peer up. The lock connection is therefore set, once at acquisition, to
`tcp_keepalives_idle` 5 s, `tcp_keepalives_interval` 2 s, `tcp_keepalives_count` 3 and `tcp_user_timeout`
10 s: on a Linux server reached directly, a vanished leader loses its lock within about 11 s, and the next
leader is elected at the next retry (10 s for the scheduler, 1 s for a file provider).

- **A server without `tcp_user_timeout`** (it exists on Linux only) logs `leader_keepalive_unsupported`
  for it once and relies on the other three. They give up an idle peer in about the same 11 s, and the
  lock connection is idle between its checks; what `tcp_user_timeout` adds is a bound while data the server
  sent is still unacknowledged, which without it falls back to the operating system's retransmission limit.
  A server that refuses all four still gets a leader, with four such lines.
- **On a Unix-socket connection** the settings have no effect; a process that dies there is seen by the
  server at once.
- **Behind a proxy or a session-mode pooler** the settings guard only the server's side of the proxy: the
  server sees the proxy, which stays up. A cerbix node that vanishes in front of the proxy is found by the
  proxy's own client-side timeouts and keepalives, and until then the proxy keeps the server session — and
  the advisory lock — open. Set those to a comparable bound. (A transaction-mode pooler cannot carry a
  session advisory lock at all.)

A successor's epoch increment waits at most 2 s for a predecessor's open fenced transaction (the lock
connection's session bound; PostgreSQL then answers 57014, not 55P03, because the statement and lock
bounds are equal); the election fails, releases the lock and is tried again at the retry cadence. How long
a successor waits in all is bounded on the server: a
predecessor frozen between two statements is ended at the idle bound (5 s for the scheduler's slices and
evaluations, 30 s for a file provider's apply); one frozen or cut off inside a statement, at that
statement's bound plus the idle bound — at most 35 s for the scheduler and 50 s for a file provider — plus
one retry.

### Upgrading and rolling back

**Mixed versions are not allowed** (D7 of the spec). An old and a new node contend for the same advisory
locks, so there is one leader at a time, but the fence is one-way: a new leader deposed by an old one is
not fenced, because the old node writes no epoch. This holds for the scheduler's key and for every file
provider's key, and file providers run in the role `api`.

- **Upgrade:** stop every instance of the roles `all`, `scheduler` and `api` before the first new node
  starts. Then migrate (migration 00125 creates `leader_epochs`) and start the new nodes. Workers and
  agents do not contend for a lock.
- **Rollback:**
  1. stop every new instance of the roles `all`, `scheduler` and `api`;
  2. replace the binary of every `worker` that has a database DSN (a core worker): every role with a DSN
     migrates at start, so a new binary left there would create the table again at its next restart.
     Workers without a DSN and agents are not concerned;
  3. migrate down to version 124: the Down of 00128 (iter-0232) changes nothing, the Down of 00127
     (iter-0232) drops the two columns of owed incident work, which an older binary never reads, the Down of
     00126 (iter-0232) changes nothing, and the Down of 00125 drops `leader_epochs`. 00128 is a Go migration
     built into the binary, which a goose tool cannot run, so its Down is done by removing its version row:
     `DELETE FROM goose_db_version WHERE version_id = 128;`. `cerbix migrate` only applies Ups, so run the
     other Downs with a goose tool of your own, as for every rollback in this runbook, from a checkout of the
     release being rolled back (its `internal/store/migrations` holds these three Downs):
     `goose -dir internal/store/migrations postgres "<dsn>" down-to 124`. Without the DELETE first, the goose
     tool stops at once with `migration file not found for current version (128)`, changing nothing;
  4. start the old nodes.
- **If the Down migration is run while a new node leads,** against the rule: its next fenced call finds the
  table gone, or its next check does within 5 s, and it steps down and releases the lock. Every later
  election by a new node fails at the epoch increment and releases the lock, so an old node can take it;
  the new node logs `leader_election_failed` (scheduler, ERROR) or `file_provider_leader_error` (file
  provider, ERROR) at every retry until it is stopped.

## Outbox: one delivery per target (FR-045 / NFR-038)

Since iter-0224 the outbox records each text target that accepted an event, and a retry or a replay of
the event goes only to the targets without a record. The contract is
[`func-outbox-per-target.md`](specs/func-outbox-per-target.md) (D-0289). A target is:

| Kind | Key | Delivered by |
| --- | --- | --- |
| `channel` | the notification channel's id (a mail channel is one target for its whole `to` list) | monitor transitions, burn alerts, service alerts, escalation steps, SLA reports, region worker alerts |
| `webhook` | the webhook's id, a project's or an organization-wide one | incident events |
| `subscriber` | the SHA-256, lower-case hex, of the address as listed — never the address | incident events |

The records live in `outbox_deliveries` (migration 00123) and go with their event: when a delivered event
is purged after seven days, never before for a dead one. Phone deliveries keep their own records in
`phone_deliveries`, as before, and are not in this table.

### What a retry sends

- **The event still succeeds or fails as a whole.** Its attempts, backoff, lease and dead-letter after ten
  attempts are unchanged; what changed is who each attempt sends to.
- **Every attempt lists the targets again.** A channel linked or enabled between two attempts receives
  the event at the next one; a channel deleted or disabled is not sent to. A channel edited after it
  accepted the event (a new URL, another `to` list) is not sent to again.
- **The records are read once per attempt,** immediately before the text fan-out and after every gate
  (silence, the notify policy, a deleted monitor, the staleness and ordering gates, delegation, dependency
  and maintenance suppression, an empty recipient snapshot). An event a gate ends reads nothing.
- **A service alert** counts a requested channel that has a record as resolved and delivered, even if it
  has been disabled or deleted since: it received the announcement. Coverage credit and the
  "undeliverable" decision are therefore those of one clean attempt.
- **Subscriber mail keeps its rule.** A failed subscriber mail does not fail the event and is not retried
  on its own account; it is tried once more only when the event is retried for a webhook. A subscriber
  who was mailed is not mailed again. Two spellings of one mailbox (`A@x.org`, `a@x.org`) stay two
  subscribers, as before.
- **When the records cannot be read,** nothing is sent to a text target at that attempt and the event is
  retried; the event's `last_error` reads `outbox: read delivery records: …`. A phone half beside it
  still runs. For an incident event, change correlation still runs.
- **When a record cannot be written** after its target accepted, the delivery is not failed and not
  slowed: a write has one second, and after the first write of an attempt that fails or times out no
  further write is tried at that attempt. Each target left without a record is logged and counted, and
  receives the event again only if the event is retried for another reason.

### The dead-letter list and a replay

`GET /api/v1/admin/outbox/dead` (Admin → Outbox) carries `delivered_targets` on every event: the number
of its records in `outbox_deliveries`, always present, `0` included. It does **not** count phone
deliveries, and it is `0` for an event that was only ever delivered by a process without this change.

A replay (`POST /api/v1/admin/outbox/dead/{eventID}/replay`, `…/dead/replay-all`) keeps the records, so
the replayed event goes **only to the targets without a record** — after you fix a channel, to that
channel and to nobody who already has it. A dead event from before the upgrade has no records and goes
to every target once more.

To see which targets an event reached, and whether a subscriber was mailed:

```sql
SELECT target_kind, target_key, delivered_at
  FROM outbox_deliveries
 WHERE outbox_event_id = '<event id>'
 ORDER BY delivered_at;

-- a subscriber's key is the SHA-256 of the address exactly as stored on the subscription
SELECT delivered_at FROM outbox_deliveries
 WHERE outbox_event_id = '<event id>' AND target_kind = 'subscriber'
   AND target_key = encode(sha256(convert_to('<address as stored>', 'UTF8')), 'hex');
```

### When a target can still receive an event twice

Delivery stays at-least-once per target. A target is sent an event twice only in these cases (spec D8):

1. the process stops, or the database refuses the record's write, between the target's acceptance and
   its record — and the event is retried for some reason (`outbox_delivery_unrecorded` names the
   target);
2. a worker that lost its lease is still sending while the new owner sends (the subscriber mail is not
   bounded by the lease at all, as before), or the new owner read the records before the old one wrote a
   record for a send it had completed;
3. the receiver accepted and the sender did not learn it: a response lost on the way, or an SMTP session
   that failed at `QUIT` after the server had answered the `DATA`;
4. across an upgrade or a rollback, when an attempt of the event ran on a process without this change
   (below).

Nothing here is exactly-once.

### Metrics and logs

- `cerbix_outbox_target_deliveries_total{kind,result}` — every text target of an event at an attempt,
  `kind` `channel`, `webhook` or `subscriber`, `result` `sent` (accepted, whether or not its record was
  written), `skipped` (it had a record) or `failed`. Every series is exported from the start, at 0.
- `cerbix_outbox_delivery_record_errors_total{op}` — `op="read"`: an event's records could not be read
  and nothing was sent to a text target at that attempt; `op="write"`: a target was sent to and has no
  record (the write failed, or was not tried after an earlier failure of the same attempt). Exported from
  the start, at 0.
- `outbox_delivery_skipped` (debug) — a target skipped because it has a record: `id`, `topic`, `kind`,
  `key`.
- `outbox_delivery_unrecorded` (warn) — a target accepted the event and has no record: `id`, `topic`,
  `kind`, `key`, `error`. It receives the event again if the event is retried.
- `outbox_delivery_records_unread` (warn) — the read before a fan-out failed: `id`, `topic`, `error`.
  The attempt then fails and `outbox_delivery_retry` follows.

These lines name a target by kind and key only; a subscriber's key is the hash, never the address.

Suggested alert: `increase(cerbix_outbox_delivery_record_errors_total[15m]) > 0` — the database is
refusing the records, and retries may again reach targets that already have the event.

### Upgrading and rolling back

- **Migration 00123** creates `outbox_deliveries`. Nothing else in the schema changes.
- **Stop the outbox owners, upgrade them together:** `all`, `api` and `scheduler`. A process without this
  change neither reads nor writes records. While both kinds deliver, an event the old process retries is
  sent to everyone again, as before; an event delivered in part by either kind and retried by the other
  is sent to everyone again. Nothing is lost in any of these. Since FR-048 the upgrade **from a release
  without FR-045** is a stop, not a rolling upgrade: an old and a new worker side by side can put an
  incident's events out of order (see "Upgrading from a release without FR-045" in the FR-048 section;
  for replays during a rolling upgrade from a release with FR-045, see "Replays during a rolling upgrade
  from a release with FR-045" there).
- **Events pending or dead at the upgrade have no records:** each is sent to every target once more at its
  next attempt or replay.
- **Rolling back:** bring the binaries of `all`, `api` and `scheduler` back **first**, and only then apply
  the Down migration (`DROP TABLE IF EXISTS outbox_deliveries`). With the table dropped under a running
  process of this release, every read of records fails and every text fan-out stops — no channel,
  webhook or subscriber is sent anything — until its events die.
  A rollback to a release without FR-045 also re-sends an incident's pending and dead events to every
  target, those that received its later events included: check the dead-letter list and the pending
  incident events first (FR-048 section, "Rolling back").

## Outbox: an incident's events in order for each target (FR-048 / NFR-041)

Since iter-0228 the outbox keeps an incident's events in order **for each target**, not for all of them
together. The contract is [`func-incident-order-per-target.md`](specs/func-incident-order-per-target.md)
(D-0293, which amends D-0177). The order exists so that no receiver is told an ending before its
beginning; before this change one webhook that did not answer also kept every other webhook and every
subscriber of the incident from the next event.

### The rule, and what a held event is

An incident event is sent to a target (an incident webhook, a status-page subscriber) only when every
**earlier unfinished** event of the same incident, pending or dead, has a record for that target in
`outbox_deliveries` — that is, the target accepted it. A delivered earlier event imposes nothing. A
target for which the rule does not hold is **held** at this attempt: it is not sent to, nothing is
recorded, and it is tried again at the event's next attempt. Everyone else receives the event at once.

An event with held targets and no error of its own is a **held event**:

- it stays pending, its attempts are **given back** (a held event has failed nowhere and spends no
  attempt) and its claim token is cleared;
- it is tried again after each attempt of the event that holds it, never sooner than five seconds, so it
  ends when that event does;
- if every event that held it has been delivered or deleted since, it stays pending, due at once, with an
  empty `last_error`;
- if no holding event is still pending and one is dead, it is parked **dead at once**.

An event that has an error of its own — a webhook that fails the later event itself, a subscriber list
that cannot be read behind an earlier unfinished event addressed to subscribers, the earlier events'
records that cannot be read — is a failure as before: the attempt is spent, with backoff, dead at ten.

A later event of an incident is not claimed while an earlier event of it is claimed and not settled or is
due; one in its backoff, one held and waiting, and a dead one do not stop the claim — the rule above
decides at delivery.

### The `last_error` of a held event

Exactly, with `<N>` the number of targets held at that attempt, `<id>` the earliest (by `seq`, then
`created_at`, then id) of the events that hold them and that are still not delivered, and `seq 0` when the
payload carries none:

| State of the event | `last_error` |
| --- | --- |
| held, waiting for the event that holds it | `held: targets waiting: <N>; earliest event holding them: <id> (seq <S>)` |
| parked dead because the event that holds it is dead | `held: targets waiting: <N>; dead event holding them: <id> (seq <S>) — replay it` |

The sentence names an event that is unfinished when the settling runs, never one that was delivered
since the attempt read it. A held event shows its attempts as they were before the claim.

### Reading the dead-letter list

`GET /api/v1/admin/outbox/dead` (Admin → Outbox) lists events **parked as dead**: either an event that
failed ten times, or an event parked while held. Read `last_error`:

- A text beginning `held: targets waiting:` and ending `— replay it` is not a delivery failure of this
  event. It was parked because the event named in it is dead, and some target that never accepted that
  event is still owed it. Find the named `<id>` in the same list: that is the event to fix.
- Any other text is that event's own failure, as before.

An incident's chain, in the order it must be delivered:

```sql
SELECT id, status, attempts, left(last_error, 120) AS last_error,
       COALESCE((payload ->> 'seq')::bigint, 0) AS seq, created_at
  FROM outbox_events
 WHERE topic = 'incident_event'
   AND payload -> 'incident' ->> 'id' = '<incident id>'
   AND status <> 'delivered'
 ORDER BY COALESCE((payload ->> 'seq')::bigint, 0), created_at, id;
```

### One replay releases the incident's chain

Replaying a dead `incident_event` (`POST /api/v1/admin/outbox/dead/{eventID}/replay`) sets pending
**every dead event of that incident**, not only the one named; "Replay all" does so too. You need no
id: any row of the incident releases the whole chain. The earliest is claimed first, and the rest follow
target by target, each going only to the targets without a record (FR-045). A dead event of another
topic, and a dead incident event whose payload names no incident, is replayed alone. Dead events of
other incidents are not touched. After a replay the admin page reads its list again, since other rows
may have left it; if that read fails, the page says "Could not load the dead-letter queue." and keeps the
rows it showed, and a replay that fails says so in the same place. A replay answered 404 — the event was
released meanwhile, by another replay of its incident — says "The event is no longer in the dead-letter
queue." and reads the list again.

The audit row (`outbox.replay`, the instance trail) records what the replay did: `event <id>` when it set
the named row alone pending, `event <id> (+N of its incident)` when it set `N` more of its incident
pending too. "Replay all" writes `outbox.replay_all` with the number of events. The row is one of the
replay's own statements: the replay and its row commit together or not at all, bounded like the replay —
a row that cannot be written within the bound ends the replay with the 503 above, nothing replayed. Every
audited action of the API writes its row so (iter-0232 round 7); `audit_record_failed` is no longer logged.

A replay and a held settling are serialised by one transaction-scoped advisory lock (slot 5 of the
`cerbix` namespace, `0x6365726269780005`: shared for the settling, exclusive for both replays), so a
replay never leaves a later event stranded dead behind an event that is pending again. You do not act on
it; it shows in `pg_locks` for the length of a statement. Those transactions run at READ COMMITTED
whatever the server's or the database's `default_transaction_isolation` says: the guarantee needs each
statement's snapshot to be taken after the lock is granted, which REPEATABLE READ would not do.

**A replay is bounded in time.** A replay or "Replay all" that cannot take that lock, or a row's lock,
within 5 seconds, or whose statement runs past 15 seconds, answers 503 `the replay timed out; nothing was
replayed`: no event changed, no audit row is written, and the log has `outbox_replay_timed_out`. The page
says "Could not replay the event." (or "the dead events"). Try again; if it keeps timing out, look in
`pg_stat_activity` for a session holding a lock on `outbox_events` or `idle in transaction`. A replay whose
request was cancelled changes nothing either.

### Why later events keep being parked after a broken webhook is deleted

Once an incident's earlier event is dead, every later event of the incident is parked dead as long as
**one target exists that never accepted it** — a webhook added since, a subscriber whose mail for it
failed (only an acceptance is recorded) — even after the webhook that killed the earlier event has been
deleted. The dead event is still owed a replay. **The replay ends it:** it delivers the chain in order
and leaves nothing dead. Replaying is the instance administrator's action, as for every dead event.
While an earlier event waits for its backoff, a target without a record of it waits for that backoff
too, up to an hour; only a target that already accepted the earlier event receives the later one at once.

### What to do, in order

1. Look at the dead-letter list (Admin → Outbox, or the query above). Read each `last_error`.
2. Find the event whose own failure started it: the earliest of the incident's rows that does not begin
   `held:`; a row ending `— replay it` names it as well.
3. Fix its cause: the webhook's URL or the receiver behind it, or delete or disable the webhook if it is
   not wanted any more (a deleted or disabled webhook is no longer a target, and an event held by it alone
   is delivered at its next attempt).
4. Replay any row of that incident. The whole chain is pending again, due at once.
5. Check that nothing of the incident is left: the query above returns no dead row, and
   `cerbix_outbox_dead_total` stops rising.

### Metrics and logs

- `cerbix_outbox_target_deliveries_total{kind,result="held"}` counts targets held at an attempt, by
  `kind` `webhook` or `subscriber` (the `channel` series stays 0: notification channels are never
  held). Every series is exported from the start, at 0. A target held at several attempts is counted at
  each.
- `cerbix_outbox_dead_total` counts every event parked as dead, an event parked while held included. Its
  help text no longer says the event exhausted its retries.
- `outbox_delivery_held` (debug) — one per held target: `id`, `topic`, `kind`, `key`; a subscriber's key
  is the hash, never the address.
- `outbox_event_held` (info) — once per attempt settled as held: `id`, `topic`, `held_targets`,
  `holding_event` (the id the settling named). None for an attempt that failed, none for one whose
  holding events were all delivered since.
- `outbox_dead` (error) — an event parked while held: `id`, `topic`, `attempts` (as stored), `error` (the
  `— replay it` sentence).
- `outbox_cas_lost` with `phase=held` — the claim token no longer matched at the settling; nothing was
  changed.
- `outbox_settle_held_failed` (error) — the settling could not be written; the row stays as the claim
  left it until its lease ends.
- A failed read of the earlier events is counted and logged as a failed read of the records:
  `cerbix_outbox_delivery_record_errors_total{op="read"}`, `outbox_delivery_records_unread`, and the
  event's `last_error` reads `outbox: read delivery records: …`; nothing is sent.
- A failed read of the subscriber list behind an earlier unfinished event addressed to subscribers fails
  the attempt, and `last_error` reads `subscribe: read the subscriber list: …`; without such an earlier
  event it is logged as `subscriber_email_failed`, as before.

The lines name a target by kind and key only. An earlier event parked dead by a failing attempt at the
moment a replay runs is a normal transition, not an error: the replay releases what was dead in its
snapshot, and the held event's next attempt settles by the current state.

### Upgrading from a release without FR-045: stop the outbox owners first

**This is a step.** A worker of a release **without FR-045** (v0.3.x) writes no records and re-sends a
retried event to every target. Whenever it retries an opening after a new worker has sent the resolution
to the targets that had accepted the opening, those targets receive the opening again after the
resolution — events out of order, for as long as the two kinds of worker run side by side, at every retry
the old one takes. So, when upgrading from a release without FR-045, follow the procedure of "Stop the
outbox owners before migrating across 00088" above:

1. Stop `all`, `api` and `scheduler`. `worker` (prober) and `agent` keep running.
2. Wait for those processes to exit.
3. `cerbix migrate` with the new binary, start the new `scheduler`, then `api` (or `all`).

Skipping the stop loses no event and corrupts nothing; what it can do is reorder an incident's events for
a target, at each retry the old worker takes. A worker of `main` before this change (with FR-045) claims
by the old, stricter rule and leaves its claim token on a row it failed, which then blocks the incident's
later events until its next claim: a delay, as before this change, and no disorder.

### Replays during a rolling upgrade from a release with FR-045

An `api` (or `all`) process of the release before this one replays the named row **alone**, without the
incident's chain and without the replay lock. Replaying a dead opening there leaves the incident's later
dead events dead; once the opening is delivered, their `— replay it` sentence names an event that is no
longer dead. Until every `api` and `all` process runs this release, replay from an instance that already
runs it, or use "Replay all", which releases every dead event in either release. A later event left dead
behind an event that has been delivered since is released by replaying it: nothing is lost, and it goes
only to the targets without a record.

The release that carries FR-048 also carries migration 00125 (FR-049), and an upgrade across it is a
stop of every `all`, `scheduler` and `api` process, not a rolling upgrade ("Upgrading and rolling back"
under "Leadership: the lock connection and the epoch fence"). After that stop no old `api` runs beside a
new one, so this section applies only where the stop was skipped.

### Rolling back

A rollback to a release without FR-045, **even with every process stopped first**: an incident event
still pending or dead is re-sent by the old worker to every target, those that already received the
incident's later events included. **Before such a rollback look at the dead-letter list and at the
pending incident events:**

```sql
SELECT payload -> 'incident' ->> 'id' AS incident, id, status, attempts,
       COALESCE((payload ->> 'seq')::bigint, 0) AS seq, left(last_error, 100) AS last_error
  FROM outbox_events
 WHERE topic = 'incident_event' AND status IN ('pending', 'pending_fenced', 'dead')
 ORDER BY incident, seq, created_at, id;
```

An empty answer means nothing of an incident will be sent again. Otherwise let the pending events be
delivered, and replay or delete the dead ones deliberately, before rolling back.

## Monitor recovery threshold (FR-043 / NFR-036)

Since iter-0214 a monitor declares `recovery_threshold`: how many checks in a row must succeed while it
is `down` before it is `up` again. The contract is [`func-recovery-threshold.md`](specs/func-recovery-threshold.md)
(D-0281).
- **Values.** An integer 1..10. 1 means the first success recovers, which is the behaviour before this
  field existed. Migration 00117 gives every existing monitor 1, so nothing changes until you raise it.
- **Push and composite** take exactly 1. A larger value is a 400 in the API and a `domain_invalid` bundle
  error for `push` in Monitoring-as-Code. Nothing is clamped: `0` and `11` are refused, not corrected.
- **Only the way back from `down`.** A `pending` monitor (new, or re-enabled) is `up` on its first success
  whatever the value.
- **Where to set it.** The monitor form (Schedule card, under Confirmations), `recovery_threshold` on API
  create and update (omitted on update keeps the stored value), and `recovery_threshold` in a bundle
  (omitted is 1). A bundle that omits the key or declares `1` keeps its `spec_hash`, so the upgrade plans
  no change for an unchanged file. Test-connection refuses the key as an unknown field.

### During a recovery run

- **Status.** The monitor stays `down`. The monitor list and the monitor page show a neutral
  `recovering N/M` chip beside the Down pill; the page also shows `Confirming N/M…` for the way down.
  Both labels are as fresh as the last load of the page: the run advances without a status change, and
  nothing is pushed live until one.
- **Alerts.** No transition event, no recovery notification, and the auto-incident stays open.
- **A failed check ends the run.** The monitor needs M successes again. A broken run sends nothing and
  resolves nothing.
- **Reminders pause (D1).** No "still down" reminder is enqueued while the run is in progress. When it
  breaks, reminders continue on the schedule they already had: the success that started the run did not
  clear `last_notified_at`.
- **The monitor's escalation ladder pauses (D2, D9).** No step and no `repeat_last` repetition fires for
  the monitor's incident during the run. Nothing is re-dated: each step stays due at `started_at +
  after_seconds`, and the repeat counts from `last_escalated_at`. So:
  - a step that fell due during a run that then broke fires on the first pass after the break;
  - if several fell due during a long run, **all of them fire in that one pass**;
  - `repeat_last` resumes after a break the same way;
  - a run that completes never fires the paused steps: the monitor is `up`, and the ladder pages only a
    `down` monitor.

  A **service** incident's ladder is not paused by a member's run.
- **What does not touch the run.** A probe error, a duplicate or out-of-order result, and a result
  refused as stale or from the future.
- **What ends it without a check.** Re-enable, retire and reactivate reset the run in the same statement.
  Disabling does not; the run is reset when the monitor is enabled again.
- **Changing the threshold never changes the status (D10).** The next success is compared against the
  new value. After lowering 4 to 2 with three successes in, the chip reads `recovering 3/2` until the next
  check, which confirms the recovery.
- **A person resolved the incident mid-run (D11).** Nothing new: if the run breaks, no new incident
  opens; if it completes, the recovery is notified and the person's resolution stands.

To see the runs in progress:

```sql
SELECT id, name, status, consecutive_successes, recovery_threshold, recovery_started_at
  FROM monitors
 WHERE consecutive_successes > 0
 ORDER BY recovery_started_at;
```

`recovery_started_at` is the database clock of the run's first success, read after the monitor's row
lock is held. It is never earlier than the commit of the `down` verdict before the run. With one ingest
consumer it is also never earlier than that verdict's auto-incident `started_at`. Across several `api`
replicas consuming a backlog it can precede `started_at` by the gap between the verdict's commit and the
incident's open (milliseconds, or the open's retry backoff).

### What a confirmed recovery says

A run of more than one success adds one sentence, after one space, to today's text:

```
Recovered: 3/3 consecutive checks passed; first OK at 2026-11-16T14:04:05Z
```

- **Where.** The auto-incident's resolving update (`Monitor recovered — automatically resolved. Recovered: …`)
  and the notification (`🟢 <Name> recovered — it is back UP. Recovered: …`) carry the same string.
  Through the resolving update it also reaches project webhooks, status-page subscriber mail and the
  public timeline. Not the RSS/Atom/JSON feeds: a feed item carries the incident's title, status and
  impact, never an update's text.
- **What stays.** The email Subject, and the webhook channel's JSON keys (`"event": "monitor.transition"`,
  `"up": true`): the sentence is in `text` only.
- **N and M** differ only when the threshold was lowered during the run (`4/2`). The time is UTC, whole
  seconds.
- **No sentence** at threshold 1, for a run of one, and for an event queued before the upgrade: those texts
  are byte for byte what they were.

### The cost: recovery is announced later

- **Checks are not accelerated on the way up (D4).** The run is checked at the monitor's ordinary
  interval, so "recovered" arrives about `interval_seconds × (recovery_threshold − 1)` after the first good
  answer: two minutes at 60 s and 3, ten minutes at 300 s and 3.
- **The form warns** ("Slow recovery.") when that product reaches 600 s.
- **Incident duration grows (D5).** An auto-incident is resolved at the instant the recovery is
  confirmed, so its displayed duration (`resolved_at − started_at`) grows by
  `(recovery_threshold − 1) × interval_seconds`. The first success is in the sentence above, not in
  `resolved_at`. No SLA, SLI or budget number reads `resolved_at`.

### Four consequences that are deliberate

1. **A service can be green while its member monitor is still red.** A service measures from heartbeats,
   which already hold the successes, and closes its own alert after its own `confirm_evaluations`. The
   monitor alerts, and holds `down` for its run. `ServiceHealthNow` lists the member as failing while the
   service SLI is healthy.
2. **A parent can recover before its child.** With a parent at 1 and a child at 3, the parent's `down`
   ends first, and with it the dependency suppression of the child's alerts. The form says so next to the
   field when the monitor has a parent and a threshold above 1.
3. **With the confirm phase on, a monitor held `down` gets no accelerated checks** — and the difference
   outlives the run. The case is "recovered and failed again": `failure_threshold = 2`, a confirm interval
   set, the monitor `down`, then one success and one failure.
   - **At threshold 1** the success made it `up`, the failure put it into the confirm phase, and its next
     check is accelerated.
   - **At threshold 3** the success started a run, the failure broke it, the monitor never left `down`,
     and nothing is accelerated.

   From the same results on, the two monitors' checks — and their SLA — can differ (NFR-036 (c)).
   Accelerating the way up would remove the difference; D4 excludes it.
4. **NFR-036 is about a monitor's own checks.** A composite parent computes its check from its children's
   statuses, and a child in a run is not up for `all`, `any` or `quorum`. So the parent's heartbeats depend
   on the child's threshold. When that composite is a member of a service, the child's threshold reaches
   the service's measurement through the parent's heartbeats.

### What the threshold does not change (NFR-036)

For a monitor whose configuration does not change:
- **(a)** it alters, drops and re-dates no check result: every result reaches `heartbeats` as at any other
  threshold;
- **(b)** with the confirm phase off (`confirm_interval_seconds = 0` or `failure_threshold = 1`), the checks
  scheduled and the heartbeats written are the same at every threshold, and so are monitor and project
  SLA, burn rate, service SLI and budget, coverage, gate decisions and status-page availability bars.

Editing the threshold is a monitor update like any other: the revision fence (D-0142) refuses results
issued before it as stale.

### Upgrading and rolling back

- **Upgrade.** Migrations 00117 (three columns, three CHECKs) and 00118 (a trigger) are additive and need
  no maintenance step. Thresholds can be raised at any point of a rolling upgrade.
- **Older binaries — a role not yet upgraded, or every role after a rollback.** An older binary knows
  nothing about the run: under it the threshold does not apply, a monitor goes up on its first success, and
  no check result is lost. Migration 00118's trigger clears the run whenever a writer moves a monitor out of
  `down`, so the run-state CHECK (`monitors_recovery_run_state`) accepts the older binary's write. Back on
  this release the threshold applies again. Nothing needs to be set back before a rollback.
- **One residue.** A failure written by an older binary keeps the monitor `down` and leaves a run in progress as it was, so back on this release the next success continues that run rather than starting a new one. At worst one recovery is confirmed a few checks early.

## Incident impact (FR-042 / NFR-035)

Since iter-0215 an automatic incident's impact is derived. The contract is
[`func-incident-impact.md`](specs/func-incident-impact.md) (D-0282).
- **Service incidents.** A service declares `impact_by_state` in its alerting policy (Service → Alerting,
  `PATCH …/services/{serviceID}/alerting`, or `alerting.impact_by_state` in a bundle). Default:
  `degraded → minor`, `down → major`, `unknown → none`. Its auto-incident opens at the mapped impact for
  the confirmed state, and rises — never falls — while open, against the mapping frozen at open. Editing
  the mapping changes only the incidents opened after the edit.
- **Monitor incidents** open at the project's `default_incident_impact` (default `major`; Settings →
  Project → Incidents, or `PATCH /api/v1/projects/{projectID}` with `project:manage`). It is not
  declarable in Monitoring-as-Code.
- **Manual and alert-receiver incidents** keep the impact they were created with.
- **Nobody edits an automatic incident's impact**, global admins included. A wrong manual impact is
  corrected by resolving the incident and opening another.

### Upgrading

- **Migration 00119** adds three nullable or defaulted columns with CHECKs and needs no maintenance step.
  Every project starts at `major`, so monitor incidents open as before.
- **Two behaviour changes for services (D6).** A service that pages on `degraded` opens its new
  incidents as `minor`, not `major`; a service with `page_on_unknown` opens an `unknown` incident as
  `none` ("Impact not specified"), not `major`. To list the services concerned before upgrading:

  ```sql
  SELECT p.slug AS project, s.slug AS service, s.page_on, s.page_on_unknown
    FROM services s JOIN projects p ON p.id = s.project_id
   WHERE s.owns_paging AND ('degraded' = ANY (s.page_on) OR s.page_on_unknown)
   ORDER BY 1, 2;
  ```

  To keep `major`, set the mapping on those services after the upgrade.
- **Incidents already open keep their impact and never rise (D12).** They have no basis
  (`impact_basis IS NULL`); applying the live mapping to them would be a mid-incident edit. An outage
  that spans the upgrade stays at what it opened with; the next incident is classified. Their page reads
  "basis not recorded (opened before impact classification)".

### Mixed versions and rollback

- **Subscriber mail (D16).** A process that predates this release and delivers the outbox — roles
  `all`, `api` and `scheduler`; `worker` and `agent` do not — ignores `impact_raised` and emails
  subscribers on **every** rise, with today's subject `[<status>] <title>`, not only on a rise to
  `critical`. That happens while old and new processes overlap, and after a rollback for rise events
  still queued. The mail is true (the same note is on the public timeline) and nothing is lost; there is
  no gate. Upgrade the outbox-delivering roles together to keep the window short.
- **Monitoring-as-Code (rollback).** An older binary's bundle decoder refuses a bundle that declares
  `alerting.impact_by_state`. **Remove that key from every bundle before rolling back.** On this release
  an absent key means the default mapping, so the provider resets those services to the defaults when it
  applies the edited bundle; an older binary ignores the column anyway.
- **What an older binary does on this schema.** It writes none of the new columns and is refused
  nothing: its incidents get no basis and never rise when this release is back, its projects keep their
  stored default. The down migration is not needed for a rollback; running it drops every mapping,
  project default and basis.

### Reading a basis

The incident page shows one line under the impact; `GET /api/v1/incidents/{incidentID}` returns the
same as `impact_basis` (always present, `null` when not recorded) and `impact_basis_unavailable: true`
when the read failed. No other endpoint, feed or webhook carries it.

| `impact_basis.source` | Line on the incident page |
| --- | --- |
| `service_mapping` | `<impact> — declared by service <name> for state <state>`, then the mapping frozen at open |
| `project_default` | `<impact> — project default for monitor incidents` |
| `manual` | `<impact> — set by the author when the incident was created` |
| the alert receiver's source | `<impact> — from the alert's severity label` |
| (null) | `<impact> — basis not recorded (opened before impact classification)` |
| (read failed) | `<impact> — basis unavailable` |

For `service_mapping`, `state` is the state that set the **current** impact: the opening state, or the
state of the last rise. `service` is the name and slug at open, kept after the service is deleted.

```sql
SELECT id, status, impact,
       impact_basis->>'source'          AS source,
       impact_basis->>'state'           AS state,
       impact_basis->'mapping'          AS frozen_mapping,
       impact_basis->'service'->>'name' AS service
  FROM incidents
 WHERE id = '<incident id>';
```

Each rise is a public timeline note with the incident's status unchanged, one of:

```
⬆ Impact raised: <from> → <to> — the service is degraded.
⬆ Impact raised: <from> → <to> — the service is down.
⬆ Impact raised: <from> → <to> — the service's state is unknown.
```

The opening note names the state too: `Opened automatically: service DEGRADED confirmed over <n>
evaluation(s).`

### The leader's `incidents_raised`

The scheduler leader logs `service_alerts_evaluated` when anything happened or anything is behind; a
rise alone is now enough. Its `incidents_raised` field counts the open service incidents whose impact
the pass raised. There is no metric for rises: each is also an `incident_updates` row and an outbox
event. A rise that loses a race with an operator's write on the same incident fails that slice's pass
(`service_alert_eval_failed`, SQLSTATE 40001) and lands on the next evaluation tick; one such line
during an acknowledge is expected, repeated ones for the same services are not.

## Phone alerts (FR-041a, FR-041b, FR-041c / NFR-034)

Since iter-0216 an alert can ring a phone. The contract is
[`func-phone-alerts.md`](specs/func-phone-alerts.md) (D-0283, D-0284, D-0285). Part (a) is built: the `sms` and
`voice` channel types, verified numbers, one instance-wide provider, the delivery record, the incident
short reference `/i/<ref>` and the storm guard. Part (b) — replies and keypresses that acknowledge or
snooze, the provider's status callbacks and the voice retry — is built in iter-0218. Part (c) —
monthly quotas, the fallback channel, quiet hours and a project's own provider account — is built in
iter-0219.

Phone channels receive only the alerts that ask a person to act (spec D18): a monitor down or
recovered, a service alert or recovery, an escalation step, a burn alert. Manual and Alertmanager
incidents do not phone (D30).

### Upgrading and rolling back

- **Migration 00120** adds the telephony columns of `instance_settings`, the tables `user_phones`,
  `phone_verifications` and `phone_deliveries`, the phone columns of `notification_channels`, and
  `incidents.ref`. It backfills a ref for every existing incident. The ref has a database DEFAULT, so
  an older binary's inserts keep working from the moment the migration runs. Nothing changes until a
  global admin turns telephony on.
- **Order (D27).** Turn telephony on only after **every role that delivers the outbox** — `all`, `api`
  and `scheduler` — runs this release. A process that predates it does not know the `sms` and `voice`
  types: it fails every event that names a phone channel, re-delivers the event's other channels on
  every retry, and finally dead-letters it. The harm is duplicate messages, not lost ones.
- **Before rolling back**, disable every phone channel; turning telephony off is not enough, because
  an older binary still meets an enabled channel of an unknown type. The down migration is not needed for a rollback; running it
  drops every number, channel column and delivery row.
- **Migration 00121** (part b) adds the ACK code, callback and retry columns of `phone_deliveries`
  (and the reason `incident_settled`), the snooze columns and `monitor_seq` of `incidents`, and the
  tables `phone_actions` and `telephony_routes`; an instance whose telephony was already saved gets its
  route key here. With the snooze columns at their defaults the escalation ladders run as before. An
  older binary on this schema ignores the snooze columns and fires snoozed steps early, so finish the
  upgrade of every `all`, `api` and `scheduler` process before people start replying. Its down
  migration **refuses** while a `phone_actions` row, a snooze, an accumulated pause or an
  `incident_settled` delivery row exists, and its error says what to delete; deleting
  them drops what people did from their phones and lets a snoozed ladder fire the steps it was holding.
- **Migration 00122** (part c) adds a phone channel's `fallback_channel_id`, the fallback columns of
  `phone_deliveries` (`fallback_status`, `fallback_channel_id`, `fallback_claimed_at`), the account a
  row went through (`provider_scope`, `instance` for every older row) and what it holds in the quota
  counters (`quota_reserved`), the reasons `quota_exceeded` and `quiet_hours_deferred`, and the tables
  `project_telephony` and `phone_quota_usage`. With no fallback, no project block, no limit and no
  quiet hours, phone channels deliver as before; usage is counted from the first delivery whether or
  not a limit is set. **A binary without part (c) on this schema** ignores fallbacks, project blocks,
  quota limits and quiet hours: a phone alert it sends is not handed to a fallback, not counted, and
  rings through quiet hours; a project with its own account silently alerts through — and is billed
  to — the instance's provider; and its first save of the telephony settings erases the four quota
  limits. So **set limits, project blocks, fallbacks and quiet hours only after every `all`, `api` and
  `scheduler` process runs this release.** As for 00120 and 00121, the down migration is not needed
  for a rollback; it refuses while anything of part (c) exists — see "Rolling back 00122" below.
- **A database that applied an earlier 00121** (development and test databases that ran the branch
  `phone-alerts-b` before `71cf1b2`, 2026-11-19; never a release) must be recreated. 00121 was changed
  in place on the branch twice (`870bf2a` added `phone_deliveries.sms_subject_name`, `71cf1b2`
  `incidents.monitor_seq`), and goose never re-runs a version it has applied, so such a database lacks
  columns the code reads. To tell: `goose_db_version` holds version 121 but
  `SELECT 1 FROM information_schema.columns WHERE table_name = 'incidents' AND column_name = 'monitor_seq'`
  returns nothing. To recreate the dev database (everything in it is lost; the bootstrap admin comes
  back on start): stop the cerbix containers (`docker stop cerbix-cerbix-1`; on the distributed stack
  also `cerbix-api-1` and `cerbix-scheduler-1`), run
  `docker exec cerbix-postgres-1 psql -U cerbix -d postgres -c 'DROP DATABASE cerbix WITH (FORCE)' -c 'CREATE DATABASE cerbix'`,
  then `make dev-up` — the start applies every migration. A test database (`cerbix_test`) is dropped
  and recreated the same way; a throwaway test container is simply removed.

### Turning phone alerts on

1. **The at-rest key is required (D29).** Telephony, its credentials and every number are stored
   encrypted; with no `security.encryption_key` the Telephony page says so and every save is refused
   (409 `encryption_key_missing`). There is **no YAML key** for telephony (D36): the settings live in
   the database only, are absent until a global admin saves them, and absent means off.
2. **Settings → Administration → Telephony** (global admin; `GET`/`PUT /api/v1/settings/telephony`):
   - **Provider.** **Twilio** (Account SID, auth token, `from` as an E.164 number or a Messaging
     Service SID) sends SMS and places calls — except that a Messaging Service SID (`MG…`) sends SMS
     only. **Generic HTTP gateway** sends SMS only: URL, method, content type, headers, a body
     template with `{{to}}`, `{{from}}` and `{{text}}` placeholders substituted as values, `from`,
     and optionally `response_code_field`, the top-level JSON key that holds the gateway's error code
     (without it a refusal is its HTTP status alone). A gateway that reports a failure inside a 2xx is
     not supported. Provider calls go through the notification egress guard.
   - **Messages.** `public_base_url` for the link in an SMS (empty: the mail settings' public URL —
     for links only; replies need it set here, see "Replies and keypresses");
     the voice language (default `en-US`; each person may choose their own); SMS encoding
     (`transliterate` or `unicode`) and the longest SMS (1–4 segments, default 2).
   - **Storm limits** (default 5 per number per incident per hour, 20 per number per hour).
   - Secrets are write-only: a blank field keeps the stored value; "Remove stored headers"
     (`headers_clear`) removes the gateway's headers. A stored secret that cannot be read (wrong key)
     reads "stored · cannot be read"; type it again.
3. **A save that would leave paging services without a route** — turning telephony off, switching to
   Generic HTTP or to a Messaging Service `from` while `voice` channels are a service's only route —
   answers 409 with the list (at most 50, then a total). The page shows it and asks to confirm
   ("Turn off anyway", "Switch anyway"); the API takes `confirm_unroutable: true`.
4. **Send a test SMS** to your own verified number (Settings → Telephony, or
   `POST /api/v1/settings/telephony/test-sms`). It is not an alert: no delivery row, no storm count. A
   refusal is a 200 with `outcome: rejected` and the provider's status and code; `unreachable` carries
   `transport_class`, one of the delivery classifier's closed set (for example `timeout`, `connection refused`,
   `DNS lookup failed`, `destination refused by the delivery egress policy`). Add your number
   under Account → Phone first.

### Numbers and verification codes

- **A person's number** is set under **Settings → Account → Phone** (`PUT /api/v1/me/phone`) and
  confirmed with a six-digit code. **A fixed number** belongs to a `number` channel; only a project
  admin creates one, it is created disabled, and it is enabled after its code is confirmed (D28).
- **By SMS or by a call** (revision 9). Every send of a code takes `via: sms` (default) or
  `via: voice`; the page offers "Call me with the code" while `GET /api/v1/me` says
  `telephony_can_call` (telephony on and the provider can place calls). A call speaks "This is your
  cerbix verification code." and the six digits, twice; the sentence is English whatever the voice
  language. There is no fallback between the ways: a refused call (400
  `voice_unsupported_by_provider`) issues no code and spends nothing.
- **Limits.** A code lives 10 minutes and allows 5 attempts. The person who **asks** for codes gets
  3 an hour across their own number and every channel they verify (`send_limited`, 429); a number
  gets 10 a day across everyone. A new code ends the previous one. A verified channel is sent no code.
  A number is unique across people; an unverified number with no running code yields to the next
  person who claims it.
- **Masked everywhere.** No page, API answer, log line or delivery row shows a number in full; the
  mask is `+<cc>•••••<last4>`. A person who needs to change it types it again.

### Reading a delivery

The incident page's **Phone** panel (`GET /api/v1/incidents/{incidentID}/phone-activity`, oldest
first) and a channel's **Deliveries** (`GET /api/v1/notification-channels/{channelID}/phone-deliveries`,
the last 50, newest first) list every phone delivery; both need `project:read`, and nothing reaches the
status page. Rows are kept 90 days.

| Reason | What happened | What to do |
| --- | --- | --- |
| `sending` | reserved, the provider has not answered yet | wait; a row still `sending` after 60 s is closed as `outcome_unknown` |
| `sent` | the provider accepted it | nothing — acceptance, not proof of delivery |
| `provider_unreachable` | no usable answer (408, 429, 5xx, a network error, the budget ran out); the outbox retries the event | check the provider's status and the egress guard; `cerbix_phone_deliveries_total` |
| `provider_rejected` | the provider answered no; final | read the provider code (Twilio's error code, or the gateway's `response_code_field`) |
| `outcome_unknown` | a `sending` row found stale; not called again, so as not to ring twice | check the provider's own log for that minute |
| `not_deliverable` | the recipient had no verified number, or could no longer open the project, when it was sent (the cause is in `notes`) | the person confirms a number, or the channel names someone else |
| `voice_unsupported_by_provider` | a `voice` channel while the provider cannot place calls | use Twilio with a number as `from`, or an `sms` channel |
| `telephony_disabled` | telephony was off | turn it on, or remove the channel |
| `storm_limited` | the storm guard refused it; `notes` names the limit (`storm_per_incident` or `storm_per_number`) | a flapping monitor; fix it, or raise the limit |
| `incident_settled` | (part b) a voice retry whose incident was acknowledged or resolved before it was due; no call | nothing — the retry was no longer needed |
| `quota_exceeded` | (part c) a monthly quota could not take it; `notes` says whose: `quota_project` or `quota_instance` | "Monthly quotas" below: raise the limit, or wait for the month's end |
| `quiet_hours_deferred` | (part c) the recipient's quiet hours, and none of D17's rules let it through | nothing — it went to the channel's fallback, if it has one |

A row shows the HTTP status, the provider code and the number of attempts — never provider text, and
never whether the outbox will try again. The link notes say why an SMS carried no link:
`no_incident_ref` (sent before the incident opened), `no_public_url`, `link_omitted` (too long for the
segment budget).

From part (b) a row also shows the provider's **final report** as a second chip once it arrives
(`callback_status`: Delivered, Answered m:ss, No answer, Busy, Failed or Undelivered with the code,
Canceled — a later report never changes `reason`); a voice retry as its own row under its call ("retry
of the HH:MM:SS call"), and "calling again at HH:MM:SS" while one is due; and, on the incident's panel,
the reply code's state ("reply code · open" or "· closed" — never the code itself), or "no reply code: a
fixed number names nobody" on a fixed number's SMS. The acknowledgements and snoozes made from phones
are rows of the same panel, and a running snooze shows in the incident header and as a strip at the
top of the panel. Snooze has no button in the web app: a snooze taken by mistake is replaced by a
shorter one from the phone, or ended by acknowledging.

From part (c) a row whose reason is handed to the fallback (the seven of "The fallback channel" below)
shows a second chip, **"Fallback · delivered · <channel>"** (or `failed`, `unavailable`, `none`), from
`fallback_status` and `fallback_channel_name`; a row that was phoned has none. A call or an SMS that
rang through the recipient's quiet hours carries `quiet_hours_broken:critical`, `…:escalation_step` or
`…:unknown_critical` in `notes`.

### A phone channel that is "Not a route"

A phone channel counts as a route — for service coverage, escalation steps and the "pages for" checks —
only when it can deliver now (D31 rule 1). The channel list says why it is not: its recipient's account
was deleted, its number is not confirmed, it is disabled, phone alerts are off, the provider cannot
place calls, its recipient can no longer open the project, or its recipient has no verified number
(`deliverable.reason`). A channel that is the only route of a paging service shows "Only route for"
with the services (`only_route_for`).

From part (c), a phone channel that fails **only** because phone alerts are off for its project or the
provider in use cannot place calls stays a route while its fallback channel is **live** — it exists, is
enabled and is not a phone channel: the list shows "Route via fallback" (`deliverable.via:
"fallback"`, `fallback_live: true`), and its alerts go to the fallback. **The instance's switch is the
master switch:** with telephony off in Settings → Administration → Telephony no project's telephony is
in effect, its own block included.

### Replies and keypresses (FR-041b)

With inbound active, a person's alert SMS ends with `ACK <code>` (and names `SNOOZE` when the subject
has an escalation ladder), and an alert call offers key 1 (acknowledge) and, with a ladder, key 2
(snooze 30 minutes). A fixed number names nobody, so its messages carry no code and its calls no keys.

**Setting up the inbound addresses** (Settings → Administration → Telephony, "Replies and keypresses";
`GET /api/v1/settings/telephony` → `inbound`):

1. **Set this page's own Public base URL** — the address the provider can reach. Inbound needs it
   here: the mail settings' public URL is a fallback for the **link** in an SMS only, because the
   provider signs the exact URL it calls. Without it the state is `no_public_url` ("Off · no public
   URL") and no message offers `ACK`. It must be `https`; plain `http` is accepted only for a loopback
   host (`localhost`, `127.x`, `[::1]`), which suits a development stack and nothing else.
2. **Paste only the SMS address** (`…/api/v1/telephony/<route key>/sms`) into the Twilio console as
   the number's incoming-message webhook (HTTP POST). The keypress (`…/voice/gather`) and status
   (`…/status`) addresses are sent by cerbix with every call and message; they are shown for firewall
   and proxy rules and need no entry anywhere.
3. **Let the proxy pass the three paths through unchanged.** cerbix rebuilds the signed URL from the
   Public base URL plus the request's path and query, never from `Host` or `X-Forwarded-*`; a proxy
   that rewrites the path breaks every signature.

| `inbound.state` | Meaning | URLs |
| --- | --- | --- |
| `active` | Twilio, telephony on, own Public base URL set | all three |
| `no_public_url` | no Public base URL on this page (the mail one does not count) | `null` |
| `unsupported_by_provider` | the generic HTTP gateway has no inbound | `null` |
| `telephony_disabled` | telephony is off; the URLs are shown so the console can be set up first, and every request to them is refused | all three |

Every request that is not a form body of at most 64 KiB, names an unknown key, reaches a disabled
configuration or carries a bad signature gets the same `403` with an empty `<Response/>` and changes
nothing. Replies are ASCII and name no time of day. A number that is nobody's current verified number
gets no reply at all. A refused reply writes nothing and is shown to no operator; the metric below is
its only trace.

**Regenerating the route key.** "Regenerate URLs" (or `POST /api/v1/settings/telephony/regenerate-routes`,
global admin; 409 `telephony_not_configured` before the first save) replaces the key and writes the
audit row `telephony.routes.regenerate` (target `telephony routes · instance`, never the key). **The old
key answers 403 at once.** Until the new SMS address is pasted into the console, every reply is
refused; calls and messages sent before the regeneration carry the old key in their keypress and
status addresses, so a keypress on such a call and its status callback are refused too (no
acknowledgement, no retry from that callback). Regenerate only when the key leaked, and paste the new
SMS address right away. Rotating the auth token keeps the key.

**Limits are per process** (D-0284). Each `api` (or `all`) process keeps, in memory: 30 failed
verifications a minute per client address (behind a proxy, as the sign-in limiter resolves it; 429 over
it); 600 verified requests a minute per route key for status callbacks and 600 for replies and
keypresses together (429 over it); one help reply per number per 10 minutes; and after ten wrong codes
from a number within 10 minutes, its `ACK` and `SNOOZE` are ignored for 10 minutes. With N replicas
behind the provider each limit is N times as large, and a restart resets them.

**A code that stays open for a while.** Codes close with their incident, with the outage they belong
to (by the monitor's sequence), with the acknowledgement made through them, and after 24 hours; the
lookups refuse a 24-hour-old code at once and a leader pass closes the column every 5 minutes. Two
cases are accepted as they are (D-0284):
- a DOWN of the incident's own outage that meets the incident's resolve stays unattached with an open
  code until the leader's next code pass, at most 5 minutes; a reply in that window acts on the
  monitor's open auto-incident then, or is told there is nothing to acknowledge;
- a reply with a new outage's code after the earlier incident was acknowledged elsewhere is answered
  "already acknowledged" and writes nothing; that code stays open until the leader's catch-up, or for
  its 24 hours when maintenance suppressed the opening of the new outage's incident (the mechanism
  is read from the code, not tested: the reconciler opens an incident only when not suppressed,
  `internal/ingest/reconciler.go` ~:67, and `internal/store/monitors.go` ~:1593 comments the
  enqueue during maintenance; the spec's wording is the statement).

**The voice retry.** A call the provider reports `no-answer`, `busy` or `failed` is placed once more
120 s later when it belongs to an incident, as its own row. A later `completed` or `canceled` cancels
it; at call time an acknowledged or resolved incident closes it as `incident_settled`, and a channel no
longer a route, telephony off or the storm guard close it with their reasons. A retry not placed 10
minutes after it fell due is **abandoned**: no row, no call, one WARN line
`phone retry abandoned: not placed within 10 minutes of its retry time` naming the delivery, and the
metric below. One accepted remainder: a late report of an earlier attempt of a re-sent call can leave
it reading "Answered 0:00" (D-0284).

### Monthly quotas (FR-041c)

**Where they are set.** Settings → Administration → Telephony (global admin; `PUT
/api/v1/settings/telephony`), four optional limits per calendar month in **UTC**:
- `quota_sms_segments`, `quota_call_minutes` — the instance's own;
- `project_quota_sms_segments`, `project_quota_call_minutes` — **one pair that every project on the
  instance's provider gets**, not a pair per project.

A project on its own provider account sets its own pair in its block (Settings → Project → Telephony,
`PUT /api/v1/projects/{projectID}/telephony`), and its deliveries count in its own quota only. Each
limit is a whole number from 1 to 1,000,000,000; empty (`null`) is no limit; `0` and larger numbers
are refused with 400; a save that leaves a limit out keeps it. A limit may be set below what the month
has used: delivery stops at once and the usage reads above 100 %. Changing a limit judges this month
anew: the refusal mark and a warning the usage no longer reaches under the new limit are cleared, so a
raised limit warns again when it is reached.

**What counts.** Usage is counted with or without a limit. Through the instance's provider an alert
counts in the project's quota **and** the instance's, and must fit both. An SMS counts its segments,
reserved before the provider is called; a refused or unreachable message gives them back. A call counts
one minute when placed, and its status callback adjusts it to the minutes spoken — unconditionally,
since they were spoken, so `used` can pass the limit. Without inbound (no Public base URL), a call
counts one minute. Verification codes of people and the instance's test SMS count in the instance's
quota; a fixed number's code in the project's (and, through the instance's provider, the instance's
too); a project's test SMS in the project's. A reply to an inbound SMS counts on the scope of the route key it came
in on.

**What a refusal looks like.**
- An alert: a delivery row `quota_exceeded` with `quota_project` or `quota_instance` in `notes` ("Quota
  spent" on the incident's Phone panel), handed to the channel's fallback. Delivery can stop below
  100 %: a two-segment SMS with one segment left is refused.
- A verification code or a test SMS: 409 `quota_exceeded` with a sentence that says which limit and
  when it resets ("Not sent: …" in the SPA).
- A reply to an `ACK` or `SNOOZE`: not sent. **The acknowledgement or snooze is still made**; only the
  confirming SMS is missing.

**Warnings by mail.** At **80 %**, and at **100 % or the first refusal**, whichever comes first, once
per month per scope and kind: to the members with the project-admin role on that project for a
project's quota, to the global admins for the instance's; whatever their quiet hours. The scheduler
leader checks every minute, in a loop of its own beside its tick (first at once when it becomes the
leader), so a slow or hanging mail server delays only the next quota check, never dispatch or the
other steps of the leader. It needs mail (Settings → Mail): without it nothing is claimed, and the
warning goes once mail works. A warning is claimed before it is mailed; the claim is bounded by the
check's 30 s budget, and each recipient's mail by its own 15 s, so a slow server no longer cuts the
later recipients off. A mail the server answered 250 to is sent, whatever happens to the session
after it. A failed send (`phone_quota_warning_not_sent`, WARN, with the error) is not retried — unless
the server certainly did not take it (the session broke before the whole message was written, or the
server refused it) and the leader then stops before the server took the warning for anyone, which gives
it back; that month's usage reads and the "Quota spent" rows remain. A send whose answer never came
after the whole message was written may have been delivered: it is logged the same way and never sent
again. A leader that stops (a shutdown, a deploy, a step-down) loses no warning: one the server had
taken for nobody is given back and the next leader sends it (`phone_quota_warning_released`, INFO), and
one it had taken for some recipient is finished by the stopping leader: the remaining recipients are
mailed at once, one session each, inside one window of 15 s that opens when the stop is seen, so a stop
waits at most those 15 s for the warning in hand, however many recipients remain. A remaining recipient
whose mail fails in that window is `phone_quota_warning_not_sent` and is not retried. Only a crash between
the claim and the mail still loses it.

**Reading usage.** Settings → Administration → Telephony shows this month's bars (amber from 80 %, red
at or over the limit), the reset, the warnings sent, and the projects on their own account with their
usage — those are not in the instance's count. API: `GET /api/v1/settings/telephony/usage` (global
admin) and `GET /api/v1/projects/{projectID}/telephony/usage` (`project:read`). A deleted project's
counters are purged by the leader within the hour.

### The fallback channel (FR-041c)

A phone channel may name a **fallback**: an enabled Slack, email, Telegram or webhook channel of the
same project (channel form, or `fallback_channel_id`), set by whoever may edit the phone channel. It
receives every alert of that phone channel that was **not phoned** — `telephony_disabled`,
`voice_unsupported_by_provider`, `storm_limited`, `quota_exceeded`, `quiet_hours_deferred` — or **not
confirmed**: `provider_rejected`, `outcome_unknown`. Not `provider_unreachable` (the outbox retries
the phone) nor `not_deliverable` (the channel was never a route).

- **One message per event and fallback channel**: five phone channels sharing a team channel make one
  post. It is the reason lines — at most ten, then "📵 … and N more phone channels were not phoned." —
  then the channel's ordinary text of the alert. A name longer than 60 characters is cut with "…". The
  quiet-hours line ("📵 Not phoned: quiet hours. Sent here as a fallback.") comes first and names
  nobody. A webhook keeps its JSON keys (the lines are inside `text`); an email keeps its subject.
- **Outcome**: `fallback_status` `delivered` (counts the alert as delivered), `failed` (the event fails
  and the outbox retries only the fallback), `unavailable` (the fallback is deleted, disabled or a phone
  channel), `none` (no fallback named).
- **From the scheduler.** A second call closed by an obstacle, or refused by the provider, is handed
  over as its own message, rendered from the original alert (or the incident's link when that alert is
  gone); its outcome is final. **The sweep**: every 30 s the leader hands over, once and finally, every
  row no outbox attempt will come back to — its event delivered, dead-lettered or purged, or a row the
  stale pass closed — after it has been unchanged for 2 minutes and while it is younger than **6
  hours**; about 50 rows a pass (a pass that reaches 50 also takes the rest of its last event's rows,
  so that one event's message is not split). A row older than that keeps its reason on the Phone panel and gets
  no fallback. Log lines: `phone_fallbacks_swept` (count), `sweep_phone_fallbacks_failed`, and the WARN
  "phone fallback not delivered" with the channel and the rows.
- **Deleting a channel that is a fallback** is refused: 409 `fallback_in_use` with the phone channels
  it backs; choose another fallback on each, or clear it, first. Deleting the project is not refused.
  **Disabling** it is allowed: the phone channels show it is no longer live, and with telephony off
  they stop being routes.
- **A long alert fits its channel** (FR-044, D-0287). The lines are bounded, every name in the alert's
  own text is cleaned to one line and cut to 120 characters, and the whole message is bounded once more
  by its channel's limit (4,096 UTF-16 units in Telegram, 4,000 characters in Slack and a webhook's
  `text`); the cut takes the end of the alert's text, never a reason line. An old monitor or service
  name longer than 120 characters no longer makes a Telegram fallback fail (§ Names and alert texts).

### Quiet hours (FR-041c)

A person sets them under Settings → Account → Phone (`PATCH /api/v1/me/phone/preferences`
`quiet_hours: { tz, start, end }`; `null` removes them): an IANA zone the database knows, two `HH:MM`
times, possibly across midnight; `start = end` is refused. They exist only while the person has a
stored number, survive a change of number and go with its removal. Whether they are in force now
(`active`) is computed by the server. They are returned to that person only and not audited.

During them **that person's own phone** (`user`-mode channels; a fixed number has none) rings only for:
an alert of an **open incident whose impact is `critical`** (for a monitor, the project's impact of
monitor incidents when `auto_incident` is on); an **escalation step**; a service alert for **`unknown`**
when the mapping frozen on the service's **open** incident (`impact_basis`) grades `down` as
`critical` — an incident without `impact_basis` (opened before FR-042) never breaks quiet hours this
way. Recoveries and burn alerts never ring. Everything else is
`quiet_hours_deferred`: no SMS, no call, no storm slot, no quota, no code, and the alert goes to the
fallback. Nothing is replayed in the morning. A call or SMS that rang through says by which rule
(`quiet_hours_broken:<rule>`). A zone the database cannot load counts as not in force: the phone rings.
An operator learns of someone's quiet hours only through a "Quiet hours" row on an incident.

### A project's own telephony account (FR-041c)

A project admin may give a project its own provider account: Settings → Project → Telephony, "Use
this project's own provider account", then "Save project phone settings" (API: `GET /api/v1/projects/{projectID}/telephony` needs
`project:write` and returns the block itself, `own`, only to `project:manage`; `PUT` and `DELETE` need
`project:manage`). On that tab a viewer
sees only "Usage this month", an editor also what is in effect (whether the project can text, call and
receive replies), a project admin the block as well. The block has the instance's fields except the
Public base URL: provider and its credentials, voice language, SMS encoding and length, its own storm
limits and its own quota pair. "Enable phone alerts for this project" is unticked until the admin ticks
it; credentials are never shown back ("✓ stored").
- **The instance stays the master switch.** With the instance's telephony off, no project rings, its own
  block included; a person's number is still verified through the instance's provider, so an instance
  whose projects all bring their own accounts still needs one of its own.
- **Secrets.** Encrypted with the at-rest key, bound to the project (refused with 409
  `encryption_key_missing` without it), write-only (a blank field keeps the stored value), covered by
  `cerbix reencrypt`.
- **Test SMS.** "Send test SMS to <your masked number>" on the tab
  (`POST /api/v1/projects/{projectID}/telephony/test-sms`), to the calling admin's own verified number,
  counted in the project's quota ("Not sent: …" when it is spent); a project on the instance's provider
  has none.
- **Inbound.** The block has its own route key and its own three addresses, under "Replies and
  keypresses" on the tab with Copy; paste its SMS address into that account's console. "Regenerate URLs"
  (`POST /api/v1/projects/{projectID}/telephony/regenerate-routes`) replaces it (audit
  `project.telephony.routes.regenerate`); the old key answers 403 at once. A status callback on another
  account's route is answered and writes nothing. Changing the account inside the block keeps the key
  and its open codes.
- **Removal.** "Remove this project's provider", confirmed on the tab
  (`DELETE /api/v1/projects/{projectID}/telephony`; audit `project.telephony.delete`)
  returns the project to the instance's provider, deletes its route key and closes the reply codes
  issued through it; switching the block to the generic gateway does the same. A save or a removal that
  leaves the project's paging services without a route answers 409 `services_without_route` with the
  list; the tab shows it and asks again ("Switch anyway", "Turn off anyway", "Remove anyway"); the API
  takes `confirm_unroutable` (body on `PUT`, `?confirm_unroutable=true` on `DELETE`).
- **Storm limits.** The count is per number across all projects; the limit applied is the reserving
  project's. **A storm limit the block leaves empty is the instance's, read at each delivery**: the
  tab shows such a field empty with "the instance's limit", the API reads and takes it as `0` (omitted
  is the same; a negative bound is a 400), and changing the instance's storm limits in Settings →
  Administration → Telephony changes every such project at its next delivery, without its block
  being saved. With the instance's empty too, §6.2's 5 and 20 apply.
- **Saving it** (or the instance's settings) waits briefly for phone deliveries in flight, which hold
  the limits they judged by until they commit.

### Rolling back 00122

As for 00120 and 00121, **the down migration is not needed for a rollback**: an older binary runs on
this schema (see "Migration 00122" above for what it ignores and what it erases). cerbix has no command
that runs a down migration — `cerbix migrate` and every role's start only apply migrations up. Run the
Down only when the schema itself must go back.

The Down of `00122_phone_alerts_c.sql` refuses while anything of part (c) exists, and checks all of it
before dropping anything; each refusal names what to delete. Everything below is lost. In this order:

1. **Optional, while the instance still runs**, through the API or the SPA: remove each project's own
   block (Settings → Project → Telephony, "Remove this project's provider", or
   `DELETE /api/v1/projects/{projectID}/telephony`, with `?confirm_unroutable=true` where the removal
   would leave services without a route) — unlike the SQL of step 3, this also closes the reply codes
   issued through it; clear each phone channel's fallback; empty the four quota limits in Settings →
   Administration → Telephony.
2. **Stop every `all`, `api` and `scheduler` process.** Usage is counted on every send, and a running
   process can write new delivery rows, blocks, fallbacks or quiet hours, so anything deleted below
   while one runs can come back before the Down.
3. On the database:
   1. `DELETE FROM phone_deliveries WHERE reason IN ('quota_exceeded', 'quiet_hours_deferred');`
   2. `DELETE FROM phone_deliveries WHERE provider_scope = 'project';` — rows sent through a project's
      own account (step 1 does not remove them); after a rollback they would read as the instance's.
   3. `UPDATE phone_deliveries SET fallback_channel_id = NULL, fallback_status = NULL, fallback_claimed_at = NULL WHERE fallback_status IS NOT NULL OR fallback_channel_id IS NOT NULL OR fallback_claimed_at IS NOT NULL;`
   4. `UPDATE notification_channels SET fallback_channel_id = NULL WHERE fallback_channel_id IS NOT NULL;`
   5. `DELETE FROM project_telephony;` — every block step 1 did not remove.
   6. `DELETE FROM phone_quota_usage;` — every counter that counted, warned or refused.
   7. `UPDATE user_phones SET quiet_hours = NULL WHERE quiet_hours IS NOT NULL;` — everyone's quiet
      hours.
   8. `UPDATE instance_settings SET telephony = telephony - 'quota_sms_segments' - 'quota_call_minutes' - 'project_quota_sms_segments' - 'project_quota_call_minutes';`
      — the four quota limits, unless step 1 emptied them. An older binary does not read them, and its
      first save of the telephony settings would erase them.
4. **Run the Down** of version 122, one step down from it, with a goose tool of your own (for example
   `goose -dir internal/store/migrations postgres "<dsn>" down`); it runs in one transaction. Once every
   refusal passes, **the Down deletes every project route key** (`telephony_routes` rows of scope
   `project`) itself, so a key removed with its block cannot answer again after the Up is re-run; the
   instance's key stays.
5. **Start the older binary.** A later upgrade re-applies 00122 with every project without a block.

### Key rotation

`cerbix reencrypt` covers the telephony secrets, every project's own telephony block and every stored number, and recomputes the numbers'
keyed hashes; see "Rotate the at-rest master" above. **Exit `3`** means the run completed but skipped a
phone number it could not settle while its row was in use (`user_phone_rehash_skipped`): keep the
previous key in `security.previous_keys` and run the command again. Automation that treats every
non-zero exit as a failure, or `3` as success, must learn the difference. Until the run completes,
lookups match a number under every configured key.

### Metrics and logs

- `cerbix_phone_deliveries_total{kind,provider,reason}` — finished phone deliveries; the leader's stale
  sweep counts the rows it closes as `outcome_unknown`.
- `cerbix_phone_quota_events_total{scope,kind,event}` — the storm guard's `exceeded` (`scope="storm"`,
  from part a); from part (c) also `scope="instance"` or `"project"` with `event="exceeded"` (a
  refusal by a monthly quota: an alert, a code, a test SMS or a reply) and `event="warn_80"` (an 80 %
  warning, counted when the leader claims it, before and whatever the mail's outcome).
- `cerbix_phone_instance_quota_used{kind}` (part c) — the instance's counters this UTC month
  (`sms_segments`, `call_minutes`), exported by the scheduler leader every minute and cleared when it
  steps down. Per-project usage is an API read, never a metric. Alert on it against your own limit if
  you want a warning sooner than 80 %.
- `cerbix_phone_inbound_total{kind,result}` (part b) — every inbound request, by route (`kind`: `sms`,
  `gather`, `status`) and what it came to (`result`). Read it by result:
  - `forbidden` — failed verification (unknown key, disabled configuration, bad signature, malformed
    body). A steady stream after a key regeneration means the console still holds the old SMS address;
    one that never stops, someone probing.
  - `rate_limited` — over a per-process budget (above).
  - `acknowledged`, `snoozed`, `snooze_shortened` — people acting; `recorded` — a status callback stored.
  - `already_acknowledged`, `already_resolved`, `no_incident`, `no_open_code`, `several_open`,
    `snooze_limit`, `snooze_no_ladder`, `minutes_invalid`, `permission_gone`, `help`,
    `help_suppressed` — replies that acted on nothing, each answered.
  - `wrong_code`, `guess_limit_reached`, `guessing_locked` — wrong codes from a verified number; a
    rise of `guess_limit_reached` is someone guessing.
  - `stranger` — a number that is nobody's current verified number (no reply sent);
    `number_not_current`, `goodbye` — a keypress from a number no longer the person's.
- `cerbix_phone_voice_retries_total{result}` (part b) — `abandoned`: a retry not placed 10 minutes after
  it fell due (a number that could not be read, or no leader). Any value above zero deserves a look at
  the leader's log; placed retries are counted in `cerbix_phone_deliveries_total` like any call.
- Part (b) log lines: `incident_acknowledged` (ids and `via` only), `phone_ack_codes_closed`,
  `phone_retry_rows_written`, `retry_phone_calls_failed`, `close_phone_ack_codes_failed`,
  `telephony_inbound_failed`. No line carries a code, a number, the auth token or the route key; the
  access log redacts the key from every telephony path.
- Part (c) log lines: `phone_quota_warning_sent` (scope, project, kind, threshold_percent, recipients),
  `phone_quota_warning_not_sent`, `phone_quota_gauge_failed`, `phone_quota_warnings_failed`,
  `phone_quota_counters_purged`, `purge_phone_quota_failed`, `phone_quota_release_failed`,
  `phone_quota_warning_released` (INFO: a stop gave a held warning's claim back; the next leader sends it),
  `phone_reply_quota_failed`, `phone_fallbacks_swept`, `sweep_phone_fallbacks_failed`, "phone fallback
  not delivered".
- Leader log lines: `stale_phone_deliveries_closed`, `phone_verifications_purged`,
  `phone_deliveries_purged`. A failed code send logs `phone_code_send_failed` with the way and the
  outcome, never the number.

Suggested alert: `sum by (provider, reason) (increase(cerbix_phone_deliveries_total{reason!="sent"}[15m])) > 0`
for `provider_unreachable`, `provider_rejected` and `outcome_unknown` — a phone that should ring and
does not.

### A retried event and its text channels

When the phone provider is unreachable, the event is retried. A phone channel the provider accepted is
not sent again for that event (D19); a phone channel left `provider_unreachable` is called again on the
retry. Until FR-045 the text channels received the event again on every such retry — the known
limitation of FR-041a. Since FR-045 (iter-0224) a text channel that accepted the event has a record and
is skipped at the retry (§ Outbox: one delivery per target). A text channel that is also a phone
channel's fallback receives the ordinary message once and the fallback message once: the two are
recorded apart, and neither stops the other.

### The dev stack: the `phone` profile and the reset seed

- **The provider stub.** `make dev-up` (and `make dev-up-distributed`) starts `phonestub`
  (`node:22-alpine` running `docker/phone-stub/server.mjs`, compose profile `phone`, port 8026). It
  answers like an SMS gateway, records every message — header **names** only, never their values — and
  sends nothing to a phone. Point Generic HTTP at `http://phonestub:8026/sms`; read what it received at
  `GET http://localhost:8026/_stub/messages`, clear it with `DELETE`, queue one programmed answer with
  `POST /_stub/next {status, body}`. `make dev-down` stops it with the rest.
- **The stub also stands for Twilio** (part b). The dev compose sets
  `CERBIX_TELEPHONY_TWILIO_API_BASE: "http://phonestub:8026"` on `cerbix`, `api` and `scheduler`, so
  their Twilio provider posts to the stub, which records the SMS and calls (the spoken text, the Gather
  action, the status callback). The process logs one WARN `telephony_twilio_api_base_overridden` with
  the URL; a malformed value stops it with exit 1. **This variable is for the dev and test stack only
  and is never set in production**: it sends the account's credentials to whatever it names. To drive
  inbound: `POST /_stub/twilio/config {"auth_token": <the token saved in Settings → Telephony>}`, set
  the Public base URL to `http://localhost:8080` (the stub forwards a loopback origin to the cerbix
  service; on the distributed stack use `http://localhost:8082` and
  `POST /_stub/twilio/config {"forward_to": "http://api:8080"}`), then `POST /_stub/twilio/sms`,
  `/_stub/twilio/press` or `/_stub/twilio/status`; the stub signs each request as the provider would.
  `e2e/tests/phone-alerts-b.spec.ts` does this with a token and an Account SID made up at run time; it
  shares the stub with `phone-alerts.spec.ts`, so the two must not run in parallel. `make dev-test`
  refuses to run when the running `cerbix` container lacks the variable; `./e2e/run.sh` run directly
  does not check. A stack started
  outside `make dev-up` without the variable would send that run's first request to the real Twilio
  API, where the made-up account is refused and nothing is sent. The run leaves its token stored in
  the settings (no field clears a stored secret) with the Account SID restored, so it is inert.
- **The reset seed.** `e2e/seed/e2e-phone-reset.sql` runs from `dev-ready-single`, so on **every**
  `make dev-up` and before every `make dev-test` (targeted runs included): it removes the phone number
  and code rows (by subject and by requester) of the bootstrap admin **and of the Keycloak fixture user
  `testuser@example.com`** (part c), and the code rows of deleted channels, on the dev database only. A
  number either of them was given by hand is deleted each time. Without it a second run within the
  hour meets 429 `send_limited`, because the hourly code limit counts the requester: per suite the
  admin asks for three codes (part (a) two, part (b) one) and the fixture user one (part c). A direct
  `./e2e/run.sh tests/phone-alerts.spec.ts` skips it.
- **The second person (part c).** `e2e/tests/phone-alerts-c.spec.ts` uses the fixture user as the
  person on call: `e2e/tests/auth.setup.ts` stores the session of the Keycloak sign-in it already makes
  — it writes .auth/oidc-user.json, a gitignored file made at run time; no login is added, and nothing
  calls `/auth/logout` — and the spec verifies that
  user's number and sets its quiet hours through that session. The spec points the instance's
  telephony at the stub as a generic gateway (`/sms`), gives one project its own gateway at another
  stub path and uses a third as the webhook fallback; read them all at `GET /_stub/messages`. The three
  phone specs share the stub and run serially.
- **What the E2E leaves.** `phone-alerts.spec.ts` turns telephony off again at the end, so the stack is
  left `configured: true, enabled: false` ("never configured" cannot be restored through the API). It
  refuses to run, writing nothing, when the stack's telephony names any gateway other than the stub.
  `phone-alerts-c.spec.ts` also refuses to start while an instance quota is set (a killed run's
  leftover: clear the four limits in Settings → Administration → Telephony), and at the end puts the
  telephony settings back as it found them with all four limits empty, and deletes the `e2e-phonec-`
  projects it created (their channels and blocks go with them; their quota counters are purged by the
  leader within the hour).

## Service reliability operations (FR-021)

The persisted relationships for this subsystem are summarized in the
[service-reliability partial ERD](architecture.md#81-service-reliability--partial-domain-view). The two
operator-only recovery commands documented below are also listed in the
[operator recovery catalog](overview.md#15-supported-toolchain-shell-ux-and-operator-recovery); they
are maintenance tools, not ordinary user-facing commands.

The service-reliability subsystem (declared services, duration-weighted facts, durable repair
ranges) exports its operational surface only from the ACTIVE scheduler leader; a deposed
leader clears its gauges on step-down, so exactly one process describes the cluster.

### Metrics

| Metric (type) | Meaning | Action when abnormal |
| --- | --- | --- |
| `cerbix_service_repair_ranges{state}` (gauge) | Sampled queue depth for `pending`, `running` and the terminal `error` state, each an index-backed probe SATURATING at 1000 (a value of 1000 means "at least"). `complete`/`superseded` are never rescanned — they are outcome counters below. | `error` > 0 is TERMINAL parking (evidence gone / unrecomputable): inspect `last_error` in `service_repair_ranges`; the range will never retry itself. Growing `pending` with idle workers → check the leader's slice loop logs (`service_slice_failed`). |
| `cerbix_service_watermark_lag_seconds` (gauge, zero-clamped) | Worst sealed-watermark lag across declared services. Steady state ≈ late-arrival grace + one tick. A NEW service backfilling history legitimately shows a large, shrinking value. | Sustained growth (not a shrinking backfill) means the materializer is not progressing: check leader logs, DB locks, the repair queue. |
| `cerbix_service_slices_total{outcome}` (counter) | Leader slices by `worked`/`empty`/`budget`/`error`. `budget` (since iter-0231, FR-049): the slice was refused for its time budget — a statement or lock timeout inside the slice, or its own client deadline — and the next slice resumes the work. A lost leadership counts no outcome. | A stream of `budget` outcomes is a database too slow for the slice budget, logged as `service_slice_budget` at WARN: read it with `cerbix_service_watermark_lag_seconds` and the database's load; the leadership is not at stake (see "Leadership: the lock connection and the epoch fence"). A stream of `error` outcomes names its cause in `service_slice_failed` log lines. |
| `cerbix_service_repair_outcomes_total{outcome,reason}` (counter) | Range lifecycle outcomes, attributed by the range reason (`declaration`/`epoch`/`late_data`/`maintenance`/`admin`/`backfill`) — the reason is what tells a repair from a recompute. | Rising `failed` = a persistent fault under backoff; `unrecomputable` = evidence destroyed (see wedged). |
| `cerbix_service_unrecomputable_rejections_total` (counter) | The §21 rejection counter: MUTATIONS refused at preview/confirm because their range is unrecomputable (`ErrUnrecomputableRange`). Distinct from a repair range parking on evidence loss, which shows in the outcomes counter as `unrecomputable`. | Rising rejections mean operators keep asking for restatements retention already ate — check the raw retention window. |
| `cerbix_service_epoch_fanout_total` (counter) | Evaluation epochs CREATED (fan-out of execution-changing writes). | Unbounded growth without monitor edits indicates a writer re-declaring in a loop. |
| `cerbix_service_late_arrivals_total`, `cerbix_service_late_arrival_overflow_total` (counters) | Heartbeats that arrived behind the seal, and example-slot overflows, as events. | A burst after an agent outage is expected — the repairs enqueue themselves. Persistent growth means an agent's clock or route is wrong. |
| `cerbix_service_wedged` (gauge) | 1 while the subsystem is wedged. **Wedged fails the scheduler's `/readyz`, and `cerbix_ready` agrees** (§21). | See below. |

Epoch fan-out and late-arrival counters are persisted WITH their owning transaction (a
rollback takes the delta), then exported by the sampler — monotonic by construction.
Lifecycle-outcome and rejection counters record commit-independent events. The stats sampler
runs off the dispatch loop in its own goroutine, scans only index-backed bounded sets, and
FAILS CLOSED: until its first successful sample (and on any sample failure) the subsystem
reports wedged/unknown and /readyz is not healthy.

### Wedged: definition and recovery

Wedged is bounded and deliberately NARROW — an operator is REQUIRED, by definition:
- **a repair range in state `error`** — terminally parked (typically `ErrEvidenceGone`: raw
  evidence for a sealed bucket was deleted). Recovery: inspect
  `SELECT id, service_id, reason, last_error FROM service_repair_ranges WHERE state='error'`;
  if the range is genuinely unrecomputable, resolve it deliberately (delete the row or
  re-enqueue a narrower range) — the facts it could not restate remain the honest record.

Watermark LAG is deliberately NOT a wedge: a fresh 90-day adoption lags enormously while
progressing normally, and one absolute sample cannot tell that from a stuck materializer.
Alert on lag (below) and read its trend; a progress-across-samples wedge tracker is future
work, recorded in the iteration reports.

`/readyz` recovers by itself on the next stats cadence (≤15s) once the condition clears.

### Restating pre-fix history (iter-0139 carry-in defect)

Facts sealed BEFORE the iter-0139 carry-in fix may carry a wrong pre-first-observation slice
in any bucket whose member had two or more observations before the bucket start (the
evaluator's hold state was undefined and could pick an arbitrary prior row). If a window's
numbers matter enough to restate, enqueue an audited admin repair over the affected range
with the shipped command:

```
cerbix enqueue-service-repair --config /etc/cerbix/config.yaml \
  --project <project-id> --service <service-id> \
  --from 2026-06-01T00:00:00Z --to 2026-07-01T00:00:00Z
```

It goes through the store's own enqueue path — pending same-reason union coalescing, bucket
flooring/ceiling, the audited `admin` reason — and only ENQUEUES: the scheduler leader
executes the recompute under the normal repair machinery, with the fixed carry-in, recording
the before/after movement per §10.6. There is no automatic mass restatement: a correction of
sealed history is an operator decision, not a background job.

### Fact partitions

`service_reliability_buckets` is range-partitioned by month in BOTH storage modes. The leader
pre-creates upcoming months (`ensure_service_fact_partitions_failed` warns on failure); the
DEFAULT partition keeps inserts safe meanwhile. A month whose rows landed in DEFAULT is
adopted automatically on the maintenance cadence, with the PARENT COPY AUTHORITATIVE
throughout: the long phase only COPIES into a standalone staging table (facts never leave
the parent's view; a crash resumes via pg_inherits detection), and the short fenced cutover
(DELETE…RETURNING under the parent lock → distinct-filtered upsert → ATTACH) imposes the
final content under ONE transaction-wide 5s budget — queueing, sweep, attach and commit
together, via the same deadline mechanism as the leader slices. The fenced workload is inherently O(rows still
in DEFAULT for the month) — hole-free incremental shrinking does not exist under native
partitioning — so the supported bound is DECLARED (D-0161, spec §10.11): a month with more
than 100 000 remaining DEFAULT rows is refused, and the bound is enforced TWICE — a cheap
preflight before any parent lock (no doomed all-row DELETE repeats across cadences), and
again UNDER the parent's ACCESS EXCLUSIVE lock before the sweep, because the unlocked count
alone is a TOCTOU against concurrent writers. A refused month stays fully visible and
surfaces through `cerbix_service_fact_maintenance_failing` with the month named in the
repeating `ensure_service_fact_partitions_failed` WARN.

Recovery, precisely:
- **Hot month under the bound**: quiesce the writers keeping it hot (resolve error-state
  repair ranges, stop replaying historical batches into it) and WAIT — the copy resumes from
  the staging's own max key each cadence, monotonically, and the last cadence needs one fence
  window (one transaction-wide 5s budget of parent lock, commit included).
- **Everything else — oversize month, or a month that still fails the fence every cadence
  after quiescence** (the bound is a row count, not a wall-clock guarantee; slow storage can
  exhaust 5s under 100k rows): run the shipped operator command in a maintenance window:

  ```
  cerbix adopt-fact-month --config /etc/cerbix/config.yaml --month 2026-05 --timeout 10m
  ```

  It is the SAME adoption code path with an operator-chosen fence budget and the row gate
  off: month input is validated (`YYYY-MM`), the copy phase holds no parent lock, the fenced
  cutover (lock → authoritative sweep → attach → commit) runs inside `--timeout`, an error
  rolls back leaving the parent authoritative and the staging resumable, and a rerun of an
  already-attached month is a no-op success. The command is covered by an end-to-end test
  against a real migrated database; there is no manual psql procedure to reproduce.

Past months never roll out of reach: the recovery probe adopts the oldest stranded month, one
per cadence, before any current-month work.
Facts are never purged by retention — they are the sealed product; raw heartbeat retention is
governed separately.

### Alerting evaluator: a stall, and what it costs (FR-021 §16.6b)

The two alerting arms run as leader-only sub-cadences: the LIVE signal every 30s, the SEALED
burn signal every 60s. Both export the same fixed, low-cardinality families — labelled by
`signal` (`health`|`burn`) and nothing else. There is deliberately no tenant, service, target or
rule label: this surface is reachable by anyone who can create a service.

| Metric (type) | Meaning |
| --- | --- |
| `cerbix_service_alert_evaluations_total{signal,outcome}` (counter) | Units of work by outcome, `ok`\|`error`\|`skipped`. The unit is what gets a verdict: a SERVICE for `health`, a burn RULE for `burn`. `skipped` is where the burn arm's HOLDs land — a successful evaluation that cannot be quoted. A pass that failed wholesale counts one `error`. |
| `cerbix_alert_delegation_fail_open_total{reason}` (counter) | A monitor alert that PAGED because coverage could not be confirmed, by the clause that failed. `no_owning_service` is the ordinary case — nothing claims this monitor — and the interesting values are the ones saying a replacement exists and went quiet: `stale_lease`, `evaluation_error`, `unroutable`, `onset_pending`, `held`, `generation_changed`, `revision_changed`, `never_evaluated`, `state_not_pageable`, `policy_pages_nothing`, `not_owned`, `no_enabled_target`, `rule_unevaluated`, `onset_undelivered`, `latch_inconsistent`. Three more are OPERATIONAL and have no badge counterpart: `error` (the lookup itself failed — not the same as `evaluation_error`, which is a successful lookup finding a recorded failure), `record_failed` (coverage confirmed, the suppression record could not be written, so it fails open), and `unspecified` (a dis-armed verdict with no reason — a cerbix defect, report it). The clause values come from the same evaluation as the service badge; with SEVERAL candidate services the counter names the furthest miss, which is always one of their badges but not necessarily the one on screen. §16.6b has both tables, with the selection RANK in a column. `stale_lease` on the burn arm means an expired lease and nothing else: a withheld onset reports `unroutable` and then `onset_pending` (D-0178), so a burn `stale_lease` really is the scheduler. `onset_undelivered` is the one to watch after a channel is deleted mid-outage: the page WAS sent and resolved to nobody, so the service stops covering and its members page for themselves until an announcement is received again (D-0179). |
| `cerbix_service_alert_withheld_total{signal,reason}` (counter) | ONSETS a successful evaluation refused to announce (D-0176), by REASON: `unroutable` (nothing could receive it — somebody's paging configuration is broken NOW) or `no_governing_revision` (no declaration governs the service yet — the paging configuration is fine and the declaration has not taken effect). The two have different owners, which is why one number would have sent the wrong person to look. Its own family rather than a fourth `outcome`, because that label partitions the units of work and this is something that did not happen to one. A persistent non-zero rate means somebody's paging configuration is broken, not that the services are fine: the members are paging for themselves meanwhile, and each service announces as soon as a route exists. Distinct from `..._undeliverable_total`, which is an announcement that WAS made to a route that has gone since. |
| `cerbix_service_alert_emitted_total{signal,edge}` (counter) | Alert edges ENQUEUED (`onset`\|`close`) — not deliveries; the outbox owns those. |
| `cerbix_service_incidents_total{action}` (counter) | Incidents a MACHINE opened or resolved for a SERVICE (`opened`\|`resolved`, FR-022). Deliberately NOT folded into the edge counter: an onset for a service whose incident is already open announces WITHOUT opening one, so a persistent gap between `emitted{edge="onset"}` and `incidents{action="opened"}` is a real signal — the open is being refused by the per-service index because something older never resolved. |
| `cerbix_service_alert_active{signal}` (gauge) | Open (unclosed) alert episodes, sampled, saturating at 1000. |
| `cerbix_service_alert_backlog{signal}` (gauge) | Owning services (`health`) and enabled burn targets (`burn`) DUE for evaluation — DB-clock lease expired, or never evaluated. Saturates at 1000. |
| `cerbix_service_alert_last_success_seconds{signal}` (gauge) | Unix time of the last SUCCESSFUL pass. A failed pass leaves it aging on purpose. |
| `cerbix_service_alert_lag_seconds{signal}` (gauge) | How far behind the stalest verdict of that pass was. |

**Incident webhook ordering, and where it stops.** cerbix orders an incident's lifecycle events in
DISPATCH, for each target: the claim does not release an event while an earlier event of the same
incident is claimed and not settled or due, and the delivery sends the event to a target only when that
target accepted every earlier unfinished event of the incident (D-0177, amended by D-0293; "Outbox: an
incident's events in order for each target"). It does NOT promise the order
they ARRIVE in. Delivery is at-least-once and a receiver is a remote system: a request whose worker
lost its lease mid-flight can still land, and a retry can land twice. Every payload therefore carries
`incident.id` and `seq` — unique per event, monotonic per incident, stable across retries. Payloads
from before D-0177 have no `seq` and are delivered as they always were.

What a receiver can build on that is two different things, and they are not interchangeable:

- **Current state, last-write-wins.** Keep the highest `seq` applied per incident and discard
  anything lower. This is one integer and it cannot regress: a retry is idempotent, and a late
  event that arrives after a newer one is dropped rather than applied backwards. It does not
  reconstruct the history — the dropped event is GONE from the receiver's view, so a status page
  built this way is always right about NOW and may never have shown a step it skipped.
- **Exact causal history.** Track the next `seq` expected per incident, buffer anything ahead of
  it, and apply in order as the gaps fill. This preserves every step, and it needs a policy for a
  gap that never fills: an event can be dead-lettered here and will then never arrive, so a
  receiver that waits forever stalls that incident. Bound the wait, then fall forward.

If subscribers report an update for an outage they were never told began, the two candidates are a
receiver doing neither of the above, and an opening event that genuinely never arrived (its delivery
dead-lettered, or in flight from a worker that lost its lease). `seq` tells them apart: the opening
event's `seq` is in the payload of the update they DID get, so a gap is visible at the receiver, and
the outbox's own dead-letter state says which side it happened on.

**The stall.** Symptom: `cerbix_service_alert_lag_seconds` climbing (with backlog that does not
drain), the scheduler failing `/readyz`, and `cerbix_alert_delegation_fail_open_total` rising on
the delivery side. Readiness is the lag: a pass whose lag exceeds **3 × its cadence** — the same
multiplier the evaluator writes its freshness lease with — marks the SCHEDULER not-ready. It
never marks the API not-ready: reads and the public status page are unaffected, and taking the
API out of rotation for an alerting stall would turn a degradation into an outage.

Immediate consequence: coverage DIS-ARMS, so member monitors page for themselves — noisier, not
silent. Nothing is lost while it lasts.

Recovery: restart the leader (a standby takes over; readiness recovers on the next pass inside
the bound). There is nothing to replay — arming is DERIVED from the last verdict's freshness and
generations, never stored as a decision, so a recovered evaluator re-arms by evaluating.

### Incident rows the 00090 repair reported but did not fix (D-0182)

Migration 00090 repairs two classes of durable damage and REPORTS two it will not guess at. Both
warnings appear once, in the migration output of the upgrade that crosses it. If you missed them, the
queries are below and are safe to run at any time.

**Member snapshots that MIGHT name a revision that was not yet governing.** The migration prints an
upper bound, not a defect count: the snapshot table stores the member list and no revision id, so a
wrong one cannot be told from a right one by inspection, and most of the reported set is correct.

```sql
SELECT i.id, i.title, i.started_at, s.slug
  FROM incident_member_snapshots ms
  JOIN incidents i ON i.id = ms.incident_id
  JOIN services  s ON s.id = i.service_id
 WHERE EXISTS (SELECT 1 FROM service_definition_revisions r
                WHERE r.service_id = i.service_id AND r.effective_at > i.started_at)
 ORDER BY i.started_at DESC;
```

What to do: nothing, for an incident that is closed and read. The snapshot is a record of who was on
the hook, and a wrong one over-states or under-states the membership by whatever the revision changed
— compare it against `service_definition_members` for the revision you believe governed, and correct
it BY HAND only where you know the answer. Do not derive the revision from `started_at`: that column
is the transaction clock and the evaluator used `statement_timestamp()`, so the two can disagree
across a boundary. That is the whole reason the migration does not do this for you.

**Anchorless open auto-incidents.** Both the monitor and the service are gone, so nothing says what
they were about.

```sql
SELECT id, title, started_at, project_id
  FROM incidents
 WHERE source = 'auto' AND status <> 'resolved'
   AND service_id IS NULL AND monitor_id IS NULL
 ORDER BY started_at;
```

These block nothing — the per-subject uniqueness indexes key on an anchor these rows do not have — so
the only cost is a stale row on the incident list. Resolve them by hand once you are satisfied they
are historical:

```sql
UPDATE incidents SET status = 'resolved', resolved_at = now(), updated_at = now()
 WHERE id = '<id>';
```

### Suggested alerts

- `cerbix_service_wedged == 1 for 5m` — page: the subsystem needs an operator by definition.
- `cerbix_service_alert_lag_seconds{signal="health"} > 90` (or `{signal="burn"} > 180`) `for 10m` —
  page: the evaluator is stalled and members are paging for themselves.
- `time() - cerbix_service_alert_last_success_seconds > 300` — ticket: an arm that keeps failing
  never updates its lag, so the aging last-success is what catches it.
- `cerbix_service_alert_backlog > 0 for 30m` — ticket: work that never drains at a fixed slice
  cap of 50 means the installation outgrew one leader's cadence.
- `cerbix_service_repair_ranges{state="error"} > 0 for 15m` — ticket.
- `increase(cerbix_service_slices_total{outcome="error"}[15m]) > 10` — ticket. Since iter-0231 a slice refused
  for its time budget counts as `budget`, not `error`, so this rule no longer fires on a merely slow
  database.
- `sum(rate(cerbix_service_slices_total{outcome="budget"}[15m])) / sum(rate(cerbix_service_slices_total[15m])) > 0.5 for 30m` —
  ticket: most slices meet their budget's end, so the database is too slow for the service work; pair it
  with the watermark lag below before acting.
- `cerbix_service_watermark_lag_seconds > 3600 AND its 1h trend is not decreasing` — ticket:
  a growing lag with no backfill in flight is a stuck materializer.
- `cerbix_service_fact_maintenance_failing == 1 AND time() - cerbix_service_fact_maintenance_last_success_timestamp_seconds > 1800` —
  ticket: a stuck month (see the recovery split above). Before any success, last-success is
  floored at tracking start, so a first-cadence blip cannot trip the 30-minute age.

## Reliability gate operations (FR-024)

The gate (`docs/specs/func-reliability-gate.md`, revision 13; implementation iter-0163) answers one
question for a pipeline: does the error budget of THIS service, for the SLO window its policy names,
allow a release right now. It reads facts cerbix has already sealed and evaluated — the reliability
report, the burn latches, the open auto-incident, the coverage clauses — in ONE `REPEATABLE READ`
transaction, records the decision in a bounded ledger, and computes nothing of its own. The routes
(`internal/api/handlers_gate.go`) and the ledger store (`internal/store/gatedecision.go`, `gateledger.go`,
`gatemaintenance.go`) landed in iter-0163 (FR-024); the metric surface
(`internal/metrics/gate.go`), the CLI (`internal/cli/gate.go`), the `gate.*` keys
(`internal/config/config.go`, `docker/config.example.yaml`), the domain vocabulary
(`internal/domain/gate.go`) and the schema (`internal/store/migrations/00093_reliability_gate.sql`)
are in the tree. Route shapes below are the spec's (D13a, §5).

Two words carry the whole contract. `state` is what was OBSERVED: `ALLOW`, `WARN`, `BLOCK`, `UNKNOWN`,
or `NOT_CONFIGURED` (the service has no policy). `action` is what the pipeline should DO: `ALLOW`,
`WARN` or `BLOCK`; `NOT_CONFIGURED` has none. A known `BLOCK` is never softened by an unknown
neighbour, and an override changes `action` and nothing else.

### The gate says UNKNOWN

`UNKNOWN` is about the FACTS, not about the pipeline or the gate: a clause the policy assigns `block`
or `warn` could not be answered. The token, the network and cerbix itself are fine — cerbix is saying
it does not currently KNOW whether the budget allows the release, and `reasons[]` names every clause
that could not be answered, each with its reason code. A clause assigned `ignore` never produces
`UNKNOWN`, whatever its facts look like.

| Reason code | What it means | What to do |
|---|---|---|
| `seal_stale` | `evaluated_at − sealed_through` exceeds the policy's `max_seal_lag_seconds`: the materializer is behind, and the budget has not been measured since `sealed_through`. Every budget clause is unavailable (D8a). | Open the service page: it shows the same `sealed_through` and `seal_lag` the gate acted on — the report path states both and the gate derives nothing, so the two cannot disagree. Then read `cerbix_service_watermark_lag_seconds` and the FR-021 section above (a stalled leader, a wedged repair range, a stuck fact partition). Do not "fix" it by loosening the policy. The floor of `max_seal_lag_seconds` is **300 s** because a HEALTHY materializer sits at a lag of `[2m, 3m)` — `LateArrivalGrace` 120 s + `CanonicalBucket` 60 s, before queueing and commit — so the floor is that bound plus two buckets of headroom (`domain.MinSealLag`, D8a); the default is 900 s (15 min). A policy at the floor on a healthy stack is NOT `seal_stale`; a lag past the bound is a real fault in the seal pipeline. |
| `facts_stale` | A burn clause's latch is stale: the rule's lease has expired, or no burn evaluation exists for that rule yet. | The burn arm of the alerting evaluator — `cerbix_service_alert_lag_seconds{signal="burn"}`, `cerbix_service_alert_backlog{signal="burn"}`, "Alerting evaluator: a stall" above. A NEW target's rules read `facts_stale` until their first evaluation. |
| `never_sealed` | No fact has been sealed for this service at all: a fresh declaration, or one whose SLI members have never reported. | Wait for the first seal (a new service backfills first); check the service has SLI members and a governing definition revision. |
| `window_target_missing` | The service has no SLA target for the policy's `window` (D2). A policy for a window without a target is refused at write time, so this means the target was deleted afterwards. | Recreate the target for that window, or rewrite the policy for a window that has one. |
| `no_objective` | The window's target exists but carries no objective, so there is no budget to derive. | Set the objective on the target. |
| `budget_withheld` | The report WITHHOLDS the number for this window — the same withholding the service page shows (for example a definition revision spanning the window). A withheld number is a withheld clause, never a zero. | The service page names the withholding reason; resolve that. The gate never quotes a number the page would withhold (invariant 1). |

What happens next is the operator's declared choice, not a default: every policy carries
`unknown_behavior: warn | block` and cannot be created without one (D5). `state` stays `UNKNOWN` — the
word is in the response and on the CLI's stdout line regardless — and `action` becomes `WARN` (exit 0)
or `BLOCK` (exit 2) accordingly. A fresh installation has no sealed facts for hours, which is why the
choice is explicit: a silent `block` breaks onboarding and a silent `warn` is a fail-open nobody chose.

Not `UNKNOWN`: `NOT_CONFIGURED` (no policy — `reason: not_configured` with a documentation link, no
`action`, CLI exit 4) and a 503 (`snapshot_conflict` after the one retry, or `ledger_unwritable`),
where NO decision was made and nothing was recorded — the CLI exits 1 and the pipeline asks again.

### Overrides: lifting a BLOCK for a bounded time

Who: a principal holding `gate:override` — `project_admin` and above in v1 (D12); an API token asks
with the role it already has. A pipeline cannot approve itself: the override is never a field of the
decision request, and any client-supplied actor field on either endpoint is refused as unknown.

Create one against the policy revision you are looking at:

```
POST /api/v1/projects/{p}/services/{s}/gate/override
{"policy_revision": <revision from GET …/gate/policy>, "reason": "<1..500 chars>", "expires_at": "<RFC3339>"}
→ 201 {id}
```

`expires_at` must be after the database's `now()` and at most **7 days** ahead — a hard maximum, not a
default; there is no default. The actor is server-derived and stored twice: the typed attribution the
audit log uses AND an immutable `actor_label` (`token:<name>` for an API token, the user for a person),
so the evidence names who did it for as long as the row exists, after the token is deleted too. The
mutation goes to the tenant audit log.

What it changes: **`action` only — never `state`, never `reasons[]`** (D9). A `BLOCK` under an active
override answers `state: BLOCK`, `action: ALLOW`, `unoverridden_action: BLOCK` and
`override: {id, actor_label, reason, expires_at}`; an `UNKNOWN` whose `unknown_behavior` is `block`
likewise. `WARN` and `ALLOW` are left alone; `NOT_CONFIGURED` is never overridden. The CLI prints
`override=<actor_label>` on its stdout line and exits 0.

How to see it: `cerbix_gate_decisions_total{state="BLOCK",action="ALLOW",overridden="true"}`. The
`state` label stays the truth, so this series is exactly "releases that went out over a blocking
budget" — review it after any incident, and alongside the audit log, which has the override's reason.

Lifecycle, and the 409s a stale screen will meet:

- at most ONE unrevoked override per service: a second `POST` is 409 `override_active`. An expired one
  releases its slot (closed as `expired` under the service lock before the insert);
- a `policy_revision` that is not the current one is 409 `revision_conflict` — read the policy again;
- a policy edit or a policy `DELETE` revokes the active override in the same transaction
  (`revoked_reason: policy_changed` / `policy_deleted`), so an override never outlives a tightening of
  the policy it was granted under;
- revocation is by the override's immutable id, never "the current one":
  `DELETE /api/v1/projects/{p}/services/{s}/gate/overrides/{override_id}` → 204. Revoking an expired,
  already-revoked or superseded override is 409 `override_not_active`, never a silent 204, so a UI that
  held override A while B was created cannot revoke B by accident;
- reads: `GET …/gate/override` is the ACTIVE override (404 `none_active` otherwise); `GET …/gate/overrides`
  is history, the newest 50; `GET …/gate/overrides/{override_id}` is any override with both attribution
  triples and its read-time `status: active | expired | revoked | inert` (`inert` = the policy has moved
  on since it was granted).

From the SPA (iter-0163, D-0207). A project admin creates and revokes overrides from the `Release gate`
card on the service page (`frontend/src/components/ServiceGate.vue`): revocation is by the override's id,
the add form takes the reason and an `until` of at most 7 days, and a stale screen meets the same 409s as
above (`override_active`, `revision_conflict`, `override_not_active`) as a banner with a Reload that
re-reads before any further mutation is allowed. An editor edits the policy from the same card — Save and
Delete send `expected_revision`, and 409 `revision_conflict` is surfaced the same way. The ledger is
browsed at `/gate/decisions` (an explicit range of at most 31 days per page, `?service=` pre-filter,
cursor paging), one record at `/gate/decisions/:id`, the per-service override history at
`/services/:id/gate/overrides`. Nothing else changes: the SPA reads the same routes the CLI does, never
`POST`s a decision, and the audit log holds the reason of every override and policy mutation whichever
door it came through.

### The decision ledger: retention, disk and the maintenance pass

Every decision is one immutable row in `service_gate_decisions` — the gate's own bounded store and the
only new thing FR-024 keeps. Decisions are NOT audit rows: a busy pipeline would bury the tenant audit
log under its own heartbeat. Policy and override mutations ARE audited. A row stores the service slug
and name, the policy snapshot and the full evidence, so it stays readable by id after the service is
renamed or deleted (`service_id` becomes null; the row is cascaded with its project).

The table is RANGE-partitioned by `evaluated_at`, one partition per UTC day, in BOTH storage modes (a
plain partitioned table, no hypertable, and no DEFAULT partition), and **`gate.decision_retention_days`**
(default 90, range 7..365) is enforced by removing WHOLE partitions — never a row `DELETE`. Two
boundaries, both stated (D10), under a healthy pass:

- a row stops being READABLE on the ledger routes when its partition is DETACHED:
  `retention + <1 day + ≤ decision_purge_every` after `evaluated_at`;
- its BYTES exist until the deferred `DROP` one pass later:
  `retention + <1 day + ≤ 2 × decision_purge_every`.

Beyond either boundary is BACKLOG — visible in `cerbix_gate_decisions_partitions_pending_drop`, alerted
on below, and not a bound the product promises while a lock refusal or a lost session can delay a pass.

The pass runs on the scheduler leader in its own goroutine, but its authority is its OWN session-level
advisory lock (slot 3 of the `"cerbix" + slot` namespace; slot 1 is scheduler leadership, slot 2
migrations), and every statement of a pass runs on the one pinned connection that holds it — so a
deposed node cannot detach or drop anything after losing the lock, by construction. Each DDL statement
runs under `lock_timeout = 2s` and `statement_timeout = 10s`; a refusal is logged, counted in
`cerbix_gate_maintenance_errors_total{kind="lock_timeout"|"statement_timeout"}` and retried next pass,
never escalated to a longer wait. Per pass: up to `decision_partition_create_max` days are created
ahead (create standalone + attach, nearest horizon first, keeping `decision_partition_lead_days` of
writable horizon), then up to `decision_purge_max_partitions` removal STAGE-OPS (finalize → drops whose
snapshot gate is open → detaches, oldest first). Steady state consumes two stage-ops a day, so a
retention shortened by many days converges only at the surplus above that: for a large cut, raise
`gate.decision_purge_max_partitions` (or shorten `gate.decision_purge_every`) temporarily rather than
wait, then put it back.

**Disk.** A row is bounded by CHECKs — evidence ≤ 4 KiB, reasons ≤ 1 KiB, policy snapshot ≤ 4 KiB — so
at most ≈ 10 KiB and typically ≈ 1.5 KiB of PAYLOAD. What the §5a bounds allow, per replica:

| | rows / day | rows / 90 d | payload / 90 d typical → bound | rows / 365 d | payload / 365 d typical → bound |
|---|---|---|---|---|---|
| a real installation (≈ 200 decisions/day) | 200 | 18 000 | 27 MB → 180 MB | 73 000 | 110 MB → 730 MB |
| defaults saturated (`60/min` process) | 86 400 | 7 776 000 | 11.7 GB → 78 GB | 31 536 000 | 47 GB → 315 GB |
| hard maximum saturated (`600/min` process) | 864 000 | 77 760 000 | 117 GB → 778 GB | 315 360 000 | 473 GB → 3.2 TB |

Payload is not disk: tuple headers, TOAST, the four indexes per partition (about 240 B of index entries
per 1.5 KiB row) and fill factor sit outside the three JSON CHECKs, so physical size is roughly 2–3×
payload. **Size disk from `cerbix_gate_decisions_bytes`** (the sum of `pg_total_relation_size` over
partitions not yet dropped) **after the first week of real traffic, and from 3× the bound column before
it.** One daily partition at saturated defaults holds 86 400 rows ≈ 130 MB typical and is removed in two
catalog operations. The bounds are process-local by contract: multiply by the `api`/`all` replica count
for a cluster. Raising **`gate.evaluate_rate_process_per_minute`** raises THIS table — read it first.

### The CLI's environment contract

`cerbix gate check --project <id> --service <id> [--json] [--timeout 10s]` performs exactly ONE
`POST …/gate` and exits by the answer's `action`. It is a security and operations surface, not a
convenience (D16, `internal/cli/gate.go`): it opens no database, reads no config file, follows no
redirect.

| Variable | Meaning |
|---|---|
| `CERBIX_URL` | The server base URL (`https://cerbix.example.com`; a reverse-proxy sub-path is tolerated). No credentials, query or fragment. A 3xx is NOT followed — exit 1 with "set `CERBIX_URL` to the final address" — because following it would carry the bearer token to a host the operator did not name, or turn the POST into a GET. |
| `CERBIX_TOKEN` | The API token. **Environment only, never a flag**: flags land in shell history and process lists, and a `--token` flag does not exist. Missing → exit 1, naming the variable. |
| `CERBIX_CA_FILE` | Optional PEM file appended to the system roots. TLS verifies by default (TLS ≥ 1.2); there is no skip-verify option. |

| Exit | Meaning |
|---|---|
| `0` | `action` is `ALLOW` or `WARN` — including `state: UNKNOWN` under `unknown_behavior: warn`; the word `UNKNOWN` is on stdout regardless. |
| `2` | `action` is `BLOCK` — including `UNKNOWN` under `unknown_behavior: block`. Usage errors (a bad flag, a missing `--project`/`--service`, a non-positive `--timeout`) also exit 2: a pipeline that cannot even ask the gate must not proceed either. |
| `4` | `state: NOT_CONFIGURED` — the service has no policy. What to do with that is the integration's visible choice; it is never rendered as `ALLOW` or `WARN`. |
| `1` | Transport, timeout (`--timeout`, default 10 s), TLS, auth, any other 4xx/5xx — including 503 `snapshot_conflict` / `ledger_unwritable`, where no decision was made — a malformed response, and **429**. The CLI does NOT retry a 429 (a pipeline that retries into a rate limit is the load the limit exists to shed): it prints the server's `Retry-After` (whole seconds, `ceil`ed, never below 1) on stderr and exits 1; back off in the pipeline. |

stdout is ONE line — `state=<STATE> [action=<ACTION>] policy_source=<SOURCE> policy_owner_id=<ID> policy_revision=<REVISION> window_mode=<MODE> evaluated_windows=<WINDOWS> [override=<actor_label>] decision=<decision_id>`.
Absent policy evidence is rendered as `none`; evaluated windows are comma-separated in canonical
order. With `--json`, stdout remains the API response byte for byte (it carries `schema_version`).
Every reason and every diagnostic goes to stderr. Store `decision_id` with the deploy: it resolves
later, by id, through the project-scoped ledger route, after the service has been renamed or deleted,
and a replayed id is
visibly old because it carries its own `evaluated_at`.

### Metrics and suggested alerts

Nine families, every label set CLOSED (`internal/metrics/gate.go`): no principal, service or token ever
becomes a label, because this surface is reachable from an authenticated pipeline on every decision,
and a recorder handed a value outside its set records nothing. The four ledger gauges are exported
ONLY by the process that currently holds the gate maintenance session and are cleared when it loses
it — so exactly one process describes the ledger, and a threshold alert on a gauge must be paired with
an `absent()` alert, or a vanished leader reads as "no problem".

| Metric (type) | Labels | Meaning |
|---|---|---|
| `cerbix_gate_decisions_total` (counter) | `state`, `action`, `policy_source`: `service` \| `project` \| `none`, `window_mode`: `one` \| `all` \| `none`, `overridden` | Decisions by observed state and effective action. `none` is used for both policy dimensions only with `NOT_CONFIGURED`; no window name or target id becomes a label. |
| `cerbix_gate_evaluate_rejected_total` (counter) | `reason`: `process_inflight` \| `principal_inflight` \| `process_rate` \| `principal_rate` | Evaluations refused by a process-local bound BEFORE any transaction (a 429: no report, no ledger row, no rate token burnt). |
| `cerbix_gate_evaluate_errors_total` (counter) | `kind`: `snapshot_conflict` \| `timeout` \| `ledger_unwritable` \| `error` | Admitted evaluations that failed. Evaluation errors ONLY — a maintenance failure never moves this family. |
| `cerbix_gate_maintenance_errors_total` (counter) | `kind`: `lock_timeout` \| `statement_timeout` \| `partition_identity` \| `error` | Ledger maintenance statements refused or failed; each retried next pass, never escalated to a longer wait. |
| `cerbix_gate_decision_duration_seconds` (histogram) | — | Wall time of one admitted evaluation, request to decision, fixed buckets 0.05 … 30 s. |
| `cerbix_gate_decisions_partitions_pending_drop` (gauge) | — | Partitions attached past the retention cutoff plus detached but not yet dropped — the backlog. |
| `cerbix_gate_decisions_oldest_partition_age_seconds` (gauge) | — | Age of the oldest attached partition's upper bound; 0 when none is past the cutoff. |
| `cerbix_gate_decisions_writable_horizon_seconds` (gauge) | — | Seconds until the upper bound of the newest attached partition, from the registry and the catalog; the ledger stops accepting decisions at 0. |
| `cerbix_gate_decisions_bytes` (gauge) | — | `pg_total_relation_size` summed over partitions not yet dropped — the number to size disk from. |

| Alert | Severity | Meaning / what to do |
|---|---|---|
| `cerbix_gate_decisions_writable_horizon_seconds < 172800` (2 days) | ticket | The maintenance goroutine or the scheduler leader is gone: the lead of `decision_partition_lead_days` is being consumed and nobody is creating partitions. The gate stops RECORDING when it reaches 0 — and a leader absent that long has already pushed every policy past `max_seal_lag_seconds`, so the gate is saying `UNKNOWN` before it stops recording. Check the scheduler leader and its logs; pair with `absent(cerbix_gate_decisions_writable_horizon_seconds)`. |
| `cerbix_gate_decisions_partitions_pending_drop >= 2 for 6h` | ticket | Removal is being refused by `lock_timeout` pass after pass (see that row), or the pass is not running at all. Steady state is 0 or 1. |
| `cerbix_gate_evaluate_errors_total{kind="ledger_unwritable"} > 0` | **page** | The writable horizon was EXHAUSTED: a decision found no partition for its `evaluated_at`, the API answered 503, the pipeline got no decision. Restore the leader and its maintenance pass; the next pass creates the missing days nearest-horizon-first. |
| `cerbix_gate_maintenance_errors_total{kind="partition_identity"} > 0` | **page** | A relation under our partition name lacks our `cerbix:gate-ledger:<owner_token>` marker, or its shape is wrong, or the registry row is in a state no crash produces. That DAY is left alone until a human looks; the other days proceed, so one bad relation cannot exhaust the horizon by itself. Compare `service_gate_decision_partitions` with `pg_class` and `obj_description` for the named day; do not rename or drop by hand without reading D10. |
| `rate(cerbix_gate_maintenance_errors_total{kind="lock_timeout"}[1h]) > 0` | ticket | Something holds `ACCESS EXCLUSIVE` on the ledger or one of its partitions during maintenance — a manual DDL, a long-running dump, a stuck backup. Find it in `pg_locks` joined to `pg_stat_activity`. |
| `rate(cerbix_gate_evaluate_rejected_total[5m]) > 0` sustained for 15m | ticket | A pipeline is looping into the limit (the CLI never retries a 429 by itself, so this is a wrapper or a fleet). Read the `reason` label: `principal_*` names one token's loop, `process_*` means the replica's whole budget is spent — read the capacity table above before raising anything. |
| `cerbix_gate_evaluate_errors_total{kind="snapshot_conflict"}` rising (`increase(…[15m]) > 0`) | ticket | Serialization failures the single retry is not absorbing — contention on the service's rows (policy writes, overrides, alert latches) while decisions run. A steady rate means a pipeline and an editor are fighting over one service. |

### PostgreSQL ≥ 15.9 is recommended for the ledger (the floor stays 15.0)

Ledger retention is `ALTER TABLE … DETACH PARTITION … CONCURRENTLY` followed, later, by a `DROP TABLE`
of the standalone relation. PostgreSQL 15.9's release notes fix "possible crashes and 'could not open
relation' errors in queries on a partitioned table occurring concurrently with a DETACH CONCURRENTLY
and immediate drop of a partition". cerbix does not RELY on that fix: the drop is deferred to a later
pass and gated on snapshots — it runs only when `detached_at <= now() − decision_purge_every` on the
database clock AND no backend in the database has a transaction older than the detach
(`pg_stat_activity.xact_start`) — a sequence that is safe on every supported 15.x, which is why the
enforced floor (`minServerVersionNum`, 15.0, see "PostgreSQL 15 is a hard requirement" above) does not
move. Running ≥ 15.9 is belt to those braces: it removes the server-side defect class instead of only
sidestepping it. 16 is what every image and CI job here uses.

### The `gate.*` keys

All ten are validated at configuration load; a value outside its range refuses to start, naming the
key and the range (`internal/config/config.go`; the example block in `docker/config.example.yaml`).
Two cross-checks name both keys: `decision_partition_create_max × floor(86 400 / decision_purge_every)`
must be at least 2 (one day's partition plus catch-up) and
`decision_purge_max_partitions × floor(86 400 / decision_purge_every)` at least 4 (strictly more than
the two stage-ops a day of steady state).

| Key (`gate.*`) | Default | Range | Meaning |
|---|---|---|---|
| `evaluate_inflight_process` | 8 | 1..64 | decisions in flight per PROCESS; the (n+1)th is 429 `process_inflight` before any transaction |
| `evaluate_inflight_principal` | 2 | 1..16 | decisions in flight per principal (token id or user id); 429 `principal_inflight` |
| `evaluate_rate_principal_per_minute` | 10 | 1..600 | token bucket per principal: capacity = the value, refill value/60 per second; drained → 429 `principal_rate` |
| `evaluate_rate_process_per_minute` | 60 | 1..600 | token bucket for the process, same algorithm; drained → 429 `process_rate`. Raising it raises the capacity table above |
| `evaluate_tx_budget_ms` | 5000 | 500..30000 | begin-through-commit budget of the decision transaction, through the store's deadline wrapper |
| `decision_retention_days` | 90 | 7..365 | ledger retention by whole-partition removal — readable until detach, on disk until the deferred drop (the two boundaries above) |
| `decision_partition_lead_days` | 7 | 2..30 | days of partitions kept created ahead — the writable horizon the gauge measures against |
| `decision_partition_create_max` | 3 | 1..8 | days created (create + attach) per maintenance pass, nearest horizon first |
| `decision_purge_every` | 1h | 5m..24h | maintenance cadence on the gate's own fenced session; a pass's whole lifecycle fits 30 s (work ≤ 27 s + cleanup ≤ 3 s) |
| `decision_purge_max_partitions` | 8 | 1..48 | removal stage-ops (finalize, drop, detach) per pass; steady state is two a day |

## Change intelligence operations (FR-025)

Change intelligence (`docs/specs/func-change-intelligence.md`, revision 3 with the forward corrections
D-0211 and D-0212; implementation iter-0165) lets a pipeline RECORD that a release, rollback or flag flip
happened to a service, and lets the service's existing sealed facts answer what changed and when (the
timeline), which changes preceded an incident (the correlation) and how the SLI read before and after (the
comparison). It computes no new reliability fact, keeps no deployment catalog, takes no action on any
external system and never says "caused". The routes are `internal/api/handlers_change.go` (limiter
`internal/api/changelimiter.go`), the store `internal/store/change.go` (the comparison lives with the
series owner in `internal/store/servicereport.go`), the CLI `internal/cli/change.go`, the metrics
`internal/metrics/change.go`, the keys `internal/config/config.go` (example block in
`docker/config.example.yaml`), the schema `internal/store/migrations/00094_change_intelligence.sql`.

### The CI token: `role: editor, actions: [gate:evaluate, change:record]`

Create the pipeline's token with the editor role and the two-entry allow-list. What it CAN do: ask the
gate (`POST …/gate`, `cerbix gate check`) and record changes (`POST …/changes`, `cerbix change record`).
What it CANNOT do: anything else — `GET …/services`, the policy routes, the change timeline, the
comparison, the incident routes and every other action are 403 (never 404: the project stays visible,
because visibility is membership and the list narrows actions only). Rules of the list:

- `actions` omitted or `null` — the token's role decides, exactly as every token created before FR-025;
- an entry outside the action catalogue is 400 `action_unknown`; an entry the token's ROLE does not grant
  is 400 `action_not_granted` naming it (D-0212) — a viewer token cannot list `change:record`, and the
  mistake surfaces at the form, not at the pipeline's first 403;
- `status_page:read` (D-0278): every role grants it. A token WITH a list reads the organization's status
  pages (list, configuration, preview render, history, feed, components) only when the list names it —
  a list made before the action existed does not, so such a token now gets 403 there and needs a new
  token. Only `org:manage` receives an unlisted page's token; every other reader gets
  `has_unlisted_token: true`;
- the list is immutable: `PATCH`/`PUT` of a token are 405. A pipeline that needs one more action gets a
  NEW token — tokens are cheap, audit is not;
- the list is in the token's read model and in the `token.create` audit row; recording a change is NOT an
  audit event (the row itself names `token:<name>` for as long as it exists);
- `project:manage` in a token's list grants the token NOTHING: the project member endpoints
  (`/api/v1/projects/{id}/members`, iter-0206) refuse every machine principal — `cbx_` tokens and
  client-credentials JWTs — with 403, so a leaked token can never grant a person lasting access. The chip
  stays in the form only because the allow-list is validated against the server's action catalogue.

A stolen CI token can record fake changes and ask the gate — nothing else. A fake change blocks nothing
and pages nobody: the timeline is a record, not a control; every row names the token; rate limits cap it.

### A pipeline reports out of order

`409 phase_order` ("succeeded already recorded", or `started` after a terminal) is the PIPELINE's bug, not
cerbix's: the domain owns the order — `started`, then exactly one of `succeeded`, `failed`, `cancelled`; a
terminal alone is accepted (many pipelines can only report the end). Typical causes: two jobs of one run
both reporting a terminal (the second is the 409 — and under a race the per-identity advisory lock
guarantees exactly one lands); a re-run reusing the previous run's `external-id` (use the new run id —
the external id is the change's identity at the source, case-sensitive by design); a retry with a CHANGED
body (`ref` edited between attempts → 409 `phase_exists` naming the field; an identical retry is a 200
replay and never an error). `400 occurred_at_before_start` means the terminal's `--at` precedes the
recorded `started`; `400 occurred_at_out_of_bounds` means `--at` is more than `change.max_past` behind or
`change.max_future` ahead of the server clock (defaults 24 h and 5 min) — check the runner's clock, or
drop `--at` and let it default to the invocation instant. The CLI prints every refusal verbatim on stderr
and exits 2; the pipeline should fail the step and fix itself, not retry.
`cerbix_change_record_rejected_total{reason="phase_order"}` rising is the fleet-level view of the same
thing.

### Reading a comparison: `pending` is not `withheld`

`GET …/changes/compare?source&external_id&horizon` states each side as exactly one of three shapes, and
the difference between the last two matters to an operator:

| Side shape | Meaning | What to do |
|---|---|---|
| a figure (`availability`, `good_seconds`, `bad_seconds`, `unknown_seconds`, `excluded_seconds`, `buckets`) | the sum of the SEALED canonical buckets of that side — the reliability page's own arithmetic for the same range and snapshot; `delta` (after − before, availability points) is present only when BOTH sides are figures | read it. Across time it follows the page's own corrections (repair, reconciliation, definition history) — the contract is parity with the series, not byte stability |
| `{pending: true, sealed_through}` | the side's end exceeds `sealed_through`: the facts are not yet SEALED — not undecidable. `after` is pending while `T + h > sealed_through`; `before` too while `T` itself is past the seal — a change reported minutes ago has exactly this shape (D-0211). Never a partial figure | wait for the seal (a healthy materializer sits 2–3 minutes behind) and ask again once `sealed_through` passes the side's end. If `sealed_through` is not moving, the FR-021 section above owns the fault (a stalled leader, a wedged range) — not this route |
| `{withheld: <reason>, detail?}` | the reliability page would NOT show a number for that range and neither does this: `definition_changed` (a revision or epoch boundary inside the side), `undecidable` (the page's own withholding, the same reason string in `detail`), `no_facts` (no sealed bucket in the range) | this resolves only if the underlying condition does — a different horizon may avoid a boundary; `no_facts` on a young service usually means the range predates its facts. Never read a withheld side as zero |

404 `no_terminal_phase` is a group with only `started` — no before/after until the pipeline reports the
end. `horizon` is one of `15m`, `1h`, `6h`, `24h` (400 `horizon_invalid` otherwise; default `1h`).

### The correlation note and the incident

At a service auto-incident's `opened` delivery the outbox worker links the changes whose latest phase
known at that instant lies within `change.correlation_window` (default 60 min) before the open — on the
incident's own service and on the services the impact graph marks `probable_root` — and appends ONE
system note beside `⚡ Context:`: `🚀 Changes: <n> preceded this incident — <kind ref by source, −<lag>>;
…`, naming at most `change.correlation_note_max` (default 5) and counting the rest. "Preceded" is the
whole claim: cerbix does not know that the deploy caused anything. A change recorded AFTER the open is not
back-linked and a later `resolved` does not recompute; a terminal phase reported after the open rewrites
neither the link nor the note (the group's live phases are shown beside the anchored one). If the
correlation fails or is slow, the incident opens and resolves exactly as before — the error is logged and
counted, and nothing else changes.

### Retention and the identity lock

`change.retention_days` (default 400 — a year and a month, so a quarterly review still has its history)
removes WHOLE change groups whose latest phase is older than the bound, on the scheduler leader's daily
cadence: each statement selects at most `change.retention_groups_per_batch` group keys (default 250) in
`(latest_occurred_at, service_id, source, external_id)` order, takes for each the SAME per-identity
advisory lock `RecordChangePhase` takes, re-evaluates the age under the lock and deletes every phase row
of the keys still old in one transaction — `incident_changes` rows cascade; a group whose `started` is old
but whose terminal is young is not selected. Two consequences worth knowing: the purge WAITS on a held
identity lock, bounded by the maintain pass's context (a cancelled batch rolls back and deletes nothing);
and it holds up to `retention_groups_per_batch` advisory locks per transaction — one lock-table slot each,
out of the shared table sized `max_locks_per_transaction × (max_connections + max_prepared_transactions)`
— which is why the key's ceiling stays at 2 500: size the lock table before raising it anywhere near
that. Capacity: a hundred services each deploying ten times a day with two phases is ~2 000 rows a day,
~7·10⁵ a year — a plain table with two indexes; `cerbix_changes_retained` is the row count. Deleting a
service cascades its changes and links; the incident's `🚀 Changes:` note remains as text.

### Metrics and suggested alerts

Six families (`internal/metrics/change.go`), every label set CLOSED — no service, source or external
identity is ever a label; a recorder handed a value outside its set records nothing.

| Metric (type) | Labels | Meaning |
|---|---|---|
| `cerbix_changes_recorded_total` (counter) | `kind`, `phase`, `outcome`: `recorded` \| `replayed` | Accepted records; an identical replay is counted apart. |
| `cerbix_change_record_rejected_total` (counter) | `reason`: the 400/409 codes \| `body_invalid` \| `process_inflight` \| `principal_inflight` \| `process_rate` \| `principal_rate` | Records refused, by the closed code they were refused with (D-0212: the 429s are counted, or the shed load would be invisible). |
| `cerbix_change_correlations_total` (counter) | `role`: `own_service` \| `upstream` | Links inserted at incident open. |
| `cerbix_change_correlation_errors_total` (counter) | — | Correlations that failed; the incident's delivery proceeded (fail-open). |
| `cerbix_change_compare_total` (counter) | `outcome`: `figure` \| `withheld` \| `pending` | Comparisons served, by the result's shape (`figure` = both sides figures; `pending` = a side not yet sealed; `withheld` = a side withheld for any other reason). |
| `cerbix_changes_retained` (gauge) | — | Rows of `service_changes`, sampled by the leader once per retention pass; cleared on leadership loss — pair any threshold with `absent()`. |

| Alert | Severity | Meaning / what to do |
|---|---|---|
| `cerbix_change_correlation_errors_total > 0 for 15m` (`increase(…[15m]) > 0`) | warn | Correlation is failing at incident open — incidents still open and resolve (fail-open), but their `🚀 Changes:` notes and links are missing. Read the outbox worker's log for the store error; the `⚡ Context:` note on the same incidents tells you whether the delivery itself is healthy. |
| `cerbix_change_record_rejected_total{reason="phase_order"}` rising (`increase(…[1h]) > 0`) | inform | A pipeline reports out of order (the section above). Not cerbix's fault and not an outage: find the pipeline from its own logs — the metric carries no source label by design. |
| `rate(cerbix_change_record_rejected_total{reason=~"process_.*\|principal_.*"}[5m]) > 0` sustained for 15m | ticket | A pipeline is looping into the limiter (the CLI never retries a 429 by itself, so this is a wrapper or a fleet). `principal_*` names one token's loop; `process_*` means the replica's whole budget is spent — read `change.record_rate_process_per_minute` and §5a's capacity note before raising anything. |

### The `change.*` keys

All ten are validated at configuration load; a value outside its range refuses to start, naming the key
and the range (`internal/config/config.go`; the example block in `docker/config.example.yaml`).

| Key (`change.*`) | Default | Range | Meaning |
|---|---|---|---|
| `record_rate_process_per_minute` | 300 | 10..3000 | token bucket, process-wide, for `POST …/changes`; drained → 429 `process_rate` |
| `record_rate_principal_per_minute` | 30 | 1..600 | token bucket per principal (user id or token id); drained → 429 `principal_rate` |
| `record_inflight_process` | 32 | 1..256 | in-flight permits for record; the (n+1)th is 429 `process_inflight` before any bucket is debited |
| `read_inflight_process` | 64 | 1..512 | in-flight permits for the timeline, comparison and incident-changes reads (reads take no rate token) |
| `max_past` | 24h | 1h..168h | `occurred_at` may lag the server clock by at most this (400 `occurred_at_out_of_bounds`) |
| `max_future` | 5m | 0s..1h | `occurred_at` may lead the server clock by at most this |
| `correlation_window` | 60m | 5m..24h | preceding-change window at incident open |
| `correlation_note_max` | 5 | 1..20 | entries named in the `🚀 Changes:` note; the rest are counted |
| `retention_days` | 400 | 30..1460 | age bound on change groups, judged by the group's LATEST phase |
| `retention_groups_per_batch` | 250 | 10..2500 | group keys selected per retention statement (≤ 4 rows each; one advisory lock each) |

## Who wrote this incident? (FR-026 / NFR-021)

Since iter-0168 every incident write made by a PRINCIPAL leaves a row in the organization's audit log,
written by the same transaction as the change. "Who changed this monitor" is answered the same way since
FR-026 §10: a monitor created, edited or deleted through the API or the SPA leaves a `monitor.*` row;
one applied from a bundle does not — the bundle is its record. To answer "who resolved this incident", open
**Organization → Audit** (or `GET /api/v1/organizations/{orgID}/audit`) and read the five incident
actions:

| Action | Written by | Target |
| --- | --- | --- |
| `incident.create` | the manual create, and the Alertmanager receiver's open | `incident <id> · <anchor> · impact=<i> · source=<s>` |
| `incident.status` | any update that MOVES the status, the receiver's resolve included | `incident <id> · <from> → <to>` |
| `incident.note` | a timeline note that changes nothing | `incident <id> · note` |
| `incident.acknowledge` | the first acknowledgement only | `incident <id> · acknowledged` |
| `monitor.create` | a monitor created through the API or the SPA (FR-026 §10) | `monitor <id> · <slug> · <type> · region=<r>`, plus `· cleanup=none acknowledged` for a canary that declared it |
| `monitor.update` | any edit through the API or the SPA, pausing and resuming included | `monitor <id> · <slug> · updated`, plus `· enabled true→false` (or the reverse) when the write flipped it, plus the canary clause above |
| `monitor.delete` | a delete through the API or the SPA | `monitor <id> · <slug> · <type> · region=<r> · deleted` |
| `incident.postmortem` | the postmortem upsert | `incident <id> · postmortem created\|updated` |

A row written by an API TOKEN has no `actor_user_id` — a token identity has no user row — so its label
is appended to the target as `· actor=token:<name>`. A row written by a person carries the user id, and
survives that user's deletion with a NULL actor and its text intact.

## Onboarding implementation status (FR-036 / NFR-030)

The owner approved revision-4 [`mock-onboarding.html`](design/mock-onboarding.html) and iter-0187 ships
the inline Dashboard guide. Existing installations do not open it automatically; `Get started` adds a
compact collapsible panel above the unchanged KPI, availability and monitor cards. Incomplete scopes
open automatically unless the browser stores `cerbix.onboarding.dismissed.<user>.<scope> = 1`.
Clearing site data resets that presentation preference; it never changes server resources or progress.

There is no onboarding service, progress table, endpoint, config key, readiness rule, alert or metric.
The SPA derives steps from tenant-scoped organization/project/monitor reads, persisted heartbeats and
worker-region liveness. A failed read is shown as verification failure, not as an empty tenant. For a
newly created monitor, only that selected monitor's heartbeat can complete the journey; an older
heartbeat from another monitor cannot. A first DOWN completes onboarding but remains a target failure.

Do not diagnose an absent first heartbeat as an onboarding-service failure. Worker absence is known
only when `GET /api/v1/regions` reports the selected pull monitor's region not live. Otherwise the UI
says `No result yet`, because Cerbix has no authenticated per-monitor fact proving that the scheduler
issued a run. Check the role-specific `/readyz`, scheduler logs and existing scheduler metrics. Push
tokens remain on monitor detail only; onboarding never stores or repeats them.

**What is NOT here, by decision.** A MACHINE write leaves no audit row: the monitor and service
auto-incidents and their auto-resolves, the `⚡ Context:` note, both `⏸ Suppressed:` notes, the
`🚀 Changes:` note and the `🕸 Impact:` links. That is not a gap — their record is the incident's OWN
TIMELINE, which names `system` as the author and is the document to read for them. Auditing them would
bury a tenant's log under a flapping service's heartbeat, the same reasoning that keeps gate DECISIONS
out of `audit_logs` while gate policy and override mutations stay in it.

**Also not here:** what was WRITTEN. No note body, postmortem body or alert annotation ever reaches an
audit row — the trail says what happened, and the incident's timeline holds the text.

Two behaviours changed with this, and an operator can see both. Acknowledging an already-acknowledged
incident is now a genuine no-op: the acknowledger and the instant stay the FIRST one, the incident's
`updated_at` does not move, and no second audit row appears. And two identical Alertmanager deliveries
that arrive at the same moment now both answer HTTP 200 — one reports `opened: 1` (or `resolved: 1`)
and the other `ignored: 1` — where the loser of that race used to answer 500 while the sequential retry
one millisecond later answered 200.

## Small defects, third round (iter-0230 / D-0295)

**A request value answered 400.** Since iter-0230 an id that is not a UUID, or a text value with a NUL
character or bytes that are not UTF-8, answers `400` on every route instead of `500`. Each such refusal that
reached the database is logged at INFO as `api_request_value_refused` with the operation and the SQLSTATE (22P02 from
`string_to_uuid`, 22021 or 22P05) — never the value. A burst of them is a client sending bad input, not a
database problem; a 22P02 from any other routine is still a `500` and still worth reading.

**`webhook.toggle` rows written before iter-0230 carried the webhook's URL.** From iter-0230 the row's target
is `webhook <id> · <host>[ · project <id>] → enabled=<bool>`; before, it was the whole URL, whose path or query
is often the incoming webhook's credential. Migration 00126 (iter-0232) rewrites every such row into the new
form: the id and project of the organization's one webhook with that URL (left out when the webhook was
deleted since or the URL is shared by several), the host, and `url removed` in the host's place for a URL it
cannot read. No part of a URL's path, query or userinfo stays, and its Down restores nothing. One exception:
a row the current product wrote for a webhook whose host is a bracketed IPv6 literal with a zone
(`https://[fe80::1%25en0]/` is written as `[fe80::1%en0]`) is already in the new form and is left as written,
its zone included — a zone may hold a space, a `]` or a non-ASCII character. An older row with such a URL
gets `url removed`, as every URL the migration does not reproduce. If the URL's
credential is still live, rotate it at the receiving service — rewriting the row does not undo who has already
read it.

**RabbitMQ as a non-root user in production.** The dev and geo compose files run the broker as `999:999` with no
added capabilities (the image's `rabbitmq` user; its entrypoint used to start as root, and a root
`rabbitmq-diagnostics` healthcheck that ran before the broker wrote `.erlang.cookie` left it owned by root, after
which the broker failed with `.erlang.cookie: eacces`). `docker/docker-compose.prod.yml` is unchanged, because its
volumes are yours. Before making the same change there, check that nothing in the broker volume belongs to
another user:

```bash
docker run --rm -v <your_rabbit_volume>:/v:ro alpine find /v ! -user 999 ! -path /v/.wget-hsts
```

The command skips `.wget-hsts`: the image's base layer leaves that file (wget's HSTS cache from the image build)
owned by root, Docker copies it into a new volume, and the broker never reads or writes it.
An empty answer means the change is safe; otherwise `chown -R 999:999` the listed paths with the broker stopped,
then set `user: "999:999"` on the `rabbitmq` service and drop `*dataCaps` from its `<<:` merge list, as the
dev compose file does.

## Small defects, fourth round (iter-0232 / D-0297)

**A scheduler leader that stops logs no failure.** A step of the leader that its own stop interrupts — a
shutdown, a deploy, or the leader stepping down — writes no `*_failed` line, counts no error, reports no
canary shortage, and the leadership check writes no `scheduler_leadership_lost reason=check_failed`. The next
leader does the work again. A step that runs out of its OWN time limit is still a failure and is logged as
before; `deadman_result_failed` (ERROR) now appears when its 30 s limit expires, where it was silent. So a
scheduler `*_failed` line is no longer deploy noise: read it. A stop no longer loses a claimed quota warning
either: a warning nobody had received is given back (`phone_quota_warning_released`) and sent by the next
leader, one already partly sent is finished; `phone_quota_warning_not_sent` now means a send that failed while
the leader lived, or a give-back that failed.

**The quota warning lines carry `threshold_percent`.** `phone_quota_warning_sent` and
`phone_quota_warning_not_sent` named the warning's threshold (80 or 100) `level`, the key slog writes the
record's own level under, so each line had two `level` keys. The attribute is now `threshold_percent`; a log
query or alert that read the threshold from `level` must read `threshold_percent`.

**A stop no longer loses an automatic incident.** A monitor's automatic incident is opened (or resolved) right
after its DOWN (or UP) commits. A process that stopped or crashed in between — a deploy, the scheduler leader
stepping down during a push monitor's dead-man DOWN, an HTTP client leaving during a push — or a database
failure there left the outage with no incident, or the recovered monitor with its incident open, for good.
Migration 00127 records each such transition's owed incident work on the monitor in the transition's own
transaction (`monitors.incident_due_seq`, `incident_due_at`; none for a DOWN that begins in maintenance), and
the scheduler leader, every 30 s, does the work still owed two minutes after its transition — opening the
incident ("Automatically opened: the monitor is failing its checks.") or resolving it — unless the monitor has
changed state since or an automatic incident already covers that outage, which a person may have resolved
meanwhile. Each pass claims up to 100 owed transitions, oldest first, skipping any monitor whose row a
transition holds at that moment, and tries each once; a claimed one that could not be done is due again two
minutes later (`incident_due_at` is set to the claim's time), so transitions whose incident cannot be opened
never hold up the ones behind them. Every action — the leader's repair and the live one right after a
transition alike — is judged under the monitor's row lock in the transaction that writes the incident, and the
owed record is cleared in that same transaction: an action for a transition the monitor has moved on from
writes nothing, so a late action never opens an incident on a monitor that is up again, never resolves a newer
outage's incident, and never opens a second one after a person resolved the first. An incident a person
resolved first is work done, not a failure. Every origin of a transition reconciles at once — scheduled
results, push, the dead-man pass and a canary shortage; a shortage's opening reads `Automatically opened:
dispatch: <reason>` (for example `no_capable_runner`). Log lines: `incident_reconciles_repaired` (INFO, count)
when it did any; `incident_reconcile_repair_failed` (ERROR) when it could not claim the owed work;
`incident_due_settle_failed` (ERROR) when a transition's record could not be cleared (the next repair clears
it). A reconcile that a stop interrupts now logs nothing (`transition_get_monitor_failed`,
`auto_incident_open_failed`, `find_open_auto_incident_failed`, `auto_incident_resolve_failed` are failures only
while the process lives). To see what is owed: `SELECT id, incident_due_seq, incident_due_at FROM monitors
WHERE incident_due_seq IS NOT NULL ORDER BY incident_due_at`. Versions may be mixed across 00127: an older
binary neither writes nor reads the two columns, and only its own transitions go unrepaired.

**`outbox_delivered`'s `attempt` is the attempt that delivered.** It used to say one more than the event's
`attempts` (an event delivered at its first try logged `attempt=2`); it now matches `outbox_delivery_retry`,
`outbox_dead` and the row.

**"Test connection" answers 502 with its cause.** The body is one of:
- `the test was not answered: no worker responded in region "<r>"` (AMQP, nothing answered in time),
  `… no worker queue for region "<r>" (AMQP <code> <text>)` (the broker returned it: no queue for the region) or
  `… no agent responded in region "<r>"` (pull) — start a worker or agent in that region;
- `credential test rejected: <reason>` — the monitor's secret could not be prepared for the region;
- `probe_error: <reason>` — the region's executor refused the job;
- `the test could not be dispatched to region "<r>"; the result is unknown` — the server's own failure (the
  broker, the pull queue, the database). Its error is logged as `test_connection_failed` (WARN; keys `user_id`,
  `region`, `error`); read it there, it is never in the answer.

**A malformed id answers 400, on every route.** A UUID is one form everywhere: 32 hex digits in the hyphenated
8-4-4-4-12 grouping, either case — no other spelling (no hyphens, braces, other groupings) is an id. An id that is
not a UUID — in the path, a UUID query parameter or a UUID field of the body — answers `400 {"error":"an id in the request is not a UUID"}`, and one with a NUL
character or bytes that are not UTF-8 `400 {"error":"a text value contains a NUL character or is not valid
UTF-8"}`, whoever asks: a path id is checked right after authentication, before rights and existence. So a
burst of 400s from a client that used to get 404 (the incident, channel, membership and organization routes)
or 403 (an admin-only route asked by someone else) is the same mistake, answered differently; an unknown
well-formed id is still the route's 404, and `/api/v1/incidents/by-ref/{ref}` is unchanged. A global admin's
create of a project, token or webhook under an organization that does not exist answers 404 (it was 500), and
so does every other `/api/v1/organizations/{orgID}/…` request of a global admin or a member for an organization
that does not exist. A body's ids are checked before the request changes anything, so a refused request leaves no
row and no audit record behind; an agent's results are not published when one of their ids or `ack` tokens is
malformed. A push token, or any other path value that is not an id, with a NUL character or bytes that are not
UTF-8 answers the NUL sentence. The telephony provider callbacks are not held to the rule.

**`managed_by_file` on every route.** Retire, reactivate and convert-to-service of a file-managed monitor answer
`409 {"error":"managed_by_file","management":{…}}`, as its edit and delete do, and a refused edit changes nothing,
its dependencies included; deleting a UI monitor that a file-managed service declares answers `409
{"error":"managed_by_file","management":{…,"via":"service"}}` (it was a 500), where `management` is that service's
provider, uid and bundle path. Change a file-managed monitor in its bundle; to delete a monitor a file-managed
service declares, take it out of the declaration in the bundle `management.path` names first.

**A maintenance preview that timed out.** `POST …/maintenance/preview` answers `503 {"error":"the preview timed
out; try again"}` and logs `maintenance_preview_timed_out` (WARN; keys `op`, `error`) when its time budget ran
out before it could answer anything: the project's service-membership lock held by another writer, or the reads
before the first service too slow. Nothing changed; the request can be repeated. A steady stream of them is a
slow database or a long-held membership lock — read `error` (a statement or lock timeout, or the slice budget)
and the database's locks. A budget spent inside one service's projection is not this line: that service is
reported with `reason: wall_budget` in the 200.

**Two creates of one name at once** both succeed: the second takes the next free slug instead of failing on the
unique index, and a create that keeps losing that race takes, on its last attempt, the slug with its own id. A
bundle's explicit slug is not moved; one that another monitor of the project already holds is refused by name,
`slug_taken` (§ Monitoring as Code file providers).

**A composite whose children's statuses cannot be read** is down with `composite evaluation failed: the child
monitors' statuses could not be read`, and the process logs `composite_child_statuses_unreadable` (WARN; keys
`children`, the number of children, and `error`). A stored child that is not a well-formed id no longer fails
the read: it counts as a missing child, so the composite does not see it up.

**Refusals carry no `store: ` text.** A 4xx body is a fixed sentence plus values; a client or a log search that
matched `store: …` in an answer must match the sentence. `page_configuration_stale: ` is kept.

**An agent token revoked twice** writes one `agenttoken.revoke` row; the second revoke answers 204 and changes
nothing.

**Answers that changed in iter-0232's third round.** A list is `[]`, never `null`. Unlinking a channel that is not
linked to the monitor answers `404 not found` (it was 204), as every other delete of something that is not there.
A maintenance preview, a release-gate decision or a lifecycle write whose transaction start ran out of its own time
limit is a budget refusal — 503 for the preview and the gate decision, where it was 500.

**A mail the server accepted counts as sent.** For every mail cerbix sends — an email channel's alert, a status-page
subscription mail, a password reset, a quota warning — a message the server answered 250 to is sent, even if the
session then breaks before QUIT; it used to count as failed, and the outbox sent it again. A send whose answer
never came after the whole message was written may have been delivered; the quota warnings do not send it again.
A cancelled send (a shutdown) ends at once and says which of these it was.

**A result whose text PostgreSQL cannot hold.** The results consumer keeps a result whose `msg` or
`probe_error.reason` holds a NUL character or bytes that are not UTF-8, whatever its transport — an agent's
(`POST /api/v1/agent/results`), an AMQP worker's or the in-process prober's: each such byte run is replaced by
U+FFFD before the result is stored (before, the result was lost, `record_result_failed`; since round 4 an agent's
was cleaned at the door only, and a worker's was still lost). The agent door publishes the text as sent. A result
whose `canary_run_key` holds one cannot have come from the scheduler and is dropped alone, by one rule: at the agent
door, one `agent_result_dropped` (WARN; keys `reason=unstorable_canary_run_key`, `monitor_id`, `region`) — the
batch's other results are taken, its `ack` is acknowledged whole, and the answer is 200 with `accepted` the number
of results taken; for any other transport, in the consumer, one `result_dropped` (WARN; keys
`reason=unstorable_canary_run_key`, `monitor_id` — the consumer cannot tell the transport); either way one count of
`cerbix_result_rejected_total{reason="unstorable_canary_run_key"}`, never two for one result. A steady rate of that
reason is an executor sending run keys the server never issued — for `agent_result_dropped` read the agent's
version and region, for `result_dropped` the workers'. The other reasons of `cerbix_result_rejected_total`
(`missing_timestamp`, `stale_revision`, `missing_revision`) are the ingest consumer's, unchanged.

**A probe error whose reason cerbix does not know** is recorded with the reason `unknown`: the consumer logs one
`probe_error_reason_unknown` (WARN; keys `monitor_id`, `sent_reason` — the reason as sent, made storable and cut to
64 bytes), then records it as every probe error (`executor_probe_error … reason=unknown`,
`cerbix_executor_probe_error_total{reason="unknown"}`), and the monitor page shows `unknown`. No executor of this
release sends such a reason, so a steady rate is an executor of another version — compare the workers' and agents'
versions with the server's. `unknown` is not a decryption failure and is not in `CerbixCredentialEnvelopeFailures`'
reasons (before, the diagnostic was lost with `record_probe_error_failed` at ERROR).

**An agent's backfill.** `POST /api/v1/agent/backfill` takes each result as `/results` does: the text made
storable, a result with a run key that cannot be held dropped alone with the same `agent_result_dropped` and count,
and counted in the answer's `skipped` (`inserted + skipped = received`); one bad message no longer refuses the
whole batch. A result whose monitor is now in another region than the agent's (moved while the agent held its
results) is skipped alone since iter-0232's sixth round: the server logs one `agent_result_dropped` (WARN; keys
`reason=foreign_region`, `monitor_id`, `region` — the agent's — and `monitor_region`, where the monitor is now),
counts it under `cerbix_result_rejected_total{reason="foreign_region"}` and in `skipped`, and stores the rest; a batch
of only such results answers 200 with `inserted` 0. (`POST /api/v1/agent/results` still answers 403 for the whole
batch, naming its first such result; the agent then buffers the batch and backfills it.) A batch with skipped results
also logs the batch's one `agent_backfill_skipped` (WARN; `skipped`, `received`), so a moved monitor shows as two WARN
lines per backfill. A result of a monitor deleted meanwhile is skipped with `agent_backfill_skipped` only. An agent
drops a batch the server refused for its content — every 4xx but 401, 403, 408 and 429 — with one
`agent_backfill_refused` (ERROR, on the agent; keys `count`, the results dropped, `status`, the server's status, and
`error`, the server's sentence cut to 256 bytes; no result content) instead of re-sending it on every flush until its
buffer overflows; a 401, 403, 408, 429, a 5xx, a network failure or any other answer that is not 200 keeps the batch
and logs `agent_backfill_failed` (WARN, naming the status) as before. An `agent_backfill_refused` means those results
are lost: read the status and the sentence. A steady `agent_result_dropped reason=foreign_region` for one monitor is an
agent of its old region that still holds its results: it ends once that agent's buffer has flushed.

**Answers that changed in iter-0232's fourth round.** An id a route needs, and every element of a list of ids,
is never empty: `""` there answers `400 {"error":"an id in the request is not a UUID"}` before anything is read,
published or written (an empty escalation target, on-call participant or override channel answered sentences of
their own before). Every id is turned to lower case where it enters, so one id in two cases is one entity, and an
id is answered and stored in lower case. A composite's `config.children` is a list of ids under the same rule. A
sign-in or reset request whose email holds a NUL character answers 400 before the account is looked up, with no
ERROR line (it was 500 and `local_credential_lookup_failed`, or 200 and `reset_lookup_failed`). An Alertmanager
batch with such a text anywhere answers 400 and acts on no alert. A dependency edit racing the deletion of a
parent answers 400 `dependencies must be other monitors of the same project`, never 500: a monitor deletion now
takes the project's dependency-graph lock, so deletions and dependency edits of one project run one after the
other. A monitor create takes `notification_channel_ids` and writes the monitor, its dependencies and its channel
links in one transaction; a refused create writes nothing, no audit record included. A reconcile of a monitor
deleted meanwhile no longer logs `transition_get_monitor_failed`.

**Answers that changed in iter-0232's fifth round.** `POST /api/v1/projects/{projectID}/monitor-sets` creates a
multi-region set — its members and their quorum composite — in one transaction, whole or not at all; the audit log
gets one `monitor.create` row per monitor, and a refused set writes none (a `400` names the refused monitor in
`member`: its index, or `composite`). A monitor create, single or in a set, whose project or organization is deleted
while it runs answers `404 not found` (it was a 500 with a foreign-key error in the log); a create chosen as a
deadlock victim runs again, up to three times. Every text of a monitor's create, set or edit with a NUL character
or bytes that are not UTF-8 answers the NUL sentence before anything else. `""` in an optional id is the field left
out on every route. `/auth/login` with a `redirect` that is not valid UTF-8 goes to `/`, and `/auth/callback`
answers 400 for a `state`, `code` or `error` holding such a value, so neither writes `auth_flow_create_failed` or
`auth_flow_take_failed` for a request value any more; `GET /api/v1/search?q` and `GET /api/v1/admin/users?q` answer
400 for one. A check result waiting for the monitor's row lock judges maintenance once it holds it, and an
escalation step pages whoever is on call — overrides included — at the instant the step is judged. Every change that
locks several monitors takes them in one order, so a dependency edit, a deletion, a create or a set's create, a secret's
rotation or rename, a conversion, a service declaration and a file provider's apply no longer end in a deadlock
answered 500; a conversion whose composite's children an edit keeps changing answers `409 the composite's children
changed while it was being converted; try again` after three runs, with nothing written — repeat it once the edits
have stopped.

**Answers that changed in iter-0232's sixth round.** A request whose own user is deleted while it runs answers
`401 {"error":"unauthorized"}` — the answer that person's next request gets — and the server logs
`api_actor_deleted_meanwhile` (INFO; key `op`), not `api_error`: the write's foreign key on its actor refused it and
nothing of it was kept. The same person's phone reply or keypress gets the "no longer allowed" answer, and a sign-in
of such a person (local or OIDC) answers 401. A row deleted while a request writes a reference to it is the route's
refusal, never a 500: a component whose monitor or service is being deleted, a successor, an SLA target, a change
record, an incident, a monitor's escalation policy, a service declaration naming a monitor that is not the project's
(`400 monitor_not_in_project`); `api_error` lines with `23503` for these are gone. A status page's render and its
incident history read the time from the database (`SELECT clock_timestamp()`, once per request), the clock that
wrote every `resolved_at`: an API host whose clock is behind the database's no longer hides an incident resolved in
that gap; a failed read of that clock answers 500 and logs `api_error op=database_now`, which, like any failed read,
means the database did not answer. Deleting a service, or a paging-policy change that ends its paging, writes an
`incident.status` row naming the person for the automatic incident it resolves, and the service and maintenance rows
(`service.deleted`, `service.declaration_put`, `maintenance.window_archived`, `service.maintenance_mutated`,
`service.member_retired`) name who acted; an audit query that took a NULL `actor_user_id` on those rows for "the
system" must read `via_token` and the actor. `decision_id`, `fallback_channel_id` and `recipient_user_id` of white
space answer `400 an id in the request is not a UUID`. A monitor test with a NUL character in its settings answers
400 before it is sent to a prober. The renotify reminders, the escalation pass, the live service evaluation, an
incident's correlation and the burn-rate evaluation take their rows in one order (`internal/store/lock_order.go`), so
none of them ends in a deadlock (`40P01`) with another or with a monitor's writers; the passes that run over every
tenant (burn, renotify, escalation) take the tenants first, so deleting a monitor, a project or an organization while
one of them runs no longer ends either side in a deadlock.

**Answers that changed in iter-0232's seventh round.** A request whose transaction PostgreSQL ended to break a
deadlock (`40P01`) answers `503 {"error":"the request conflicted with another one; try again"}` with `Retry-After:
1` and logs `api_deadlock` (WARN; key `op`); a write whose referenced record another request deleted meanwhile
(`23503`) answers `409 {"error":"a record the request refers to was deleted meanwhile; try again"}` and logs
`api_reference_gone` (WARN; keys `op`, `constraint`, the constraint's name). Both hold on every route, the sign-in
doors (where `op` is the old ERROR line's name without `_failed`) and the telephony callbacks (an empty
`<Response/>`, no more `telephony_inbound_failed` for them); nothing of the request was kept, so a client can send it
again. Neither line is a fault of cerbix: a steady rate of `api_deadlock` for one `op` is two kinds of writes that keep
meeting — report it with the `op`; `api_reference_gone` is a race with a deletion. A row deleted after a request was
let in answers `404 not found` instead of 500 on the doors that act on it, and a person deleted meanwhile `401
unauthorized` (their session's cookie is cleared); a sign-in of such a person between its reads is 401 too. Every
audited action writes its audit row in its own transaction: the action and its row are kept together or not at all,
a person deleted while their action runs gets 401 and the action does not happen, and `audit_record_failed` is no
longer logged. A password reset requested for an account deleted meanwhile logs `reset_user_deleted_meanwhile`
(INFO; key `user_id`), not `reset_token_store_failed`, which now means a real failure. Adding an organization member
answers 500 for a server failure (`api_error`), 400 `could not create membership` only for a refusal of the grant.
A maintenance window whose monitor is deleted while it is created is refused (`400 monitor does not belong to this
project`; it was created over the deleted monitor). Every change that locks several services takes them in id order
(`internal/store/lock_order.go`, "Rows of services"), so service writes, evaluations, check results, suppressions and
the deletions of a policy, a rotation, a project or an organization no longer deadlock with each other; a suppression
whose owner service was deleted meanwhile names only the owners left, and with none left the alert is delivered and
`suppression_record_failed` logged.

**Answers that changed in iter-0232's eighth round.** The doors that answer a store error themselves log a deadlock
as `api_deadlock` and a record deleted meanwhile as `api_reference_gone` (WARN, as above, with none of the database's
text), no longer an ERROR line with it: the sign-out (`op=session_delete`), the reset request (`op=reset_lookup`,
`op=reset_token_store`), the first-administrator grant of an SSO sign-in (`op=bootstrap_admin`) and the push
(`op=record_push_result`). Their `*_failed` ERROR lines (`session_delete_failed`, `reset_lookup_failed`,
`reset_token_store_failed`, `bootstrap_admin_failed`, `record_push_result_failed`) now mean a real failure. `POST
/auth/logout` whose delete lost a deadlock answers `503` with `Retry-After: 1` and keeps the cookie — the session is
still valid, and the person signs out again; any other failure still answers 200 and clears the cookie. A
first-administrator grant that met a conflict is skipped, the sign-in goes on without it, and the next sign-in tries
again. `GET /auth/login` and `/auth/callback` answer the deadlock's 503 and the deleted record's 409 as
`text/plain`, the sentence alone, like their other refusals. Two administrators deleting each other no longer
deadlock: the second finds its own account gone and answers 401. The deletion of an escalation policy or an on-call
rotation takes the monitors and services that name it before its own row (`internal/store/lock_order.go`, "Rows of
escalation policies and on-call rotations"), so it no longer deadlocks with a push or scheduled result, a file
provider's apply or a monitor's edit; when a row that came to name it meanwhile is held, it tries again, up to five
times, and then answers 500 with `api_error` naming `55P03` — send the deletion again.

**Migration 00126** rewrites the `webhook.toggle` rows written before iter-0230 (§ Small defects, third round).
**Migration 00127** adds `monitors.incident_due_seq` and `incident_due_at` (above, "A stop no longer loses an
automatic incident"); an older binary runs on the new schema unchanged, so a rollback of iter-0232 needs no
Down. If its Down is run (`DELETE FROM goose_db_version WHERE version_id = 128;`, which is the Down of the Go migration
00128 and changes nothing else, then `goose -dir internal/store/migrations postgres "<dsn>" down-to 126`, from a
checkout of this release — `cerbix migrate` only applies Ups), it runs only after every new process with a database DSN has been replaced by an
older one: a new process writes the two columns in every transition's transaction, so after the Down each
transition it records fails, and its leader's repair fails every 30 s.
**Migration 00128** rewrites every stored composite monitor's `config.children` to the form the API stores — each
child trimmed, in lower case, named once where first named, empty elements dropped — so a child stored before
iter-0232 in upper case or twice is one vote of the composite; only composites are read, and a row already in that
form is not rewritten. A composite in mode `quorum` whose quorum is an integer above the number N of distinct
children left is given the quorum N when N is at least 1, so it goes down when all of them are down and a PATCH
without `config` or a conversion to a service is no longer refused for the quorum; a quorum that is not an integer,
or none, is not changed. A composite with no child left (N = 0) is paused, whatever its mode and quorum: `enabled`
false, its run expectation removed, and its `config` keeps only what the collapse changed.

A composite whose `enabled`, quorum or votes the migration changed is written as a PATCH of it is written: a new
execution revision (a result of the older revision still in flight is refused as stale), its row in the revision
timeline, its run expectation set to that revision (or removed, when paused), and a new evaluation epoch for every
service whose reliability inputs name it — one epoch per service, describing every composite of it the migration
changed. The votes changed when a quorum composite named a child twice (each element was a vote); in mode `all` or
`any`, and wherever only the letter case or white space changed, the migration writes the new spelling and nothing
else — no revision, no epoch. A later edit of such a monitor opens the epoch of the new spelling then. The migration
writes no audit record. Its expected-run windows are bounded by the instance's `ledger` settings, as a PATCH's
are. Unlike a PATCH it has no cap on the services: a composite named by more than 25 services gets an epoch in each,
all of them at one boundary, and the upgrade does not stop on it. Its statements are its own, written for the schema
of version 128 and frozen there (iter-0232 round 8), so a database still at version 127 can be upgraded with this
release or any later one. A second run of it changes nothing. It is a Go migration in the binary (`internal/store/migration00128.go`), not
a file of `internal/store/migrations`: see the FR-049 rollback for its Down. Such paused composites are found with:

```sql
SELECT m.id, o.slug AS organization, p.slug AS project, m.name, m.config
  FROM monitors m
  JOIN projects p ON p.id = m.project_id
  JOIN organizations o ON o.id = p.org_id
 WHERE m.type = 'composite' AND NOT m.enabled
   AND coalesce(m.config->>'children', '') = '';
```

Each is put right by a PATCH of `/api/v1/monitors/{id}` with a `config` that names its children (and
`"enabled": true` to run it again), or deleted; a PATCH without `config` is refused, because a composite needs at least
one child. An older binary reads the rewritten form unchanged; the Down is a no-op and restores nothing — neither the
old quorum, `enabled`, the revision nor the epochs. Rolling back FR-049 still migrates down to version 124, which now
reverts 00128, 00127, 00126 and 00125 (§ the FR-049 rollback).
