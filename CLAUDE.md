# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is

cerbix — self-hosted, multi-tenant **service reliability platform** (D-0174, the positioning that supersedes "uptime & SLA monitoring"): a Service declares what its reliability MEANS in versioned definitions, cerbix measures that from its own checks, withholds any number it cannot defend, and drives the response — incidents, dependency impact, status pages, on-call escalation, a release gate and change intelligence. Not an observability platform: it ingests no external telemetry. One static Go binary embeds the Vue 3 SPA, REST API, and goose migrations. Monorepo: the Go module at the repo root (`cmd/`, `internal/`, Go 1.26), `frontend/` (Vue 3 + Vite + TS), `docs/`, `docker/`, `openapi.yaml` (source of truth for the API). Module path `github.com/teamlead-com/cerbix` matches the GitHub repo, so `go install github.com/teamlead-com/cerbix/cmd/cerbix@latest` works.

## Commands

### Backend (from the repo root)

```bash
go build -buildvcs=false ./...        # -buildvcs=false: repo may be a non-git checkout
go vet ./...
make fmt-check                        # gofmt over the git-tracked .go files only (`gofmt -l .` also walks .cache/go-mod)
make docs-check                       # living docs may not cite a file or Test* name the tree lacks

# Store/integration tests are DB-gated: they SKIP without this env var.
export CERBIX_TEST_DATABASE_DSN="postgres://cerbix:cerbix@localhost:5432/cerbix_test?sslmode=disable"
go test -race -count=1 -timeout 40m ./...              # full suite; `make race` does the same
# -timeout 40m is REQUIRED, not padding: internal/store takes ~18 min under -race (1065–1106 s
# measured alone, 2026-11-02; ~25 min when two runs share the machine) and
# blows go test's 10 m per-package default, dying as "panic: test timed out" on whichever
# test was running — which sends the reader after the wrong bug.
go test ./internal/store/ -run TestName -count=1 -v   # single test
```

`make race-both` runs that suite in **both storage modes at once** on two throwaway containers
(TimescaleDB and plain `postgres:16-alpine`, fsync off, data on tmpfs) and removes them afterwards:
~9.5 min wall for both modes on a 10-core machine (measured 2026-11-14), against ~25–35 min for two
sequential runs on the dev Postgres. It needs no `CERBIX_TEST_DATABASE_DSN` and never touches the
dev database. `make race-both RACE_PKGS=./internal/store/` narrows it; logs land in `.cache/race/`.

