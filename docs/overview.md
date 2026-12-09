# cerbix — overview: binary, architecture, stack, deployment

Self-hosted, multi-tenant service reliability platform (D-0174): organization → project →
service, with monitors beside services as the checks that feed them. A Service declares what
its reliability MEANS in versioned definitions; cerbix measures that from its own checks and
drives the response. A monitor carries an optional `description` — at most 200 characters, shown
under its name on the monitor list, on its dashboard panel and on its own page — because a name
alone rarely tells a colleague what the check is FOR (FR-030). A single Go binary runs in different roles,
scales horizontally via RabbitMQ, stores data in Postgres (+TimescaleDB),
authenticates via OIDC (Keycloak) and/or local passwords, and serves an SPA (Vue 3).

The document has two parts:
1. **Binary, architecture, stack, and rationale.**
2. **Map of the preferred deployment.**

---

# Part 1 — Binary, architecture, stack

## 1.1 Commands of the `cerbix` binary

A single binary; behavior is selected by subcommand and flags.

| Command | Purpose | Flags |
|---|---|---|
| `cerbix serve` | Start the operational server in the selected role. | `--config <path>` (required), `--role all\|api\|scheduler\|worker\|agent` (default `all`), `--region <name>` (worker/agent pool, default `core`) |
| `cerbix migrate` | Apply DB migrations (goose, embedded) and exit. | `--config <path>` (required; needs `database.dsn`) |
| `cerbix reencrypt` | Re-encrypt all at-rest secrets under the current primary key (after key rotation), the telephony secrets, every project's own telephony block and every stored phone number included, and recompute the numbers' keyed hashes; exit `0` everything re-encrypted, `1` failure, `2` usage, `3` completed but a phone number was skipped — keep the previous key and run again. | `--config <path>` (required; needs `security.encryption_key` and `database.dsn`) |
| `cerbix adopt-fact-month` | Adopt one retained service-fact month from the DEFAULT partition through the copy-authoritative operator path. | `--config <path>`, `--month YYYY-MM` (required), `--timeout 10m`; no dry-run or confirmation; maintenance-window operation |
| `cerbix enqueue-service-repair` | Queue a durable audited admin repair; the scheduler leader performs the later recomputation. | `--config <path>`, `--project <id>`, `--service <id>`, `--from RFC3339`, `--to RFC3339` (all required) |
| `cerbix gate check` | Ask the reliability gate (FR-024) whether the error budget allows a release; the exit code follows `action` — `0` ALLOW/WARN, `2` BLOCK, `4` NOT_CONFIGURED, `1` transport/auth/429. | `--project <id>`, `--service <id>` (required), `--json`, `--timeout 10s`; the server is `CERBIX_URL` and the credential `CERBIX_TOKEN` (environment only, never a flag), `CERBIX_CA_FILE` adds a CA |
| `cerbix change record` | Record a change event for a service (FR-025) — a deploy, rollback or flag flip in one of its phases — so the service's facts can say what followed; exit `0` recorded or replayed, `2` refused by the contract (400/404/409, printed verbatim), `1` transport/auth/429. | `--project <id>`, `--service <id>`, `--kind deploy\|rollback\|flag`, `--phase started\|succeeded\|failed\|cancelled`, `--source <slug>`, `--external-id <id>` (required), `[--ref <label>] [--url <https url>] [--decision <id>] [--at <RFC3339>] [--json] [--timeout 10s]`; the same `CERBIX_URL` / `CERBIX_TOKEN` / `CERBIX_CA_FILE` environment contract as the gate verb, never a flag. |
| `cerbix version` | Print build info (version, commit) as JSON and exit. | — |
| `cerbix help` / `-h` / `--help` | Show the grouped command catalogue; `cerbix help <path>` and `<path> --help` show command-specific flags, defaults, environment variables, exit codes, and examples. | Help exits `0` and does not load config or contact runtime dependencies. |

Cobra owns this tree, its registered arguments, flags, and help; Viper is not used. Documented command
paths, canonical long flags, defaults, environment variables, and gate/change result exit codes remain
unchanged. Leaf commands reject previously ignored positional arguments and unsupported single-dash
shorthand clusters (including `-hh=false`, `-hfalse`, and `-config`) with usage exit `2` before config
loading or other side effects. Only `-h`, `-h=true`, and `-h=false` are supported shorthand forms;
`--help`, `--help=true`, and `--help=false` are the long equivalents. Assignments accept only exact
lowercase `true`/`false`, not pflag boolean aliases; ordinary positional and `help <path>` errors
precede help handling, while string-flag values remain literal. `version` validates positionals before
cluster/help syntax, returns exit `0` for successfully written JSON,
and returns runtime exit `1` with a `version:` diagnostic on writer failure — an intentional
compatibility delta from the native parser's silent exit `0`.

**Flags in detail:**

- `--config <path>` — path to the strict YAML config. The config is **fail-fast**: unknown keys
  and invalid values abort startup (no self-healing). Required by `serve`, `migrate`, `reencrypt`,
  `adopt-fact-month`, and `enqueue-service-repair`; remote CI/CD commands use their documented
  environment-only connection and credential contract instead.
- `--role` (only `serve`) — process role. The same binary executes different parts of
  the system; in production, roles are separate deployments scaled independently.

### `serve` roles

| Role | What it runs | Job transport | Needs DB | Needs RabbitMQ |
|---|---|---|---|---|
| `all` | Everything in one process: scheduler + worker + ingest + API/SPA + outbox. | `inproc` (channel) | yes | no |
| `api` | HTTP: REST + SSE + SPA serving; the check-result consumer (→ heartbeats/statuses/incidents); outbox delivery. | AMQP | yes | yes |
| `scheduler` | Leader scheduler (Postgres advisory lock on a lock connection of its own; fenced work on a separate work connection under an epoch fence, FR-049): publishes due jobs; rollup/retention; renotify; burn-eval; SLA reports; region-worker-alert; escalation-advance; gate-ledger partition maintenance (FR-024, on its own fenced advisory session); change-group retention (FR-025, daily, whole groups under the identity lock). | AMQP | yes | yes |
| `worker` | Prober pool: pulls jobs, executes the probe with a timeout, publishes the result. Stateless. | AMQP | no | yes |
| `agent` | HTTP pull prober for geos without a broker: pulls its region's jobs over HTTPS, probes, posts results. DB-less, broker-less. | HTTP-pull | no | no |

Every role starts an operational HTTP server with `/healthz`, `/readyz`, `/metrics` — on its one port,
or, with `server.ops_listen` set, `/readyz` and `/metrics` on that second port only (the first answers
them 404; D-0279). `/readyz` and `cerbix_ready` share one predicate, which counts the database and the
broker, and a 503 carries a reason code (`broker_unreachable`, …). `all` is for local
development (`docker compose`); the broker-backed distributed roles (`api`/`scheduler`/`worker`)
require `rabbitmq.url`; `agent` needs neither a broker nor a database.

## 1.2 Configuration (strict YAML)

Top-level `Config` sections (`internal/config`):

| Section | Keys (main) | Purpose |
|---|---|---|
| `server` | `listen`, `ops_listen`, `healthz_path`, `readyz_path`, `metrics_path`, `trusted_proxy_count`, `trusted_proxy_cidrs` | Address/paths of the operational endpoints; `ops_listen` (optional, ≠ `listen`) moves `/readyz` and `/metrics` to their own listener (D-0279); reverse-proxy trust for the rate-limiter client IP (CIDRs supersede the hop count when set — D-0139/D-0143). |
| `log` | `level`, `format` | `log/slog`, JSON. |
| `database` | `dsn` | Postgres (pgx). Empty → scaffold mode without a DB. |
| `rabbitmq` | `url`, `management_url` | AMQP for distributed roles (+ management API for worker-liveness alerts). |
| `oidc` | `issuer`, `client_id`, `client_secret`, `redirect_url`, `scopes`, `button_label`, `post_logout_redirect_url`, `bootstrap_admin_emails`, `machine_clients` | Bootstrap OIDC (overridable from the UI, see instance-settings). `machine_clients` lists the client ids whose client-credentials JWTs the API bearer path accepts; empty (default) turns that path off (D-0276). |
| `local` | `enabled`, `min_password_length`, `login_rate_limit_per_minute` | Local login (password + TOTP), brute-force limit. |
| `session` | `cookie_name`, `ttl`, `secure` | Server-side sessions (cookie). |
| `prober` | `allow_private_ips`, `allow_metadata_ips` | SSRF guard: what workers are allowed to resolve. |
| `notification_egress` | `allow_private_ips`, `allow_metadata_ips` | SSRF guard for **alert delivery** (webhook/notify/SMTP), independent of `prober`; defaults **deny-private** (D-0141/iter-0084). |
| `result` | `allowed_skew`, `revision_mode` | Result-ingest contract: future-clock skew bound + `execution_revision` gate policy (`enforce`\|`observe`; default `enforce`) — D-0142 (`specs/func-result-protocol.md`). |
| `heartbeats` | `retention_days` | Retention period for raw heartbeats: the leader drops TimescaleDB chunks or plain-PostgreSQL dated partitions and purges the plain DEFAULT partition. |
| `services` | `max_services_per_project`, `max_members_per_revision`, `max_services_per_monitor` | Fail-fast fan-out caps for service declarations, revision membership, and the number of services one monitor may feed (`func-service-reliability` §10.10). |
| `gate` | `evaluate_inflight_process`, `evaluate_inflight_principal`, `evaluate_rate_principal_per_minute`, `evaluate_rate_process_per_minute`, `evaluate_tx_budget_ms`, `decision_retention_days`, `decision_partition_lead_days`, `decision_partition_create_max`, `decision_purge_every`, `decision_purge_max_partitions` | Reliability-gate bounds (FR-024, spec `func-reliability-gate` §5a): process-local concurrency and rate caps on decisions, the decision transaction's budget, and the decision ledger's daily-partition retention and maintenance. All ten range-validated at load; the runbook has the table. |
| `audit` | `retention_days`, `purge_every`, `purge_batch_rows` | Instance-wide audit-evidence retention and the cadence/batch bound of its fenced purge (`ops-audit-log-retention`). |
| `change` | `record_rate_process_per_minute`, `record_rate_principal_per_minute`, `record_inflight_process`, `read_inflight_process`, `max_past`, `max_future`, `correlation_window`, `correlation_note_max`, `retention_days`, `retention_groups_per_batch` | Change-intelligence bounds (FR-025, spec `func-change-intelligence` §5a): process-local concurrency and rate caps on the record route and permits on its reads, the `occurred_at` clock window, the incident-correlation window and note size, and retention of change groups by age. Every key refused outside its range at boot, naming the key. |
| `ledger` | `carrier_enabled`, `expected_run_retention_days`, `expected_run_gap_windows_max` | Expected-run ledger carrier selection plus the retention horizon and per-monitor gap-materialization safety bound (FR-032, `func-expected-run-ledger`). |
| `security` | `encryption_key`, `previous_keys`, `admin_email`, `admin_password` | AES-256-GCM keyring for at-rest secrets + rotation; global-admin bootstrap on an empty system. |
| `mail` | `smtp_host`, `smtp_port`, `smtp_username`, `smtp_password`, `from`, `public_base_url` | Bootstrap SMTP (overridable from the UI). An empty `smtp_host` turns mail off; once it is set, `from` must be a single bare address or the process does not start (D-0280). |
| `pull` | `regions`, `token`, `agents`, `server_url` | HTTP-pull transport: broker-less regions (server side) and agent credentials (agent side). |
| `providers` | `file.<name>.{directory, debounce, resync_interval, orphan_grace_period, scope, limits}` | Monitoring-as-Code file providers (FR-017, spec `func-monitoring-as-code`). Static definition; contents hot-reconciled by `api`/`all`. Scope `instance\|organization\|project` (no implicit scope). |