Test DB discipline:
- **Never point tests at the dev `cerbix` DB** — tests run `TruncateAll`. Use `cerbix_test`.
- Migrations auto-apply in test helpers (`Migrate → Open → TruncateAll`). After **changing** an already-applied migration file, drop and recreate `cerbix_test` — except for `internal/store`, `internal/testdb`, `internal/fileprovider/runtime`, `internal/scheduler`, `internal/prober` and `internal/appmux`: each of their test runs creates, migrates (where it needs the schema) and drops a database of its own on the same server (`testdb.RunInOwnDatabase`; a later run drops a killed run's leftovers older than 24 h; the test role needs CREATEDB). For every other DB-gated package it still applies.
- The dev compose Postgres is `timescale/timescaledb` and its extension lives in `template1`, so a fresh `cerbix_test` runs the suite in **hypertable mode**. Storage is adaptive (migration 00043); changes touching `heartbeats`/retention must pass in **both modes** — to cover **declarative-partition mode**, spin a throwaway plain `postgres:16-alpine` on another port for the second run.

### Frontend (from `frontend/`) — no local node; use docker

```bash
# `--user` is not optional. Without it the container writes dist/ and node_modules/ as ROOT, and the
# next `make spa-snapshot` dies with `EACCES ... unlink '/app/dist/assets/...'`, because its own
# `npm ci` cannot delete what root wrote. `npm_config_cache` goes with it: a non-root uid has no
# writable HOME in this image, and npm fails on its default cache path.
docker run --rm --user "$(id -u):$(id -g)" -e npm_config_cache=/tmp/.npm -v "$PWD":/app -w /app node:22-alpine sh -c "npm run build"   # vue-tsc + vite (run-p type-check build-only)
# Tests (vitest + jsdom) need the WHOLE repository: six specs read files outside frontend/ —
# internal/domain/testdata/*.json (canaryEncoding, canaryBounds, canaryWorkflow.seam, monitorBounds,
# expectedRunBounds) and docs/ + README.md (brandAssets); with only frontend/ mounted they fail. So the
# repo root is mounted at /repo and `npm test` runs from /repo/frontend:
docker run --rm --user "$(id -u):$(id -g)" -e npm_config_cache=/tmp/.npm -v "$PWD/..":/repo -w /repo/frontend node:22-alpine sh -c "npm ci && npm test"
# After ANY openapi.yaml change — regenerate the TS schema:
docker run --rm --user "$(id -u):$(id -g)" -e npm_config_cache=/tmp/.npm -v "$PWD":/app -v "$PWD/../openapi.yaml":/openapi.yaml -w /app node:22-alpine npm run gen:api

# If a tree was ALREADY built as root, one cleanup is needed before any of the three commands above
# (build, tests, gen:api) or `make spa-snapshot` can work. The ids MUST expand on the host — inside
# `sh -c '...'` they would expand in the container, where `id -u` is 0, and the chown would hand the
# tree back to root:
docker run --rm -v "$PWD":/app alpine chown -R "$(id -u):$(id -g)" /app/dist /app/node_modules
```

**After ANY frontend change, from the repo root: `make spa-snapshot`.** The Docker image builds
the SPA itself and REPLACES the committed `internal/web/dist`, so a stale snapshot is invisible
on every `make dev-*` path — but `go build` / `go install .../cmd/cerbix@latest` embed exactly
what is committed there, and it silently served a three-week-old UI until iter-0149. The target
restores `assets/placeholder.txt` (a fixture `internal/web/web_test.go` asserts through, not
build output).

### E2E (from repo root) — Playwright in docker, against a LIVE stack

```bash
# Canonical single-stack gate starts the required SSO and mail dependencies, plus the provider stub
# `phonestub` (compose profile `phone`, :8026): the generic SMS gateway of e2e/tests/phone-alerts.spec.ts,
# and Twilio for phone-alerts-b.spec.ts (cerbix gets CERBIX_TELEPHONY_TWILIO_API_BASE=http://phonestub:8026;
# the stub signs replies, keypresses and status callbacks back), and phone-alerts-c.spec.ts's gateways and
# fallback webhook at their own paths. The three files share it: never in parallel.
make dev-up                           # also runs e2e/seed/e2e-phone-reset.sql: deletes the phone numbers and
                                      # code rows of the dev admin and of the Keycloak test user
make dev-test                         # 112 pass + 1 skip (no file-managed monitor in this stack) as of iter-0219.
                                      # The dev stack runs with `ledger.carrier_enabled: true` (D-0244) and the
                                      # target DERIVES CERBIX_LEDGER_CARRIER from docker/config.dev.yaml, so the
                                      # generation-4 path is exercised by the ordinary gate rather than by hand.

# Advanced targeted run against that same local stack:
CERBIX_TOPOLOGY=single CERBIX_URL=http://localhost:8080 ./e2e/run.sh tests/monitors.spec.ts
```

The suite signs in ONCE (local logins are rate-limited — never add per-test logins;
reuse the stored session, and never call `/auth/logout` from a spec that shares it).
Tests create `e2e-`prefixed entities and clean them up — dev stacks only.

### Image & stacks (from repo root)

```bash
make dev-init              # once, fresh base broker volume only
make dev-build             # multi-stage SPA + Go image
make dev-up                # role=all :8080 + SSO + mail + phonestub :8026
make dev-test              # browser suite; idle-provider MaC UI assertion may skip
make dev-down              # stop single before switching topology
make dev-up-distributed    # scheduler + api :8082 + worker; one explicit migration first
make dev-test-distributed  # targeted distributed-role/prober smoke
make dev-down              # no -v; base named volumes survive

make geo-init              # once, fresh geo broker volume only (separate image pin)
make geo-build
make geo-up-all            # central + geo1 AMQP worker + geo2 pull agent
make geo-test
make geo-down              # no -v; geo named volumes survive
# docker/docker-compose.prod.yml — prod role=all, secrets from docker/.env (see .env.prod.example)
```

Base and geo use different env files because they own different retained RabbitMQ volumes.
Make fails on conflicting live topologies and never performs broker upgrades.

Dev login: `admin@cerbix.local` / `devpassword123` (local auth; Keycloak on :8081 optional).

## Architecture (the parts that span multiple files)

**One binary, five roles** (`--role` flag, wired in `internal/cli/cli.go`): `all` (inproc, dev), `api` (REST/SSE/SPA + ingest + outbox), `scheduler` (leader via Postgres advisory lock), `worker` (DB-less AMQP prober pool), `agent` (DB-less **and** broker-less HTTP-pull prober). Transport is the `Dispatcher` abstraction (`internal/dispatch`): `inproc` for dev, AMQP per-region queues `checks.jobs.<region>` for prod.

**Region affinity is strict by design**: a monitor belongs to ONE region; private targets are only reachable from their region's prober. No fallback to core anywhere (test-connection included — no worker/agent in region → 502). Regions without a broker use the **pull transport**: scheduler enqueues into `pull_jobs` (DB queue, `FOR UPDATE SKIP LOCKED` claim), agents poll over HTTPS with long-poll via `pg_notify`/`store.PullNotifier`. Test-connection mirrors the job transport per region (AMQP direct-reply-to vs `pull_tests` table).

**Correctness spine — transactional outbox** (`internal/outbox` + `outbox_events`): heartbeat insert, status flip (`RecordCheckStatus`, confirmation counter + maintenance suppression), and the notification event commit in ONE transaction; the worker delivers with retry/backoff/dead-letter. All alert-suppression logic lives at **delivery time** in the outbox worker (escalation flat-down, dependency-graph `DownAncestors` — fail-open, instance-wide silence). Facts always keep recording; only delivery is muted.

**Scheduler leader loop** (`internal/scheduler`): in-memory snapshot (refresh 15s) + `nextRun` map; sub-tick cadences for rollup/retention/renotify/burn-eval/SLA-reports/region-worker alerts/escalations. Confirm-phase acceleration is push-based: `RecordCheckStatus` NOTIFYs `monitor_confirm`, `store.ConfirmNotifier` wakes the leader (snapshot refresh is the fallback).

**Storage is adaptive** (`store.detectTimescale` at Open): timescaledb present → `heartbeats` is a hypertable (chunks on demand, compression, retention via `drop_chunks`); absent → declarative daily partitions + DEFAULT partition (inserts never lose data) managed by `EnsureHeartbeatPartitions`/`PurgeOldHeartbeats`. Do not assume one mode in store code — branch on `s.timescale`.

**Settings resolve DB → config → defaults** (`internal/settings`, singleton `instance_settings`): OIDC, SMTP, branding, auth policy, alerting silence, monitor defaults are all live-reconfigurable from the UI and **override** the YAML after first save. The YAML is a bootstrap seed; `config.Load` expands `${ENV_VARS}` (prod secrets come from compose `.env`).

**Secrets at rest and in dispatch** (FR-020, D-0155/D-0160): project secrets live in
`project_secrets`, AEAD-bound to `(project_id, secret_id)`; monitors reference them by NAME
via `*_ref`, normalized into `monitor_secret_refs`. **Two keyrings, never shared**:
`security.encryption_key` is the at-rest master and never leaves core; `security.dispatch`
holds per-region keys that executors use to open a `credential_envelope`. Reads are
decrypt-free by SCHEMA (`scanMonitorNoSecrets`), not by post-hoc redaction. Every executor
path crosses ONE gate, `dispatch.ValidateAndMaterialize`, which takes the carrier generation
out of band and refuses a missing, stripped, empty or schema-forbidden credential before any
connection to the target. Legacy inline credentials still ride generation-1 carriers
unchanged, which is what keeps `secrets.enabled: false` meaning "nothing else changes".

### Change-pattern gotchas

- `store/monitors.go` `monitorColumns` is a const shared by every monitor SELECT and includes a correlated `depends_on` aggregate; new columns append at the end **and** to `scanMonitor` in exactly that order, plus Create/Update SQL.
- `outbox_events.topic` has a whitelist CHECK — a new topic needs a migration (see 00042) + a case in the outbox worker + its fakes (`internal/outbox/outbox_test.go`, `internal/api/api_test.go` fakeStore, `internal/scheduler/scheduler_test.go` fakeStore all implement store interfaces and break compilation on interface growth — that's intentional).
- Migrations: goose, embedded (`//go:embed migrations/*.sql`), auto-applied on startup by every role. One is Go code: 00128 (`internal/store/migration00128.go`, registered with goose; no `.sql` file) — it is frozen at schema 128 and must call no store function that follows the schema (`TestMigration00128IsFrozenAtSchema128`); a rollback past it first needs `DELETE FROM goose_db_version WHERE version_id = 128` (`docs/runbook.md`). `-- +goose NO TRANSACTION` + guarded idempotent DO-blocks is the pattern for conditional/DDL-heavy migrations (see 00043). Never attempt `CREATE EXTENSION timescaledb` in a migration (FATAL without preload).
- API errors: `writeError(w, status, msg)` → `{"error": msg}`; handlers are mounted behind session-auth middleware except `PublicRouter` (status pages) and `AgentRouter` (agent-token auth, region-scoped).
- Idempotency markers: system incident_updates use unique prefixes (`⚡ Context:`, `⏸ Suppressed:`) as insert guards — reuse the pattern for new system notes.

## Documentation process (spec-before-code, enforced by convention)

Docs are in **English**. Every feature follows: a spec in `docs/specs/func-*.md` → (if the feature has any SPA surface: an approved UI mock **before** writing frontend code) → implementation → `-race` + E2E on a live stack → iteration report `docs/iterations/iter-NNNN.md` + decision record `docs/decisions.md` (`D-NNNN`, next free number) + a row in `docs/traceability.md` (+ `docs/overview.md` when behavior/stack changes).

On closing an iteration, before the commit: add its user-visible effect to `CHANGELOG.md` under `## [vX.Y.Z] - Unreleased` (or state in the iteration report why it has none). On release, replace `Unreleased` with the date.