Many settings (OIDC, branding, auth-policy, alerting, monitor-defaults, mail), once first
saved in the UI, live in the DB (singleton `instance_settings` / `oidc_settings`) and **override**
the config file; the file remains a bootstrap seed. See `decisions.md` D-0082..D-0084.

## 1.3 Architecture

Probes do not block the API: the scheduler decides "what and when", workers execute, ingest writes
the result, the API serves it. The transport between them is the `Dispatcher` abstraction (`inproc` for dev,
`rabbitmq` for production).

```mermaid
flowchart LR
  subgraph edge[ ]
    SPA[Vue 3 SPA]
    KC[(Keycloak OIDC)]
  end
  SPA -->|REST + SSE| API
  KC -. login .-> API

  subgraph app[cerbix binary: roles]
    API[api: REST/SSE/SPA + ingest + outbox]
    SCHED[scheduler: leader, heap next_run]
    WRK[worker: prober pool]
  end

  SCHED -->|publish CheckJob| MQ[(RabbitMQ<br/>checks.jobs / checks.results)]
  MQ -->|consume job| WRK
  WRK -->|publish result| MQ
  MQ -->|consume result| API
  API --> PG[(Postgres + TimescaleDB<br/>heartbeats, rollups, state)]
  SCHED --> PG
  API -->|outbox| OUT[[notify / webhooks / email]]
```

**Components (`internal/` packages) and their role:**

| Package | Role |
|---|---|
| `cli` | Cobra-owned command tree, structured help, application exit mapping, role wiring, and graceful shutdown; the existing config package remains separate and Viper is not used. |
| `config` | Strict YAML, `Validate()`, single snapshot. |
| `httpsrv` | The listener(s): `/healthz` `/readyz` `/metrics` in front of the application handler, or `/readyz` `/metrics` on a second `ops_listen` server; the server's time bounds (D-0279). |
| `api` | REST handlers (orgs/projects/monitors/incidents/sla/status-pages/settings…), SSE, secret redaction, SPA serving; global-admin surface `/api/v1/admin/*` (users, outbox dead-letter). The router checks every path id and UUID query parameter right after authentication, before rights (one form of a UUID, `idCheckedMux`), and an `{orgID}` the caller may reach for existence (`orgCheckedMux`); a handler checks its body ids before it changes anything; a list answers `[]`, never `null` (D-0297). |
| `auth` | OIDC login (live-reconfigurable, atomic provider), local login + TOTP, sessions, JIT provisioning (human vs machine users, D-0276), the listed-machine-client bearer path, the three local-login limiters, middleware. |
| `authz` | Roles and `Can(user, action, scope)`; tenant isolation. |
| `store` | pgx + goose migrations; repositories; encryption of secret fields. |
| `domain` | Models and invariants (`Validate()`), rules without I/O. |
| `dispatch` | `Dispatcher` interface + `inproc`/`amqp` implementations. |
| `scheduler` | Leader (advisory lock, two connections and an epoch fence — see the leadership paragraph below), min-heap `next_run`, job publishing; rollup, retention, renotify, burn-eval, SLA reports; the gate ledger's partition maintenance under its own session lock (FR-024); the daily purge of change groups by whole identity (FR-025). **The tick RESERVES before it publishes** (FR-032 phase F): the expected-run window and its minted job identity are committed BEFORE the job reaches a transport, and a third statement records what the transport did. A job is never published for a window the ledger has not already recorded, so an instant is either recorded or the schedule never passed it — the ordering that makes a fabricated "no run happened here" unreachable. A reserve that fails publishes nothing and moves nothing. |
| `worker` | Goroutine pool, probe execution with `context.WithTimeout`. |
| `prober` | `Prober` registry by monitor type + conditions engine; SSRF guard. The PostgreSQL probe applies `sslmode` itself and builds its connection from the monitor alone, never from the `PG*` environment (D-0280). |
| `ingest` | The CHECK-RESULT consumer — heartbeats, status flip (atomic), auto-incidents, transitions into the outbox. The package name is historical: cerbix ingests its OWN probe results and no external telemetry, which is why the product is not an observability backend. A flip records the auto-incident work it owes in its own transaction (`monitors.incident_due_seq` / `incident_due_at`, migration 00127). Every origin of a transition reconciles at once through `ReconcileOutcome` — scheduled results (`Consumer.handle`), push (`PushRecorder.Record`), the dead-man pass and a canary shortage (the scheduler's `checkStalePush` and `reportCanaryShortage`); the scheduler's leader repairs, every 30 s, what a stop or a failure left owed for two minutes (`Reconciler.RepairDue`), claiming up to 100 debts `SKIP LOCKED`, one attempt each, each due again two minutes later. Every open and resolve is fenced: judged under the monitor's row lock in the transaction that writes the incident and clears the debt, it acts only on the monitor's current transition and publishes nothing otherwise (`OpenAutoIncidentOfTransition`, `ResolveAutoIncidentOfTransition`; D-0297). |
| `sla` | SLI/SLO/error-budget/burn-rate for a MONITOR (pure computations). |
| `reliability` | Reliability of a **service** (FR-021): a piecewise reducer over breakpoints producing duration-weighted facts on two conserved axes. Pure — no I/O, no clock. |
| `incidents`↔`api`/`store` | Incidents, timeline updates, postmortems, external-key correlation (Alertmanager). |
| `statuspage`/`feed`/`subscribe` | Public status pages, RSS/Atom/JSON feeds, subscribers. A component renders from ONE of three sources under a discriminator (`monitor` / `service` / `manual`, FR-021 §15.0) with the replaced binding kept dormant for revert; the page summary reports worst-of-MEASURED plus an unmeasured count, and measurement ABSENT is the public status `no_data` — never `operational`. A page's project is in the page's organization by schema (`status_pages_project_org_fkey`, migration 00124, added NOT VALID; the runbook validates it), and creating, editing and deleting a page or one of its components writes an audit row (`statuspage.create`/`update`/`delete`, `statuspage.component.create`/`update`/`delete`) whose target never carries an unlisted token (D-0294). |
| `notify` | Delivery of transitions/alerts to channels (webhook/Slack/Telegram/email). Follows no redirect, names a failure without its URL, and builds every mail through `mailer.BuildMessage` (D-0280). Bounds every finished text by its channel's limit before it is sent (D-0287). |
| `alerttext` | The limits of FR-044 in one place, and the functions that clean and cut a name written into an outbound text, cut a value a machine door supplies, and bound a finished text per channel. A leaf package: standard library only (D-0287). |
| `webhook` | Outbound incident webhooks (signed). Follows no redirect; a failure never quotes the URL (D-0280). |
| `outbox` | Transactional outbox: durable event delivery with retry/backoff/dead-letter, `SKIP LOCKED`. One record per event and text target that accepted it (`outbox_deliveries`); a retry or a replay goes only to the targets without one (D-0289). An incident's events are ordered for each target: a target is sent an event only when it accepted every earlier unfinished event of the incident, and one replay releases the incident's dead chain (D-0293). |
| `incidentfanout` | The deliverer of an `incident_event`: the incident webhooks, then the status-page subscribers; only the webhooks' error fails the event (moved out of `cli`, D-0289). |
| `settings` | Instance settings (branding/auth-policy/alerting/monitor-defaults/mail) — atomic snapshot, resolver DB→config→defaults. |
| `secret` | AES-256-GCM keyring (encrypt/decrypt, rotation). |
| `mailer` | SMTP sending (live, resolves settings per-send). A mail the server answered 250 to is sent whatever QUIT does; a failure up to the writing of the message's end is `ErrNotAccepted` (certainly not taken), one while its answer was awaited is unmarked (maybe delivered); a cancelled context closes the connection at once (D-0297). |
| `events` | In-process broker for SSE realtime. |
| `totp` | RFC 6238 (2FA). |
| `metrics`/`logging`/`buildinfo` | Prometheus (`cerbix_*`), slog JSON, build info. |
| `web` | `embed.FS` with the built SPA. |

**Leadership: two connections and an epoch fence (FR-049 / NFR-042, iter-0231).** The scheduler's
leader and each Monitoring-as-Code file provider's leader are long-lived holders of a PostgreSQL
session advisory lock, and each holds two connections. The **lock connection** takes the lock, writes
the epoch once, answers the 5 s liveness check (bounded at 2 s) and runs the unlock; no budgeted
statement runs on it, it carries TCP keepalive settings so the server gives up a vanished leader in
about 11 s, and a release closes it instead of returning it to the pool. The **work connection** carries
every fenced transaction — the service slice and repair claim, the service alert and burn evaluations, a
file apply and its attempt records; the scheduler keeps one between calls, a file provider takes one
per call. Every acquisition increments its key's row in `leader_epochs` (migration 00125), and every
fenced transaction sets its `SET LOCAL` statement, lock and idle bounds and then reads that row
`FOR SHARE` at its own epoch: a successor's increment waits for the share lock, so once a successor
holds its epoch no transaction of an earlier epoch commits, and a predecessor that finds its epoch
moved steps down in that tick. Before this, the lock and the budgeted work shared one connection
(D-0159, D-0168), so a client deadline that closed the socket took the leadership with it; now a
refused slice costs a work connection and is a budget refusal (WARN, `outcome="budget"`), not an error.
The pass-scoped holders — gate-ledger maintenance and audit retention — keep one connection per pass.
The leader's pool writes (dispatch, the expectation ledger, reminders, escalations, purges) are still
not fenced by the epoch. Mixed versions are not allowed: every `all`, `scheduler` and `api` process
stops before the first new one starts, and a rollback stops the new ones first (D-0296; the runbook
has the order and the pool's required size, which grows with the number of file providers).

**Monitor recovery threshold (FR-043 / NFR-036, iter-0214).** A monitor's status has hysteresis
in both directions. `failure_threshold` makes it wait for N failed checks before `down`;
`recovery_threshold` (1..10, default 1; exactly 1 for push and composite) makes a `down` monitor wait
for M successful checks in a row before `up`. While a run is in progress the monitor stays `down`,
shows `recovering N/M`, enqueues no transition, sends no recovery notification or reminder, keeps its
auto-incident open and fires no step of its escalation ladder; a failed check ends the run. The run is
`consecutive_successes` and `recovery_started_at` on `monitors` (migration 00117), handled inside
`recordCheckStatusTx`; every status writer resets it, and migration 00118's `BEFORE UPDATE` trigger
clears it whenever the new status is not `down`, so a writer that does not know about the run (an
older binary) ends it instead of having its write — and its heartbeat — refused (I13a). The confirming transaction captures a recovery snapshot (N, M, first OK) and
puts it on the transition event, so the resolving update and the notification both render
`Recovered: N/M consecutive checks passed; first OK at …` from the event, not from the reset row. The
threshold is alerting hysteresis, not measurement: it changes no check result, and with the confirm
phase off it changes no scheduled check, heartbeat or measured number. With the confirm phase on, a
monitor held `down` gets no accelerated checks (`Monitor.InConfirmPhase` requires `up`), and a
composite parent's heartbeats follow its children's statuses. Checks are not accelerated on the way
up, so a recovery is announced about `interval × (M − 1)` after the first success, and is dated at
its confirmation (D-0281; the operator consequences are in the runbook).

**Incident impact (FR-042 / NFR-035, iter-0215).** An automatic incident's impact is derived, not
hard-coded, and no person can change it once the incident exists (there is no impact-edit endpoint).
A **service** declares `impact_by_state` in its alerting policy, beside `page_on` (default
`degraded → minor`, `down → major`, `unknown → none`; `none` reads "Impact not specified" in the SPA).
Its auto-incident opens at `mapping[state]` for the confirmed state, and the mapping in force is
frozen on the incident as `impact_basis` together with the state and the service's name and slug, so
the incident page can say "declared by service <name> for state <state>" after the service is
deleted. While the incident is open, every confirmed pageable state — announced or withheld — runs a
rise step in the evaluator's transaction: it reads without a lock, and only when the frozen mapping
ranks the state above the current impact does it lock the row, compare again, read the clock and
write the new impact, a public `⬆ Impact raised: <from> → <to> — …` note and an `incident.updated`
event with `impact_raised`. Impact never falls; an incident with no basis (opened before migration
00119, or by an older binary) never rises. A **monitor** auto-incident opens at its project's
`default_incident_impact` (default `major`, set by `PATCH /api/v1/projects/{projectID}` or Settings →
Project → Incidents, not declarable in Monitoring-as-Code). Manual and alert-receiver incidents keep
their creation-time impact. Status-page subscribers are mailed an impact rise only when it reaches
`critical`; webhooks receive every rise. The basis is returned only by the authenticated incident
detail, never by the list, the public page, the feeds or a webhook. Impact is a classification, not a
control: no SLO, budget, burn, gate, coverage, delegation, suppression or escalation computation reads
it, and a mapping change opens no definition revision, evaluation epoch or `alert_config_generation`
bump (D-0282; upgrade and rollback notes in the runbook).

**Phone alerts (FR-041a / NFR-034, iter-0216).** Two channel types, `sms` and `voice`, deliver the
alerts that ask a person to act (spec D18: a monitor down or recovered, a service alert, an escalation
step, a burn alert) to a phone, through one instance-wide provider — Twilio, or a generic HTTP gateway
for SMS only. A phone channel names either **a person** (`recipient: user`, whose own verified number
is read at send time) or **a fixed number** (`recipient: number`, created disabled and enabled after a
code confirms it); a project editor may create one only for themselves, a project admin for anyone
eligible (D28). A number is verified by a six-digit code sent by SMS or spoken by a call
(`via: voice`, offered while `/me` says `telephony_can_call`), and stored as AEAD ciphertext, a keyed
hash (HMAC-SHA-256 under a sub-key derived from each at-rest key, for uniqueness and lookups across a
rotation) and a mask — no response, log line or delivery row carries it in full (D35). A phone channel
is a **route** only when it can deliver (D31 rule 1, one SQL fragment in every route predicate and in
the channel's `deliverable`): its recipient exists and is still eligible, its number is verified, it is
enabled, telephony is on, and for `voice` the provider can place calls (the generated column
`telephony_can_place_calls`). **Telephony lives in the database only** (D36): no YAML key, absent means
disabled, and it needs `security.encryption_key` (D29). Delivery runs beside the text channels in the
outbox worker: each phone delivery is reserved as a `sending` row before the provider is called (D33),
bounded by a storm guard per incident and per number, and recorded with the HTTP status, a provider
code and the attempts, never provider text. Operators read the record on the incident's **Phone
panel** and in a channel's last 50 deliveries; nothing reaches the status page. Every incident gets an
eight-character `ref`, and `/i/<ref>` — the link in an SMS — opens it, switching the workspace and
returning there through an SSO sign-in (D-0283; operations in the runbook).

**Acting from the phone (FR-041b / NFR-034, iter-0218).** A
user-bound SMS about something a person can act on (a monitor down, a service alert, an escalation
step) ends with `ACK <code>` — and names `SNOOZE` too when the subject has an escalation ladder — while
inbound is active; an alert call to a person then offers key 1 to acknowledge and, with a ladder, key 2
to snooze for 30 minutes. A reply `ACK <code>` (or a bare `ACK` when every open code of the number points at one
incident) acknowledges through the same door and permission as the page, audited
`incident.acknowledge · via=sms|voice`; `SNOOZE [code] [minutes]` (1–120, default 30) pauses the
ladder's clock — steps and `repeat_last` keep their spacing, at most 4 h per incident — and never
acknowledges. Only the person's **current** verified number can act, and a number that is nobody's
current verified number gets no reply at all.
A code is six digits, per SMS, never on a call and never in any API response; it closes with its
incident, with the outage it belonged to, with the acknowledgement made through it, or after 24 hours.
A call answered `no-answer`, `busy` or `failed` for an incident is placed once more 120 s later, as its
own delivery row, unless the incident was acknowledged or resolved meanwhile. Replies, keypresses and
the provider's status callbacks reach three **inbound routes** under `/api/v1/telephony/{routeKey}/`,
outside the session: the route key is opaque and replaced by Regenerate URLs, every request is
verified by the provider's signature over a URL rebuilt from the telephony settings' own
`public_base_url`, and an unknown key, a disabled configuration and a bad signature get the same 403;
only the SMS address is pasted into the
provider's console (Twilio; the generic gateway has no inbound). The incident's Phone panel lists the
acknowledgements and snoozes made from phones beside the deliveries, the provider's report and the
retry, and the incident header shows a running snooze; none of it reaches the timeline or the status
page. The inbound limits are kept per process (D-0284; operations in the runbook).

**Bounds, fallback, quiet hours and a project's own account (FR-041c / NFR-034, iter-0219).**
**Quotas:** SMS segments and call minutes are counted per project and per instance each UTC month,
with or without a limit, in one counter per scope, month and kind (`phone_quota_usage`), reserved
by one conditional statement **before the provider is called** (P13). A delivery that does not fit is
`quota_exceeded`, so delivery may stop below 100 %, while a call's minutes, adjusted by its status
callback, may read above it. Through the instance's provider a delivery must fit both the project's and
the instance's quota; through a project's own account the project's only. Verification codes, test SMS
and replies count too; a spent quota refuses a code or a test SMS (409 `quota_exceeded`), and a reply it
cannot pay for is not sent while the acknowledgement it confirms is still made. The global admin sets the
instance's pair and one pair for every project on the instance's provider (each 1 to 1,000,000,000 or
none); a changed limit is judged anew in its save. The leader mails the project's admins (or, for the
instance's quota, the global admins) at 80 % and at 100 % or the first refusal, once a month per scope
and kind, from a loop of its own beside the tick so a hung mail server holds no other step (a leader that stops
before the server took a claimed warning for anyone gives it back to the next one, one that stops after finishes
it, and a mail the server may have taken is never sent again; D-0297), and exports `cerbix_phone_instance_quota_used{kind}`. **Fallback:** a phone channel may name
an enabled non-phone channel of its project as its fallback. Every alert the phone did not take —
telephony off, a provider that cannot call, the storm guard, the quota, quiet hours, a provider refusal
or an unconfirmed outcome — goes there as **one message per event and fallback channel**: at most ten
reason lines, then the channel's ordinary text. The quiet-hours line names nobody, and no line carries a
number or a figure. It is sent from the outbox, from a second call, or by the leader's sweep for rows
no outbox attempt will come back to (six hours back). A delivered fallback credits the alert; a phone
channel kept a route by a live fallback stays one while telephony is off (`deliverable.via`), and a
channel that is a fallback is not deleted (409 `fallback_in_use`). **Quiet hours** are a person's, kept
with their number, evaluated in their zone's wall clock by the server: during them a person's own phone
rings only for an open critical incident, an escalation step, or an `unknown` whose service grades
`down` as critical (D17, D23); everything else is `quiet_hours_deferred` and goes to the fallback,
spending no storm slot and no quota, and a call or SMS that rang through names the rule. **A project's
own account:** a project admin may store a telephony block (`project_telephony`) with the instance's
fields but its own account, language, storm limits (one left empty is the instance's, read at
each delivery) and quota pair, secrets bound to the project and re-encrypted by `cerbix reencrypt`,
and its own inbound route key; **the instance's switch stays the
master switch** of every project's telephony. Lock order on these paths: organisation → project →
`instance_settings` → block → channel or incident → delivery rows → counters, the project's row before
any block (D-0285; operations in the runbook). The SPA shows the block on Settings → Project →
Telephony: usage to a viewer, what is in effect to an editor, the block itself to a project admin. The
E2E suite `phone-alerts-c.spec.ts` drives part (c) through the provider stub.

**Name limits and alert texts (FR-044 / NFR-037, iter-0221).** Every typed name has a maximum length
in characters (code points) of the value as the door stores it: 120 for the names of a monitor, a
service, a project, an organisation, a notification channel, a component, an escalation policy, an
on-call schedule, a status page's title and a user's display name; 200 for an incident's title; 10000
for an update's body. A value a person or a Monitoring-as-Code bundle supplies over the limit is refused
(400 `<field> must be at most <N> characters`); one a machine supplies — Alertmanager, automatic
incidents, a sign-in's display name, a composite's conversion — is cut with `…`. The checks
(`domain.CheckNewText`, `domain.CheckTextChange`) are called by each door, outside every `Validate()`,
and a name already longer than the limit is kept: a write that sends it back, with any white space at its
ends, keeps the stored bytes, and only a change of the name must bring it within the limit. The limit is
a rule of the doors, not of the column: no migration, no `CHECK`. Independently of the doors, every name
written into a chat, mail or webhook text passes `alerttext.Name` (one line, joiners kept, at most 120
characters, an incident's title 200), and every finished text is bounded per channel in `notify`'s
renders: Telegram 4,096 UTF-16 units, Slack and a webhook's `text` 4,000 characters; a webhook channel's
`monitor` key keeps the stored name. A call cuts its names to 60 and each sentence to 250 and keeps its
XML within the provider's 4,000 characters (facts twice, else once, else without the keypress offer); a
reply naming a person cuts that name to 60. So an over-long name no longer fails a delivery and no
longer makes the outbox resend the alert to every other channel (D-0287).

**Field bounds (FR-046 / NFR-039, iter-0225).** The typed fields FR-044 left have a maximum too, in
code points unless stated: 63 for an organisation's, a project's and a status page's slug; 100000 for a
postmortem; 500 for a maintenance reason, a component's description, a service's description (API and
bundle), the branding footer and announcement; 120 for a component's group and a token's name; 60 for the
product name and the SSO button label; 2000 for a typed URL (branding support and logo, the mail and
telephony public base URLs, an organisation webhook), 100000 for a `data:` logo; 300 for an agent's id; a
new agent token's region matches `domain.ValidRegion`; 1024 bytes for the OIDC issuer. A person is refused
with D-0287's sentence (`… bytes` for the issuer), a URL's length before its format; an old longer value
stays editable — through `CheckTextChange` for the postmortem and a component, and for the settings by a
byte-for-byte comparison with what their `GET` returns at that moment, read from the database. A machine's
value is not refused: a check message is cut to 2,000 characters where a heartbeat is stored and where an
automatic incident is opened from it; an Alertmanager key over 200 characters, or beginning with
`sha256:`, is stored as `sha256:` + its SHA-256 (a legacy raw key is still found); a first sign-in whose
subject is over 255 bytes is refused with 401 and stores no user, while a stored user keeps signing in.
Any other index entry too large — SQLSTATE 54000 raised by `_bt_check_third_page` or
`index_form_tuple_context`, PostgreSQL 16's names — answers `400 a value is too long` wherever
`serverError` or `writeServiceError` is reached (`store.IndexEntryTooLarge`, log `api_value_too_long`);
every other 54000 stays a 500. No migration, no stored row rewritten (D-0290).

**Notification channel settings (FR-047 / NFR-040, iter-0226).** Every key of a text channel's
`config` has a rule, counted in code points of the value as sent: a webhook's and a Slack channel's `url`
2000; a Telegram `bot_token` 200 and `chat_id` 100; an email channel's `to` 15000 and 50 addresses, `from`
320, `smtp_host` 253, `smtp_username` 255, `smtp_password` 1024, and `smtp_port` empty or a whole number
from 1 to 65535 without a leading zero. A key the type does not have is refused. One function,
`domain.CheckChannelConfig`, judges the keys as sent — before the patch's merge — at both doors; an old
value is judged only when a patch changes it. An OIDC identity whose (issuer, subject) pair does not fit
its index — an issuer of a few thousand bytes from the YAML or an old settings row — is a refused sign-in
(`store.ErrOIDCIdentityTooLong`, 401, reason `identity_too_long`) instead of a 500, and activation under an
issuer over 1024 bytes logs `oidc_issuer_too_long`. No migration, no stored row rewritten (D-0291).

**One delivery per target (FR-045 / NFR-038, iter-0224).** An outbox event still succeeds or fails as a
whole — the same attempts, backoff, lease and dead-letter after ten — but each text target that accepted
it is recorded in `outbox_deliveries` (migration 00123): a notification channel and an incident webhook by
id, a status-page subscriber by the SHA-256 of the address, never the address. The worker reads an event's
records once per attempt, immediately before the text fan-out and after every gate, and hands the attempt
a recorder in the context (`internal/outbox/recorder.go`); the loops of `notify`, `webhook` and
`subscribe` skip a target that has a record and report each send, so a retry, or an operator's replay of
a dead event, goes only to the targets without one. A service alert counts a recorded channel as
delivered even if it was disabled or deleted since. A failed read sends to no text target at that
attempt; a record is written within one second and a failed write fails nothing. The phone half keeps its
own records in `phone_deliveries`, unchanged. An event whose every target accepts at the first attempt is
sent byte for byte as before; delivery stays at-least-once per target (D-0289; operations in the runbook).

**An incident's events in order for each target (FR-048 / NFR-041, iter-0228).** D-0177 kept the order by
not claiming an event while an earlier event of the incident was undelivered, a dead one included, which
made one failing webhook silence every other target. The claim now waits only for an attempt (an earlier
event pending and claimed-and-not-settled, or due), and the delivery keeps the order for each target: the
worker reads the earlier unfinished events with their records in one statement (`OutboxIncidentOrder`),
and the fan-outs send an event to a webhook or a subscriber only when it has a record of each earlier event
addressed to its kind; otherwise it is held, alone. An attempt that failed nowhere and held targets is
settled by the current state of the holding events in one statement (`SettleHeldOutbox`): held (the attempt
given back), parked dead at once, or released. One replay of a dead incident event releases the incident's
whole dead chain; a replay and a held settling are serialised by an advisory lock, and a replay is bounded in
time (5 s for a lock, 15 s for its statement; past that it answers 503 and changes nothing). No migration;
the upgrade from a release without FR-045 stops the outbox owners first (D-0293; runbook).

**Services (FR-021, phase 1).** A `Service` is the unit whose reliability is *explicitly
declared*, and it sits BESIDE monitors rather than above them: a monitor may contribute to
several services' reliability inputs, or to none. Two axes are stored separately — a
`definition_revision` is what a human declared availability to MEAN, an `evaluation_epoch` is
what the system was MEASURING — and a fact references the epoch alone. Facts are sealed
bucket by bucket, and the watermark `sealed_through` is defined by **contiguity**, so a gap
holds it back instead of being jumped over. Phase 1 ships the declaration, the epoch, the seal
and the file-provider format-2 surface; availability over a window, the error budget and the
burn rate shipped in phase 2 (iter-0144) and are returned on `…/services/{id}/reliability`; a window without an objective is **absent** rather than returned as zeros.

**Alerting ownership (FR-021, phase 5).** A service can be the thing that pages, and its declared
SLI members can stop delivering their own alerts for the same failure — but `owns_paging = true`
silences nothing on its own. Suppression is per SIGNAL (a LIVE health transition, a SEALED burn
breach), per POLARITY (only onset-like events; a recovery or a burn CLEAR is never suppressed), and
only while a replacement for THAT signal is demonstrably ARMED: a policy that can page the current
state, a quotable last verdict for every declared rule, the current generations and effective
revision, a fresh DB-clock lease, and a recipient that resolves right now. Anything ambiguous FAILS
OPEN — the member pages — because a page that was not needed is noise and a page that was owed and
never sent is the failure the design exists to prevent. Facts, status flips and history are
untouched by all of this: suppression applies to DELIVERY only. (This sentence used to say
"incidents" too, and FR-022 made that half false — see below. What stays true is the part
suppression is about: a member's incident is neither opened, resolved nor annotated differently
because a service covered its page.) An announcement that ends
carries WHY it ended, and only a genuine return to health is called `recovered`; ownership turned
off, a policy that no longer covers the state, a target disabled, a rule removed and a service
deleted each say so in their own words, from a durable episode that outlives what fired.

**Escalation for services (FR-023).** A service with an escalation policy escalates its OWN
auto-opened incident: the policy's steps fire from the incident's start, progress latches on the
incident so a step fires once, acknowledgement or resolution ends it, and every step names the
SERVICE. Two rules are worth knowing before reading the code. The ladder **fails closed** where
delegation fails open — a missing, stale or unreadable live verdict does not advance a step, because
ambiguity at delivery time means a page EXISTS while ambiguity in a ladder would mean a page
MULTIPLIES on a state nobody can currently confirm. And the service GRAPH does **not** pause it,
against the obvious symmetry with the monitor dependency pause: §14's impact graph annotates and
links, never suppresses, and a graph sold as advisory does not become a suppression mechanism because
a second feature found it convenient. A service's own step is never suppressed by delegation either —
that step IS the page delegation exists to redirect.

**Service incidents (FR-022).** A `Service` can be the SUBJECT of an incident, not merely a thing
that pages. An incident has AT MOST ONE anchor — a monitor or a service, enforced by a CHECK so the
discriminator every read path branches on cannot be ambiguous, while a manual project-level incident
with neither keeps working. A live service alert OPENS one automatically, in the SAME transaction as
the announcement, under the same three gates that decide whether it pages at all (a LIVE onset,
ARMED coverage, `confirm_evaluations`); the close RESOLVES it in the transaction that ends the
announcement. A burn breach opens none, ever — a budget signal trails the seal and says nothing about
now. At most one open auto-incident per service, so a flapping service cannot accumulate them; a
service that recovers and fails again gets a second one, which is what the resolve exists to make
possible. `source = 'auto'` is in the resolve's WHERE, so a machine never overwrites a conclusion a
person drew. It carries its impact links through the same service graph and a snapshot of the
members the service had AT OPEN time, which keeps naming a member deleted since. Deleting the service
clears the anchor and NOT the tenant key: the incident survives as a project-level record with its
timeline intact. What does NOT change: a monitor incident's lifecycle, notes, escalation, rendering
and postmortem (NFR-017); the `⚡` and `⏸` system notes keep their one home, the MONITOR's incident;
and an open service incident moves no component STATUS on a status page — it is rendered as an
incident, next to a status the §15.0 precedence table still derives from health alone.

**Incident audit (FR-026 / NFR-021, iter-0168).** An incident write says WHO wrote it. Every mutation
made by a PRINCIPAL — a session user or an API token, both anchors, plus the Alertmanager receiver's
create and resolve, which arrive with a project-write token — writes exactly one `audit_logs` row in
the SAME transaction as the mutation, so a committed change without its row cannot exist and a rolled
back one leaves none. The vocabulary is five words: `incident.create`, `incident.status`,
`incident.note`, `incident.acknowledge`, `incident.postmortem` — and, since FR-026 §10 (D-0233), three
for the monitor writers the API reaches: `monitor.create`, `monitor.update`, `monitor.delete`, whose
target names id, slug, type and region (a pause reads `enabled true→false`; an acknowledged
`cleanup.kind: none` on a canary reads `cleanup=none acknowledged`) and never a config value; a
bundle-applied monitor is a machine write and leaves no row. The target carries ids and both ends of
a transition and **never a body** — no note text, postmortem text or alert annotation reaches the trail.
MACHINE writes are excluded by decision and enumerated (the reconciler's auto-open and auto-resolve, the
service auto-incident and its resolve, the `⚡ Context:`, both `⏸ Suppressed:` writers, `🚀 Changes:`
and `🕸 Impact:`): their record is the incident's own timeline, which names `system` as the author, and
auditing them would bury a tenant's log under a flapping service's heartbeat. No read is added — the
rows appear in the organization's existing audit listing and never in the instance one. Two user-visible
behaviour changes come with it, both making an existing claim true rather than adding behaviour: a
repeated acknowledgement is now a genuine no-op and no longer moves the incident's modification time,
and a duplicate alert delivery that arrives CONCURRENTLY is ignored with HTTP 200 and `ignored=1`
instead of answering 500.

**Reliability gate (FR-024, iter-0163).** A deploy pipeline asks whether the error budget allows a
release and gets a machine-readable answer: an observed `state` (`ALLOW`, `WARN`, `BLOCK`, `UNKNOWN`,
or `NOT_CONFIGURED` when the service has no policy) and an effective `action` (`ALLOW`, `WARN`, `BLOCK`;
none for `NOT_CONFIGURED`), with every matching or unavailable clause in `reasons[]` and the evidence
it rests on. A per-service POLICY names ONE SLO window and assigns each clause of a closed, versioned
vocabulary — `budget_exhausted`, `budget_consumed` (≥ N %), `page_burn_firing`, `ticket_burn_firing`,
`service_incident_open` — to `block`, `warn` or `ignore`, plus a mandatory `unknown_behavior` and a
`max_seal_lag_seconds` bound past which the budget is UNAVAILABLE rather than quoted stale. **The gate
derives nothing** (NFR-019): it consumes the owners that already exist — the report path
(`serviceReliabilityReportTx`: the budget for the policy's window and whether it may be quoted at all),
the burn latches of that window's target, the coverage clauses (as evidence only, never a clause) and
the open auto-incident predicate — and if a clause ever needs a fact none of them exposes, the owner is
extended and the service page gains it too. **One snapshot** (D6a): the service row, the policy, the
active override, the report, the latches, the incident, the coverage and the ledger INSERT all happen in
ONE `REPEATABLE READ` transaction whose first snapshot-bearing statement, `SELECT statement_timestamp()`,
is `evaluated_at` — so a gate response and the service page cannot disagree about the same instant.
Every decision is one immutable row in a daily-partitioned, bounded ledger
(`gate.decision_retention_days`), readable by id after the service is renamed or deleted; decisions are
not audit rows, policy and override mutations are. An override (`gate:override`, at most 7 days, one
active per service, bound to the policy revision) changes `action` only — `state` and `reasons[]` stay
the observed facts, and the metric sees `cerbix_gate_decisions_total{state="BLOCK",action="ALLOW",overridden="true"}`.
Decision requests are bounded in concurrency and in rate per process (`gate.*`, §5a); a 429 runs no
report and writes no row. Change intelligence — the record of what a pipeline changed and what followed — is FR-025,
described below.

Routes (spec D13a and §5; `{p}` project id, `{s}` service id — 400 malformed, 404 foreign or unknown;
every body decoded strictly, the server fills nothing in):

| Route | Action | Purpose |
|---|---|---|
| `POST /api/v1/projects/{p}/services/{s}/gate` | `gate:evaluate` (`viewer`+) | The decision. 200 with the D7 response; 429 with `Retry-After` from the §5a bounds; 503 `snapshot_conflict` / `ledger_unwritable` — no decision, nothing recorded. |
| `GET` / `PUT` / `DELETE /api/v1/projects/{p}/services/{s}/gate/policy` | read `gate:evaluate`; write `gate:policy:write` (`editor`+) | The policy. `PUT` carries the FULL document with `expected_revision` (`null` = "nothing configured"), 409 `revision_conflict` on mismatch; `DELETE ?expected_revision=N` tombstones it (later decisions are `NOT_CONFIGURED`, the ledger is untouched, the active override closes as `policy_deleted`). `revision` is a per-service generation a delete-and-recreate never reuses. Writable on a FILE-MANAGED service too (D13 — the documented exception to the 409 rule of `func-service-reliability.md` §16.6a). |
| `GET /api/v1/projects/{p}/services/{s}/gate/override` | `gate:evaluate` | The ACTIVE override, or 404 `none_active`. |
| `POST /api/v1/projects/{p}/services/{s}/gate/override` | `gate:override` (`project_admin`+) | Create: `{policy_revision, reason, expires_at}` → 201 `{id}`; 409 `override_active` / `revision_conflict`; no `action` field — D9 fixes what an override does. |
| `GET /api/v1/projects/{p}/services/{s}/gate/overrides` | `gate:evaluate` | History: the newest 50 by `created_at DESC, id DESC`, each with its read-time `status: active \| expired \| revoked \| inert`. |
| `GET` / `DELETE /api/v1/projects/{p}/services/{s}/gate/overrides/{override_id}` | `gate:evaluate` / `gate:override` | One override by immutable id, with both attribution triples; revoke → 204, or 409 `override_not_active` for an expired, revoked or superseded one — never a silent 204. |
| `GET /api/v1/projects/{p}/gate/decisions/{id}` | `gate:evaluate` | One ledger row, PROJECT-scoped: no service on the path, so it still answers after the service is deleted — the moment the evidence is wanted. |
| `GET /api/v1/projects/{p}/gate/decisions?from&to[&service_id][&state…][&cursor][&limit]` | `gate:evaluate` | The listing: `[from, to)` required and ≤ 31 days, `limit` ≤ 200 (default 50), live keyset cursor over `evaluated_at DESC, id DESC`; a foreign `service_id` is an empty page, not 404. `state` is repeatable — a SET of the five states, OR-ed, none = every state, any other value 400 `state_invalid` — applied in the WHERE clause, so a page is a page of matches and the cursor continues the filtered set (iter-0164). |

CLI: `cerbix gate check --project <id> --service <id> [--json] [--timeout 10s]` (`internal/cli/gate.go`)
— `CERBIX_URL`, `CERBIX_TOKEN` (environment only, never a flag), `CERBIX_CA_FILE`; exit `0` `ALLOW`/`WARN`,
`2` `BLOCK`, `4` `NOT_CONFIGURED`, `1` transport/auth/timeout/429 (no retry; `Retry-After` on stderr). The
word `UNKNOWN` is in the output whatever the exit code, because the exit follows the operator's declared
`unknown_behavior`. The operational side — the meaning of every `UNKNOWN` reason, the override
procedure, ledger sizing, the metric surface and its alerts — is in `runbook.md`.

**The gate in the SPA (D-0207, `9793758`).** The service detail carries a `Release gate` card between
Alerting and Dependencies (`frontend/src/components/ServiceGate.vue`: facts → who is woken → who may
deploy). Its header pill is the state of the newest ledger row for the service over the last 30 days —
`not configured` while the service has no policy — next to a `revision N` chip; without a policy the card
is an empty state naming the windows that have a target and, for editors, `Configure`. The policy is
edited inline — the window from the service's `sla_targets` inventory (`GET …/services/{s}` carries it in
canonical order since `3fc19e3`; `ListServiceSLATargets` in `internal/store/servicereport.go`),
`unknown_behavior`, the five clause assignments, the threshold, the seal lag in whole minutes — with
client validation mirroring the server's rules; Save, Discard and Delete send `expected_revision`, and
after a 409 the draft is kept and every mutation is blocked until an explicit Reload re-reads. The latest
decision is rendered with its `reasons[]` (only a MATCHED clause is drawn in its assignment's colour;
`seal_stale`/`facts_stale` are dashed), `sealed_through` with `seal_lag` beside it — marked stale once
the lag exceeds the policy's bound — and `facts_fresh_until`; the error-budget figure is the value the
decision itself quoted in a budget clause, never a fresher number fetched from the report path (NFR-019's
"same snapshot", read strictly). An override panel shows the active override with Revoke-by-id and the
add form (reason, `until` ≤ 7 days, one at a time); a compact CLI card prints `cerbix gate check` for this
project and service with the four exit codes.

Two ledger views complete the surface: `Gate decisions` (`/gate/decisions`,
`frontend/src/views/GateDecisionsView.vue` — `?service=` pre-filter from the card, an explicit `[from, to)`
range of at most 31 days frozen at Apply and refused client-side before the request, the server's
`range_too_wide` rendered the same way, a state picker that travels as the server's `state=` filter on
the first page and on every `Show 50 more` — the view filters nothing itself since iter-0164 — and pages
of 50 over the keyset cursor) and the by-id record
(`/gate/decisions/:id`, `frontend/src/views/GateDecisionView.vue` — every present field of the immutable
row plus the raw JSON, still readable after the service is deleted); the per-service override history is
`/services/:id/gate/overrides` (`frontend/src/views/GateOverridesView.vue`, read-only, the closure per
`revoked_reason`). RBAC follows the actions: `gate:evaluate` is viewer+, so the card and both histories
render for everyone who sees the service; the policy controls render for `session.canProjectWrite`
(editor+); the override controls only for `session.canProjectAdmin` (org/project admin or global admin,
`frontend/src/stores/session.ts`). A file-managed service does NOT make the gate read-only (D13). And the
SPA never asks the gate: opening a page reads the ledger (`limit=1` for the card) and creates no decision
— a decision is written only by `POST …/gate`, that is by the CLI or the pipeline.

**Change intelligence (FR-025, iter-0165 — closed 2026-09-01, D-0213: schema, store, API, `cerbix change
record` and the SPA per the owner-approved mock all landed in that iteration).** The gate says whether a release may go; change intelligence records that it WENT
and lets the service's existing facts say what followed. A pipeline records a **change event** for a
service: `kind ∈ {deploy, rollback, flag}`, `phase ∈ {started, succeeded, failed, cancelled}`, the instant
it `occurred_at`, an external identity `(source, external_id)` under which the phases of one change are
grouped, an optional bounded `ref` (a version or commit label), an optional `https://` `url`, and
optionally the gate `decision_id` the release rested on. Phases are append-only rows keyed
`UNIQUE (service_id, source, external_id, phase)`; the order is the domain's — `started`, then exactly one
terminal; a terminal alone is accepted because many pipelines can only report the end — and a violation is
refused by name (409 `phase_order`, `kind_mismatch`; 400 `occurred_at_before_start`). Replaying a phase
with an identical body is 200 with the ORIGINAL row (a retry is not an error; the original actor and
`recorded_at` stand); a differing replay is 409 `phase_exists` naming the field. Writes for one identity
are serialized by a transaction-scoped advisory lock hashed over the canonical uuid text, so two pipelines
reporting `succeeded` and `failed` for one run cannot both pass the order check. The actor is
server-derived and stored twice (`actor_label` — `token:<name>` for a token — plus the typed pair); a body
with an actor field is a 400 unknown field. **It is a fact about time, not a catalog** (D1): no
repository, owner, environment or artefact is stored, `ref` and `url` are opaque bounded labels nothing
joins or searches, and cerbix takes no action on any external system. Text has one canonical form — NFC,
trimmed, no control or format characters, lengths in code points — normalized by the handler, validated
by the domain (the single Unicode authority), written only through `RecordChangePhase`; the DB CHECK
enforces exactly length and the ASCII control class and claims no more. `external_id` is case-sensitive
after normalization.

Three reads need no new measurement. **The timeline** is a `[from, to)` read of at most 92 days over
change GROUPS (one per identity, phases nested, selected and ordered by `latest_occurred_at DESC, source,
external_id`), with an opaque keyset cursor that never returns a group twice, `limit` counted in groups,
`kind` as a repeatable OR-set and `source` as one slug; a group's gate decision is read back live
(`state`/`action`, or `aged_out` once the ledger partition is gone) and `incidents[]` names the incidents
the change PRECEDED. **The correlation** runs where `⚡ Context:` does — at a service auto-incident's
`opened` delivery in the outbox worker: every change whose latest phase known at that instant lies within
`change.correlation_window` before the open, on the incident's own service and on the services the impact
graph marks `probable_root`, becomes one `incident_changes` row anchoring that phase with its lag copied
and never updated, and ONE system note `🚀 Changes: <n> preceded this incident — <kind ref by source,
−<lag>>; …` is appended in the same transaction through the same marker guard. The word is "preceded",
never "caused" — cerbix does not know that the deploy caused anything. It is fail-open: an error is
counted (`cerbix_change_correlation_errors_total`) and the incident opens and resolves exactly as before;
a change recorded after the open is not back-linked. **The comparison** states the SLI before and after a
change's terminal phase over a horizon of `15m`, `1h`, `6h` or `24h` from SEALED canonical buckets only,
through the series owner's own query (`reliabilityStepRollupTx`, shared with the reliability page —
NFR-020: never a second implementation): each side is a figure, or `withheld` with the page's own word
(`definition_changed`, `undecidable`, `no_facts`), or `pending` with `sealed_through` stated when the
side's end exceeds the seal — `after` when `T + h` does, `before` when `T` itself does (D-0211) — never a
partial figure; `delta` only when both sides are figures; a started-only group has no comparison (404
`no_terminal_phase`). Nothing is stored or cached: two reads in one snapshot are equal, and across time
the figures follow the page's own corrections.

Routes (spec D6–D8 and D12; `{p}` project, `{s}` service, `{i}` incident — 404 for an invisible project,
403 for a missing action, every body decoded strictly):

| Route | Action | Purpose |
|---|---|---|
| `POST /api/v1/projects/{p}/services/{s}/changes` | `change:record` (`editor`+) | Record a phase. 201 recorded; 200 identical replay `{replayed, change}`; 400 `kind_invalid`, `phase_invalid`, `source_invalid`, `external_id_invalid`, `ref_invalid`, `url_invalid`, `occurred_at_out_of_bounds`, `occurred_at_before_start`, `decision_unknown`, or an unknown field by name; 409 `phase_order`, `phase_exists`, `kind_mismatch`; 429 `process_inflight` / `principal_inflight` / `process_rate` / `principal_rate` with `Retry-After ≥ 1` (the `change.record_*` bounds, §5a). |
| `GET /api/v1/projects/{p}/services/{s}/changes?from&to[&kind…][&source][&cursor][&limit]` | `project:read` (`viewer`+) | The timeline: `[from, to)` required and ≤ 92 days, `limit` 1..200 (default 50), `{items, next_cursor}`; 400 `range_required`, `range_invalid`, `range_too_wide`, `limit_invalid`, `cursor_invalid`, `kind_invalid`, `source_invalid`. |
| `GET /api/v1/projects/{p}/services/{s}/changes/compare?source&external_id[&horizon]` | `project:read` | Before/after at `horizon` (default `1h`; otherwise 400 `horizon_invalid`); 404 `not found` for an unknown identity, `no_terminal_phase` for a started-only group. |
| `GET /api/v1/projects/{p}/incidents/{i}/changes` | `project:read` | The incident's preceding changes — the anchored link rows with each group's live phases, `own_service` and `upstream`. |

The three reads take in-flight permits (`change.read_inflight_process`) and no rate token.

CLI: `cerbix change record --project <id> --service <id> --kind deploy|rollback|flag --phase started|succeeded|failed|cancelled --source <slug> --external-id <id> [--ref <label>] [--url <https url>] [--decision <id>] [--at <RFC3339>] [--json] [--timeout 10s]`
(`internal/cli/change.go`) — `CERBIX_URL`, `CERBIX_TOKEN` (environment only, never a flag),
`CERBIX_CA_FILE`; ONE stdout line `recorded change=<id> kind=<k> phase=<p>` (or `replayed …`); exit `0`
recorded or replayed, `2` refused by the contract (400/404/409 — the pipeline's own mistake, printed
verbatim on stderr; usage errors too), `1` transport, auth, timeout, 429 (no retry; `Retry-After` printed)
and every other status. `--at` defaults to the invocation instant; `--json` prints the response byte for
byte. The CLI holds no copy of the rules: what it is given travels verbatim and the server's refusal is
what it prints.

**Tokens with an `actions` allow-list (D12, D-0212).** `api_tokens.actions` is `NULL` for every token
that exists today — the role decides, nothing changes — or a list intersected with the role inside the ONE
central predicate, `authz.Can` and its query-scope mirror `VisibleScope`: `Can(action)` for a token is
`roleGrants[role] ∋ action AND (actions IS NULL OR action ∈ actions)`. A CI token is `role: editor,
actions: [gate:evaluate, change:record]`: it can ask the gate and record changes and can do NOTHING else —
its `GET …/services` is 403, not 404, because project VISIBILITY (`VisibleProject`, the 404-versus-403
predicate) is membership alone. The list is validated at creation against the action catalogue (400
`action_unknown`) and against the token's own role (400 `action_not_granted` naming the entry — an
operator's mistake surfaces at the form, not at the pipeline's first 403), is immutable after (a different
list is a new token; `PATCH`/`PUT` are 405), and appears in the token's read model (`null` or an array)
and in the `token.create` audit row. Recording a change is not an audit event — the row is the record.

Bounds and retention: the ten `change.*` keys (§5a) are refused outside their ranges at boot, naming the
key. Retention (`change.retention_days`, default 400) removes WHOLE change groups by the age of their
latest phase — at most `change.retention_groups_per_batch` group keys per statement in key order, under
the same per-identity lock the writer takes, `incident_changes` cascading — on the scheduler leader's
daily cadence; deleting a service cascades its changes and links while the incident note remains as text.
Metrics (`internal/metrics/change.go`; every label set closed; no service, source or identity label):
`cerbix_changes_recorded_total{kind,phase,outcome}`, `cerbix_change_record_rejected_total{reason}`,
`cerbix_change_correlations_total{role}`, `cerbix_change_correlation_errors_total`,
`cerbix_change_compare_total{outcome}`, `cerbix_changes_retained` (rows, sampled by the leader after each
retention pass, cleared on leadership loss). In the SPA, per the approved mock (D-0210) and landing in
iter-0165: change marks on the service's reliability strip (one per terminal phase, placed by
`occurred_at`, kind-shaped, never a state colour), a `Changes` card between `Release gate` and
`Dependencies`, a per-service timeline view, the comparison view, a `Preceded by` section on the incident
page and the `actions` list on the token form — no control writes a change; the record is the pipeline's.
The operational side — the CI-token recipe, "a pipeline reports out of order", the alert rows, the
retention knobs and what `pending` versus `withheld` means to a reader — is in `runbook.md`.

**Async canary (FR-029, iter-0169).** A monitor of type `async_canary` runs ONE asynchronous API
journey end to end and reports it as an ordinary monitor: submit, take a correlation id from the
response, await a terminal outcome by SSE or polling, assert the declared result fields, validate the
cleanup boundary — and return ONE heartbeat carrying up/down, total latency, the failed STAGE and a
bounded code class. It is declared as a nested typed `workflow:` block with closed unions and no
free-form field anywhere: no `settings` map, no JSON string, and a key the schema does not name refuses
the whole bundle by name. A credential is a BINDING declared once and referenced at each position; the
value is resolved at dispatch through the existing envelope and never enters the document. The URL
policy is strict and has no off switch — HTTPS only, no loopback, link-local, private or metadata
address after resolution, re-validated on every redirect hop — and the executor drops every
binding-backed header on a cross-host redirect, which `net/http` does not do. One run per monitor and
four per region are decided by the scheduler at dispatch; a refused run is an ordinary DOWN with a
bounded reason, counted in the SLI like any other. A canary is an ordinary member of a Service: nothing
here adds a second reliability path. It is **partly built**: the typed UI form landed on 2026-09-03 (typed only — no JSON editor on either
view), and capability announcement is still outstanding and named in `status.md`, so until it lands a
region's executors are upgraded before a canary is declared there.

**Catalog of check types (`prober`):** `http`, `tcp`, `icmp`, `dns`, `tls`, `grpc`, `postgres`,
`mysql`, `redis`, `rabbitmq`, `promql`, `websocket`, `ssh`, `composite`, `synthetic`, `async_canary`,
`push` (dead-man's-switch).
HTTP-like types use the declarative conditions engine
(`[STATUS] == 200`, `[RESPONSE_TIME] < 500`, `[BODY].status == "UP"`). All of them except
`composite` and `synthetic` are expressible in a Monitoring-as-Code bundle — `promql` since the
D-0145 addendum, carrying `query` and, through `auth_mode: basic`, optional HTTP basic auth
against Prometheus (D-0215; bearer tokens and mTLS are not supported, and a monitor without
`auth_mode` behaves exactly as before). A monitor target may not carry
credentials in its URL userinfo on ANY surface: `https://user:pass@host` is refused by the
domain validator, because Go turns it into an `Authorization` header and the password would
then be readable by every viewer in the monitor list.

**HTTP surface:** `/healthz`, `/readyz`, `/metrics` (operational; the last two on `server.ops_listen`
when it is set); `/api/v1/*` (behind auth middleware); `/api/v1/public/*` (status pages, feeds,
subscriptions, push, branding — no login); `/auth/*` (login/callback/logout/local/config); `/` — SPA
(`embed.FS`). Every response of the application handler carries `nosniff`, `X-Frame-Options` and a
Content-Security-Policy — report-only in this release, enforced in the next (D-0279).

## 1.4 Stack and rationale

The reference point is company conventions (Go services `example-svc`), plus lessons from OSS analogs.

| Component | Why chosen | Role in cerbix |
|---|---|---|
| **Go 1.26** | Company convention; static binary, cheap concurrency (goroutines), simple deployment. | The entire backend; one binary for all roles. |
| **stdlib `net/http` (ServeMux 1.22+)** | Method+path routing landed in the stdlib — no external router needed, fewer dependencies. | HTTP routing for API/auth/public. |
| **Postgres + `pgx/v5`** | Reliable relational database; pgx is a fast native driver with pooling. | State, heartbeats, settings, sessions. |
| **TimescaleDB (adaptive)** | Hypertable+compression "for growth" without a hard dependency: RDS/plain PG work without the extension. | Extension present → `heartbeats` = **hypertable** (daily chunks on-demand, native compression segmentby=monitor: ~10–20× disk, retention via `drop_chunks`); absent → **regular RANGE partitions** (daily) with manual maintenance. The mode is detected at startup (migration 00043 guarded); the `heartbeats_daily` rollup is identical in both. Revisit trigger for a dedicated TSDB: >100k monitors / intervals <10s / raw retention >1 year. |
| **goose (embedded)** | Versioned SQL migrations inside the binary; `cerbix migrate` and auto-apply at startup. | DB schema. |
| **RabbitMQ (`amqp091-go`)** | Existing cluster in the company infrastructure; durable queues, prefetch = backpressure; horizontal worker scaling. | Regional/versioned `checks.jobs.*` plus shared `checks.results` transport between scheduler↔worker↔api. |
| **`Dispatcher` (inproc\|amqp)** | An abstraction so that dev/tests don't require a broker. | Dev — `inproc`; prod — RabbitMQ. |
| **Postgres advisory lock (leader election) + epoch fence** | No etcd in the stack; cheap, no new dependencies; survives leader failure. The lock alone fences nothing once the work runs on another connection, so every acquisition by a long-lived leader also increments a row of `leader_epochs`, and every fenced transaction checks it first (FR-049, D-0296). | The single active scheduler; one active applier per Monitoring-as-Code file provider. |
| **OIDC: `coreos/go-oidc` + `x/oauth2`** | Keycloak already exists; standard OIDC (Authorization Code + PKCE), ID-token/JWKS validation. | AuthN; authorization lives in the DB (own role model Global/Org/Project). |
| **Transactional outbox** | Guaranteed delivery of notifications/webhooks without dual-write; `SKIP LOCKED` — safe on N replicas. | Reliable notifications and incident webhooks. |
| **AES-256-GCM keyring (`secret`)** | Channel/webhook/OIDC/SMTP secrets, monitor config secrets, TOTP secrets, and push tokens (blind-indexed for lookup) must not be stored in plaintext; rotation support (`cerbix reencrypt`). | At-rest secret encryption. |
| **SSRF guard (`prober`)** | Probes hit user-supplied URLs — protection from access to metadata/internal IPs. | Validation of the resolved connect IP. |
| **Prometheus + `slog`** | Company convention; observability. | `cerbix_*` metrics, structured logs. |
| **Vue 3 + Vite + TS + Pinia + Tailwind** | The company's first frontend — we set the precedent; fast DX, type safety (TS client from OpenAPI). | SPA: dashboards, monitors, incidents, SLA, settings. |
| **OpenAPI → `openapi-typescript`** | A single contract, a generated type-safe client. | Frontend/backend synchronization. |
| **nginx (unprivileged) / `embed.FS`** | Two ways to serve the SPA: an nginx layer or the same Go binary. | Static serving + proxying `/api`,`/auth`. |

## 1.5 Supported toolchain, shell UX and operator recovery

The repository proves several toolchain contexts; it does not currently prove that their differences
are intentional policy:

| Context | Verified source and pin |
|---|---|
| Go module/source floor and CI binaries | [`go.mod`](../go.mod) declares Go 1.26.11; the build, test and security workflows use `go-version-file: go.mod`. |
| Local/CI SPA snapshot and frontend tooling | [`Makefile`](../Makefile) and [`frontend/Makefile`](../frontend/Makefile) run Node 22 in Docker locally; the frontend/security CI jobs use Node 22 through `actions/setup-node` on hosted runners. |
| Docker release image | [`docker/Dockerfile`](../docker/Dockerfile) uses `node:26-alpine` for the SPA and `golang:1.27.4-bookworm` for the backend stage; [`image.yml`](../.github/workflows/image.yml) builds that root-context file. |
| Canonical supported workflow | Run `make spa-snapshot` after frontend changes, then `make build` or an image target. Host Node.js is not required. |

Formal alignment of the Go 1.26.11/1.27.4 and Node 22/26 pins is a documented follow-up, not an
assumption about intent.

The shipped shell and branding contract uses **Sealed C** by default, gives a configured custom logo
priority over the fallback mark, and chooses contrast-safe custom-accent ink without changing status
colors. A responsive navigation drawer preserves access at narrow widths; workspace transitions fence
late organization/project responses; overlays keep accessible focus behavior; SearchBox is a combobox
with stale-response fencing; and Dashboard, breadcrumbs, theme control and announcements distinguish
loading/no-data/error and context states. This is presentation-only: the shell does not change the API
or data model, and status semantics and reliability formulas remain unchanged. See
[`docs/brand-guidelines.md`](brand-guidelines.md) and
[`docs/specs/cross-brand-identity.md`](specs/cross-brand-identity.md).

Operator recovery is deliberately separate from the normal CLI quickstart:

| Command | Required flags and purpose | Operational boundary |
|---|---|---|
| `cerbix adopt-fact-month` | `--config <path> --month YYYY-MM [--timeout 10m]`; moves one month of service-reliability facts out of the `service_reliability_buckets_default` partition through the shipped copy-authoritative adoption path. | Operator/admin maintenance tool; no dry-run or confirmation; idempotent for an attached month; use a maintenance window because the fenced cutover holds the parent through commit. |
| `cerbix enqueue-service-repair` | `--config <path> --project <id> --service <id> --from RFC3339 --to RFC3339`; queues an admin repair after flooring/ceiling to canonical buckets. | Operator/admin maintenance tool; no dry-run or confirmation; invocation only enqueues, while the scheduler recomputes through normal repair machinery; when a recompute changes a sealed bucket, that transaction records before/after audit evidence; it can affect sealed service-reliability facts and derived buckets. |

See the [runbook recovery procedures](runbook.md#service-reliability-operations-fr-021) and the
[partial current-domain ERDs](architecture.md#8-current-domain-partial-erd-views). The catalog excludes
`migrate`, `reencrypt`, `gate check` and `change record`: they are migration, key-rotation or pipeline
operations rather than recovery commands.

---

# Part 2 — Map of the preferred deployment

## 2.1 Local development (`docker/docker-compose.yml`)

One `--role=all` process + infrastructure:

| Service | Image | Port | Role |
|---|---|---|---|
| `postgres` | `timescale/timescaledb:2.17.2-pg16` | 5432 | DB + TimescaleDB |
| `rabbitmq` | `${CERBIX_RABBITMQ_IMAGE:?...}` (fresh env template pins `rabbitmq:4.3-management`) | 5672 / 15672 | Broker (not used in dev with `all`) |
| `keycloak` | `quay.io/keycloak/keycloak:18.0.0` (`start-dev`) | 8081 | OIDC IdP |
| `cerbix` | build from the repository root | 8080 | `serve --role all` (API + SPA embed) |
| `phonestub` | `node:22-alpine` running `docker/phone-stub/server.mjs` | 8026 | Dev/E2E only, compose profile `phone` (started by `make dev-up`): a stand-in SMS gateway for Generic HTTP and a stand-in for Twilio (cerbix reaches it through `CERBIX_TELEPHONY_TWILIO_API_BASE`, set only in the dev compose); it records what it receives, sends nothing to a phone, and on command signs and sends replies, keypresses and status callbacks back to cerbix |

The SPA is served by the binary itself from `embed.FS` on :8080 — no separate nginx layer is needed. **The image
is self-contained:** `docker/Dockerfile` is a root-context multi-stage build (node builds the SPA → the Go stage
embeds `dist` into the binary → distroless), so `make dev-build` builds both the frontend and the backend into
one image. `make dev-up`, `make dev-up-distributed`, and `make geo-up-all` are the fixed non-production topology
entrypoints; base and geo retain separate RabbitMQ image pins and cannot run concurrently on their fixed ports.
For local development with hot-reload —
`make -C frontend dev` (Vite server on :5173).

## 2.2 Preferred production (distributed)

The same binary in three independently scalable deployments behind a reverse proxy. Data and the broker —
in HA.

```mermaid
flowchart TB
  U[Users / CI bots] --> LB[Reverse proxy<br/>nginx / Traefik + TLS]
  LB --> FE[SPA static assets<br/>nginx or embed]
  LB -->|/api /auth| API1
  LB -->|/api /auth| API2

  subgraph apis[api-tier: N replicas, stateless behind LB]
    API1[cerbix --role api]
    API2[cerbix --role api]
  end

  subgraph sch[scheduler-tier: 2 replicas]
    S1[cerbix --role scheduler<br/>LEADER]
    S2[cerbix --role scheduler<br/>standby]
  end

  subgraph wrk[worker-tier: M replicas, grow with load]
    W1[cerbix --role worker]
    W2[cerbix --role worker]
    W3[cerbix --role worker]
  end

  API1 & API2 & S1 & W1 & W2 & W3 --- MQ[(RabbitMQ 4.3<br/>cluster)]
  API1 & API2 & S1 & S2 --- PG[(Postgres 16 + TimescaleDB<br/>primary + replica)]
  API1 & API2 -. OIDC .- KC[(Keycloak)]
  S1 <-. advisory-lock<br/>leader election .-> S2

  API1 --> OBS[(Prometheus /metrics<br/>+ slog logs)]
```

**Topology and scaling rules:**

- **api-tier** — N stateless replicas behind a load balancer (SSE status stream, consumption of
  `checks.results`, outbox delivery). Grows with RPS/number of viewers. As realtime grows —
  insert Redis pub/sub between replicas.
- **scheduler-tier** — run 2 instances for HA; one is active (advisory lock), the second
  takes over when the leader fails. Not scaled by count (there is one leader). A slow database
  costs the leader a refused slice, not its leadership (FR-049); a leader that vanished loses its
  lock within about 11 s on a Linux database server reached without a proxy (keepalive on the lock
  connection).
- **worker-tier** — M stateless replicas, **grow horizontally with load**; prefetch on the queue
  provides backpressure and even distribution. No DB required.
- **PostgreSQL 15+ is required. Repository images use PostgreSQL 16.** The schema uses the column-list `ON DELETE SET NULL (col)` form from PG15 in seven migrations; `Migrate` refuses an older server before applying anything.
- **Postgres 16 (TimescaleDB image)** — primary + streaming replica. With the extension present,
  raw `heartbeats` use a hypertable with one-day chunks, native compression, and leader-driven
  retention through `drop_chunks`; plain PostgreSQL instead uses daily RANGE partitions plus a
  DEFAULT partition with manual maintenance. The `heartbeats_daily` rollup is identical in both.
  `expected_runs` (FR-032) is declaratively partitioned by `due_at` in BOTH storage modes —
  TimescaleDB never owns it — plus a DEFAULT partition, so an insert is never lost to a missing
  partition: a row there is evidence that a run did not complete, and losing it would erase exactly
  the fact the ledger exists to keep. A window carries `reserved_at` — the instant its identity was
  minted and committed, which is also the instant the job carries on the wire — and `issued_at`,
  written only once the publish has returned; a row with the first and not the second reads
  `reserved`, which is neither "nothing ran here" nor "a job was published". Every partition carries `fillfactor = 70`, set on the
  PARTITION because storage parameters are not inherited from a partitioned parent. Its retention is
  its own (14 days by default, against the heartbeats' 30), and the pass purges the DEFAULT
  partition as well as dropping dated ones — a table that has a default partition so inserts are
  never lost is a table whose retention must reach into it.
- **RabbitMQ 4.3** — preferred cluster after the staged upgrade; durable regional
  `checks.jobs.<region>` / `checks.jobs.v2.<region>` / `checks.jobs.v3.<region>` /
  `checks.jobs.v4.<region>` queues — generation 4 carries job identity (FR-032): the job id, its
  issue instant and the DUE WINDOW it answers. It is selected for a region only when that region's
  executors ANNOUNCE it (an AMQP worker by consuming the v4 queue, a pull agent by declaring
  `capabilities.ledger`, an in-process `role=all` runner by being this binary) AND
  `ledger.carrier_enabled` is on. With the flag off the ledger still records what was EXPECTED and
  every window reads `unknown`, because no result can carry the identity that correlates it —
  turning the flag on starts producing truth from the next tick with no backfill. A generation-4
  delivery MISSING one of those three fields is a protocol violation and is dead-lettered rather
  than probed; the same absence on an older carrier is the ordinary rolling-upgrade case. Then the
  per-capability `checks.canary.[v3.]<kind>@<version>.<region>` (FR-029) plus shared
  `checks.results` / `checks.dead` and auto-delete regional test queues. A queue per carrier and per
  capability is deliberate: an executor that cannot open or cannot run a payload must be unable to
  RECEIVE it, because a capability check does not stop a consumer from consuming. **Generation 4 is
  the one place that property is not complete**, and it is stated rather than implied: its queue is
  bound on the LEDGER capability, which is deliberately independent of the envelope one, while a
  generation-4 job may still carry an envelope — so in a region whose workers do not share one
  `secrets.dispatch_envelope` setting a delivery can reach a worker that declared no envelope
  capability. The consumer therefore dead-letters a delivery whose envelope version exceeds its own,
  enforcing one layer later what the queue enforces for the others.
- **Keycloak** — OIDC IdP (realm/client `cerbix`). Local login remains as a lockout fallback.
- **Secrets** — `security.encryption_key` from a secret manager/environment variable; rotation via
  `cerbix reencrypt`.
- **Observability** — `/metrics` (`cerbix_*`) from all roles into Prometheus; `/healthz`/`/readyz` for
  probes.

**Rollout order:** stop the outbox owners (`all`/`api`/`scheduler`) → `cerbix migrate` (one-off,
NEW binary) → scheduler → workers → api. Probers (`worker`) and pull agents do not deliver outbox
events and keep running throughout. Every role fails fast on an invalid config or unreachable DB.
Across FR-049 the stop is required in both directions, because an old leader writes no epoch and a new
leader it deposes would not be fenced: a rollback stops every new `all`/`api`/`scheduler` first,
replaces the binary of every worker that has a DSN (it would migrate the table back at its next start),
then runs the Down migration of 00125, then starts the old nodes (D-0296).

Roles also auto-apply migrations at startup whenever `database.dsn` is set, and doing so concurrently
is safe from races: `store.Migrate` holds a session `pg_advisory_lock` for the whole goose run, so
roles starting together serialize. Safe from races is not the same as safe to rely on here. Two
reasons to keep the one-off step:

- it makes a schema change a deliberate act performed at a moment somebody chose, rather than
  something the first process to boot happens to do;
- for upgrades crossing migration **00088** it is REQUIRED, together with the stop above. That
  migration fences the rows an old producer writes so an old worker cannot claim an incident's events
  and deliver them out of order — but it cannot reach a delivery such a worker already has in flight.
  Letting a role auto-apply it while other old roles are still running is precisely the window it
  exists to close. The runbook carries the procedure and what skipping it actually risks.

## 2.3 Traefik + embed (recommended default edge, no nginx)

A separate nginx for serving the SPA is **not needed**: the Go binary (role `api` or `all`) serves on a single
listener (`server.listen`, :8080) the API, `/auth`, the public pages, and the **SPA from
`embed.FS`** itself (catch-all `/` with SPA fallback to `index.html`). It is enough to put
Traefik in front of it for TLS termination and route all traffic to **one backend** — no path splitting.

```mermaid
flowchart LR
  U[Client] -->|HTTPS| T[Traefik<br/>TLS / ACME certificate]
  T -->|all traffic, one service| API[cerbix --role api :8080<br/>API + auth + public + SPA embed]
  API --> PG[(Postgres)]
  API --- MQ[(RabbitMQ)]
```

Minimal router (Traefik, docker labels):

```yaml
labels:
  - "traefik.enable=true"
  - "traefik.http.routers.cerbix.rule=Host(`status.example.com`)"
  - "traefik.http.routers.cerbix.entrypoints=websecure"
  - "traefik.http.routers.cerbix.tls.certresolver=le"
  - "traefik.http.services.cerbix.loadbalancer.server.port=8080"
```

**Nuances:**

- Only the **`api`** role (and `all`) serves the SPA/API. `scheduler`/`worker` have `app == nil` —
  there is no point publishing them on `/` via Traefik (they only have `/healthz` `/readyz` `/metrics`).
- Without `server.ops_listen`, `/metrics` and `/readyz` are **on the application port**: if Traefik
  routes `/*` externally, they become public. Set `server.ops_listen` — the application port then
  answers them 404 and Prometheus scrapes the ops port over the internal network (D-0279); or restrict
  them at the router with an IP allowlist. The production example's `ops_listen: ":9091"` listens on
  every interface inside the container; the loopback binding comes from `docker-compose.prod.yml`
  (`CERBIX_OPS_BIND`). Outside Docker, or with `network_mode: host`, nothing narrows it — write
  `ops_listen: "127.0.0.1:9091"` instead.
- Keep Traefik's default `passHostHeader: true`: the request-forgery check compares a browser's
  `Origin` with the `Host` cerbix receives when the browser sends no `Sec-Fetch-Site` (plain HTTP),
  and a rewritten `Host` would refuse every change, sign-in included (D-0278; runbook, "Request forgery").
- Multiple `api` replicas — a regular Traefik load balancer (a service with multiple backends);
  sessions are server-side in Postgres, so sticky sessions are not required.

**When nginx (or a separate static layer) is still warranted:** you need a CDN/aggressive static caching, serving
the SPA separately from the backend, or independent frontend scaling. Otherwise "Traefik + embed" is simpler
and drops the extra layer.

## 2.4 Geo-distributed probers (region-aware worker pools)

Use case: part of the services' infrastructure lives in one geo while cerbix (the core) lives in another; you need
to check internal targets of the "far" geo **from inside** it, without deploying a full cerbix there.

**Solution:** a monitor has a **region** (`region`, default `core`); the scheduler routes the job into the
`checks.jobs.<region>` queue; a worker started with **`--region <name>`** executes only jobs
of its region. RabbitMQ is **one, central**; only the **`worker`** role (DB-less) is distributed.

```bash
cerbix serve --role worker --region geo1 --config worker.geo1.yaml     # in geo-1, prober only
```

Minimal worker config (DB-less; everything else — defaults):

```yaml
log: { level: info, format: json }
rabbitmq:
  url: "amqp://cerbix:***@10.8.0.2:5672/"   # CENTRAL RabbitMQ (geo-2)
prober:
  allow_private_ips: true                    # internal geo-1 targets
```

**A credentialed monitor in a far geo** (FR-020) needs the region's own dispatch key, and nothing
else: the executor there opens a `credential_envelope` sealed for its region and never sees the
at-rest master, which stays on the core. Give the central config one keyring per region under
`security.dispatch.regions`, and each remote executor only its own:

```yaml
# CORE only — the at-rest master plus one dispatch keyring per region
security:
  encryption_key: "…"                      # never leaves the core
  dispatch:
    regions:
      geo1: { primary: { id: "geo1-2026a", key: "…" } }

# in geo-1, the worker gets ITS region and nothing more
security:
  dispatch:
    regions:
      geo1: { primary: { id: "geo1-2026a", key: "…" } }
secrets: { enabled: true, dispatch_envelope: "enforced" }
```

The rule the loader enforces: a `worker` or `agent` config carrying `security.encryption_key` is
REFUSED at startup. A leaked remote executor therefore exposes at most its own region's payloads.
Both halves must also agree on `dispatch_envelope` — an API that enforces envelopes publishes on a
carrier a non-enforcing executor never binds, and the symptom is
`no worker queue for region "…" (AMQP 312 NO_ROUTE)`. `make geo-up-all` demonstrates all of it,
with a password-protected target inside each region.

**Rules and nuances:**

- Existing monitors = `core` (migration), keep running on the central workers as before.
- **Composite monitors are always `core`** (they need DB access for child statuses) — forced automatically.
- Jobs are published with TTL ≈ interval: if a region has no live worker, they expire instead of piling up
  (the next tick re-issues them). Keep at least one worker per assigned region.
- The SSRF guard is per-worker: a geo worker sets `prober.allow_private_ips: true` (already the default).
- **The region picker in the UI** (`GET /api/v1/regions`) shows regions in use **plus** those that
  have a **live worker** (a consumer on `checks.jobs.<region>`, via the RabbitMQ management API) —
  a region with the "● worker live" mark appears once its worker connects to the broker.
- **Test connection** in the monitor form (`POST …/monitors/test`) — a single probe run before creation
  **in the spec's region**, so that a geo target is tested **from its own region**, not from core. The test route
  **mirrors the transport of the region's production jobs**:
  - **AMQP region** — an RPC request to a worker queue (`checks.tests.<region>`) with a temporary server-named, exclusive reply queue;
  - **pull region** (a geo without a broker, HTTP agent only) — the test travels via the **pull queue** `pull_tests`:
    the API enqueues a one-off test, the region's agent picks it up in a separate loop (`GET /api/v1/agent/tests`), probes it with the same
    logic as a production job, and posts the heartbeat back (`POST /api/v1/agent/test-results`); the API polls for the
    result until TTL. This way a pull region is tested by the same agent of the same region (otherwise — historically a 502,
    since there is no RPC subscriber in a pull region).

  No live worker/agent in the region → **502 "the test was not answered: no worker/agent responded in region …"** (strict, no
  fallback to core — otherwise an internal geo target would yield a false DOWN; the UI highlights a non-live region in advance).
  Since iter-0232 (D-0297) every 502 names its cause — not answered, `credential test rejected: …`, `probe_error: …`, or
  `the test could not be dispatched to region "…"; the result is unknown` for the server's own failure, whose error is logged
  as `test_connection_failed` and never answered.
  Push/composite are not testable.
- **The "region without a worker" alert.** Since affinity is strict, the death of a region's worker would otherwise silently
  leave its monitors unchecked. Every 30s the scheduler leader compares regions that have enabled monitors
  against live consumers (management API) and, if a region has been without a worker for longer than **grace (90s)** —
  sends an alert to the channels of the affected projects (edge-triggered + latch, recovery when the worker returns).
  The grace suppresses false alarms during restarts; a management-lookup error is treated as "unknown" rather than
  "no workers" (the tick is skipped). Respects the global silence.

**The network to the central RabbitMQ is on the admins (good practice):** preferably a **WireGuard tunnel**
between geos (URL = `amqp://<wg-ip>`); alternatives — **`amqps://`** (RabbitMQ TLS listener) or your
**`amqproxy`**. cerbix does not interfere: `rabbitmq.url` is a plain string, accepts `amqp`/`amqps`.
Do not expose the broker to the public internet without TLS/segmentation.

**The broker-less alternative in a geo — the HTTP pull agent.** If exposing RabbitMQ to another geo is not an option, the region
is declared pull-served in the central config (`pull.regions`), and its jobs go into the DB queue
`pull_jobs` instead of AMQP. In the geo you run `cerbix serve --role agent --region <r> --config agent.yaml` (DB-less, broker-less): it
uses **only outbound HTTPS** to the center to fetch jobs (`GET /api/v1/agent/jobs` or the versioned
`/api/v1/agent/v2/jobs`, `/api/v1/agent/v3/jobs`, `/api/v1/agent/v4/jobs` carriers; atomic claim `FOR UPDATE SKIP
LOCKED`), runs them through its prober, and posts heartbeats (`POST /api/v1/agent/results`, the same ingest). Authentication — a bearer token:
a shared `pull.token` (catch-all), a per-region token (`pull.agents: [{region, token}]`, an agent sees only its own
region), **or** a DB token (issue/revoke without redeploy via `POST/DELETE /api/v1/agent-tokens`, global-admin). Liveness
of a pull region (for the picker and the "region without a worker" alert) — via agent heartbeat. Example: `docker/config.agent.yaml`.

**Production-grade properties of the pull transport:**
- **Long-poll (LISTEN/NOTIFY):** `GET /api/v1/agent/jobs` holds the request until a job appears (or 20s max-hold) instead of
  frequent polling — near-instant delivery, Postgres load → nearly zero, the transport stays plain HTTP
  (gRPC/SSE are deliberately not pulled in: they are justified only at thousands of agents/sub-second delivery).
- **Edge buffer:** on a connectivity outage the agent keeps results in a bounded in-memory ring and on reconnect
  re-sends them as a **historical backfill** (`POST /api/v1/agent/backfill`) — filling the SLA gap **without** running old
  events through alerting (no incident storm after the fact). Idempotent (unique `monitor_id, ts`).
- **Result scoping:** an agent cannot post another region's results (403).
- **Capability, declared per claim:** an agent declares what it can OPEN (`X-Cerbix-Credential-Envelope`) and
  what it can RUN (`X-Cerbix-Workflow-Kinds`, `<kind>@<version>` — FR-029) on every claim, not once at
  startup. A job may carry a required capability (`pull_jobs.workflow_kind`, NULL for everything any agent
  may run) and the claim only leases what it declared. That is what keeps a MIXED fleet honest: an agent
  that predates a monitor type never receives one, while still claiming every ordinary job.
- **Observability:** metrics `cerbix_pull_jobs_pending{region}` and `cerbix_pull_agent_lag_seconds{region}`. Page
  on **lag** (a stuck agent that heartbeats but doesn't drain the queue):

  ```yaml
  # Prometheus alert: a region has been accumulating jobs for more than 2 minutes
  - alert: CerbixPullRegionLagging
    expr: cerbix_pull_agent_lag_seconds > 120
    for: 2m
    labels: { severity: warning }
    annotations:
      summary: "Pull region {{ $labels.region }} is not draining its queue"
  ```

---

_Related documents:_ `project-description.md` (PRD), `decisions.md` (decision log D-0001…),
`traceability.md` (requirement→code/test), `runbook.md` (operations), `status.md` (checklist).
