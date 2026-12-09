#!/usr/bin/env bash
# Monitoring-as-Code no-restart real-binary smoke (spec func-monitoring-as-code §18.4).
# Proves the live file provider inside `cerbix serve --role all` reconciles the FULL lifecycle
# WITHOUT restarting the process: create → scheduler executes the file-managed monitor →
# semantic update (generation bump, same DB id) → last-known-good on invalid input →
# orphan-disable (no hard delete) → restore (same DB id AND same push token). Uses a throwaway
# database of this run's own; never touches dev data. Requires Docker and `go`.
#
# Postgres: the container named in PG_CONTAINER (its user PG_USER, password PG_PASSWORD), where
# the run creates and finally drops a database of its own; without PG_CONTAINER the run starts a
# container of its own and removes it. Every name and port is this run's own (e2e/smoke-lib.sh), so
# two runs at once — two worktrees — do not meet.
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck source=e2e/smoke-lib.sh
. e2e/smoke-lib.sh
PG_USER="${PG_USER:-cerbix}"
PG_PASSWORD="${PG_PASSWORD:-cerbix}"
DSN_DB="cerbix_mac_smoke_$SMOKE_RUN"
D="$(mktemp -d)"; mkdir -p "$D/mon.d"
PID=""
PG_OWN=0

cleanup() {
  local rc=$?
  if [ -n "$PID" ]; then kill "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true; fi
  # Only what this run created: its own container, or — in a container it was handed — its own database.
  if [ "$PG_OWN" = 0 ] && [ -n "${PG_CONTAINER:-}" ]; then
    docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d postgres -c "DROP DATABASE IF EXISTS $DSN_DB WITH (FORCE)" >/dev/null 2>&1 || true
  fi
  smoke_cleanup_containers
  if [ "$rc" = 0 ]; then rm -rf "$D"; else echo "smoke: the run's files and logs are in $D"; fi
}
trap cleanup EXIT

smoke_postgres "$PG_USER" "$PG_PASSWORD"
go build -buildvcs=false -o "$D/cerbix" ./cmd/cerbix
docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d postgres -c "CREATE DATABASE $DSN_DB" >/dev/null

# write_config <port>: the configuration of `cerbix serve` listening on <port>; prints its path.
write_config() {
  cat > "$D/config.yaml" <<YAML
server: {listen: "127.0.0.1:$1"}
database: {dsn: "postgres://$PG_USER:$PG_PASSWORD@127.0.0.1:$PG_PORT/$DSN_DB?sslmode=disable"}
log: {level: info}
providers:
  file:
    platform:
      directory: $D/mon.d
      debounce: 200ms
      resync_interval: 5s
      orphan_grace_period: 0s
      scope: {type: instance}
YAML
  echo "$D/config.yaml"
}
# migrate binds nothing; the listen address only has to be valid.
"$D/cerbix" migrate --config "$(write_config "$(smoke_free_port)")" >/dev/null
docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d "$DSN_DB" -c \
  "INSERT INTO organizations (slug,name) VALUES ('acme','Acme'); INSERT INTO projects (org_id,slug,name) SELECT id,'payments','Payments' FROM organizations WHERE slug='acme';" >/dev/null
PSQL(){ docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d "$DSN_DB" -tAc "$1" | tr -d '[:space:]'; }
# wait_for <expected> <sql> <label> [tries]
wait_for(){ local want="$1" sql="$2" label="$3" tries="${4:-40}"; for _ in $(seq 1 "$tries"); do [ "$(PSQL "$sql")" = "$want" ] && return 0; sleep 0.5; done; echo "FAIL $label: got '$(PSQL "$sql")', want '$want'"; exit 1; }

# The good bundle: an http monitor (scheduler will probe it) + a push monitor (server-minted
# token; used to prove token preservation across orphan→restore).
# args: <api-name> [target]. Short interval so scheduler-exec / config-propagation is observable.
write_good(){ local apiname="$1"; local tgt="${2:-https://x}"; printf 'format: 1\norganization: acme\nproject: payments\nmonitors:\n  api: {name: %s, type: http, target: %s, interval: 10s, timeout: 5s}\n  ping: {name: Ping, type: push, interval: 60s}\n' "$apiname" "$tgt" > "$D/mon.d/p.yaml"; }

smoke_serve PID PORT "$D/serve.log" write_config "$D/cerbix"
for _ in $(seq 1 20); do curl -sf "http://127.0.0.1:$PORT/readyz" >/dev/null 2>&1 && break; sleep 0.5; done; sleep 2

# 1) CREATE — both monitors appear.
write_good API
wait_for 2 "SELECT count(*) FROM monitors" "create"
MID_HTTP="$(PSQL "SELECT id FROM monitors WHERE name='API'")"
MID_PUSH="$(PSQL "SELECT id FROM monitors WHERE type='push'")"
PUSH_HASH1="$(PSQL "SELECT push_token_hash FROM monitors WHERE id='$MID_PUSH'")"
GEN1="$(PSQL "SELECT generation FROM file_provider_bundles WHERE provider_id='platform'")"
[ -n "$MID_HTTP" ] && [ -n "$MID_PUSH" ] && [ -n "$PUSH_HASH1" ] || { echo "FAIL create: missing ids/token"; exit 1; }

# 2) SCHEDULER EXEC — the inproc scheduler picks up the file-managed http monitor (via the
#    monitor_config_changed NOTIFY) and probes it; a heartbeat row is written.
for _ in $(seq 1 50); do [ "$(PSQL "SELECT count(*) FROM heartbeats WHERE monitor_id='$MID_HTTP'")" -gt 0 ] 2>/dev/null && break; sleep 0.5; done
[ "$(PSQL "SELECT count(*) FROM heartbeats WHERE monitor_id='$MID_HTTP'")" -gt 0 ] || { echo "FAIL scheduler-exec: no heartbeat for file-managed monitor"; exit 1; }

# 3) UPDATE — a semantic change (rename) applies IN PLACE: same DB id, new name, generation bumps.
write_good API2
wait_for API2 "SELECT name FROM monitors WHERE id='$MID_HTTP'" "update-name"
[ "$(PSQL "SELECT count(*) FROM monitors")" = "2" ] || { echo "FAIL update: monitor was recreated, not updated in place"; exit 1; }
GEN2="$(PSQL "SELECT generation FROM file_provider_bundles WHERE provider_id='platform'")"
[ "$GEN2" -gt "$GEN1" ] || { echo "FAIL update: generation did not advance ($GEN1 -> $GEN2)"; exit 1; }

# 3b) CONFIG/TARGET CHANGE PROPAGATES — a target change bumps execution_revision (config
#     committed + monitor_config_changed NOTIFY) and the scheduler keeps executing the monitor
#     with the new config (a fresh heartbeat lands after the change). This proves the NOTIFY has
#     a listener (the ConfigNotifier→scheduler snapshot reload), not just the 15s fallback.
REV1="$(PSQL "SELECT execution_revision FROM monitors WHERE id='$MID_HTTP'")"
HB1="$(PSQL "SELECT count(*) FROM heartbeats WHERE monitor_id='$MID_HTTP'")"
write_good API2 https://y
for _ in $(seq 1 30); do [ "$(PSQL "SELECT execution_revision FROM monitors WHERE id='$MID_HTTP'")" -gt "$REV1" ] 2>/dev/null && break; sleep 0.5; done
REV2="$(PSQL "SELECT execution_revision FROM monitors WHERE id='$MID_HTTP'")"
[ "$REV2" -gt "$REV1" ] || { echo "FAIL config-change: target change did not bump execution_revision ($REV1 -> $REV2)"; exit 1; }
for _ in $(seq 1 40); do [ "$(PSQL "SELECT count(*) FROM heartbeats WHERE monitor_id='$MID_HTTP'")" -gt "$HB1" ] 2>/dev/null && break; sleep 0.5; done
[ "$(PSQL "SELECT count(*) FROM heartbeats WHERE monitor_id='$MID_HTTP'")" -gt "$HB1" ] || { echo "FAIL config-change: scheduler did not execute the monitor after the config change"; exit 1; }

# 4) LAST-KNOWN-GOOD — invalid input must NOT orphan/disable/mutate the live monitors.
GEN_PRE_LKG="$(PSQL "SELECT generation FROM file_provider_bundles WHERE provider_id='platform'")"
printf 'format: 1\n  this: [is not: valid yaml\n' > "$D/mon.d/p.yaml"
sleep 6   # > resync_interval + debounce: the bad bundle is scanned and rejected
[ "$(PSQL "SELECT name FROM monitors WHERE id='$MID_HTTP'")" = "API2" ] || { echo "FAIL LKG: last-known-good name was lost on invalid input"; exit 1; }
[ "$(PSQL "SELECT count(*) FROM monitors WHERE enabled")" = "2" ] || { echo "FAIL LKG: invalid input disabled live monitors"; exit 1; }
[ "$(PSQL "SELECT generation FROM file_provider_bundles WHERE provider_id='platform'")" = "$GEN_PRE_LKG" ] || { echo "FAIL LKG: rejected bundle advanced the generation"; exit 1; }

# restore a valid bundle (identical to last good, target https://y) → clean re-apply, intact.
write_good API2 https://y
wait_for applied "SELECT status FROM file_provider_bundles WHERE provider_id='platform'" "recover-applied"

# 5) ORPHAN-DISABLE — removing the file disables (never hard-deletes) both owned monitors.
rm -f "$D/mon.d/p.yaml"
wait_for 0 "SELECT count(*) FROM monitors WHERE enabled" "orphan-disable"
[ "$(PSQL "SELECT count(*) FROM monitors")" = "2" ] || { echo "FAIL orphan: monitors were hard-deleted"; exit 1; }

# 6) RESTORE — re-adding the same source restores in place: SAME DB ids AND SAME push token.
write_good API2 https://y
wait_for 2 "SELECT count(*) FROM monitors WHERE enabled" "restore-enable"
[ "$(PSQL "SELECT id FROM monitors WHERE type='push'")" = "$MID_PUSH" ] || { echo "FAIL restore: push monitor got a new DB id"; exit 1; }
[ "$(PSQL "SELECT id FROM monitors WHERE type='http'")" = "$MID_HTTP" ] || { echo "FAIL restore: http monitor got a new DB id"; exit 1; }
[ "$(PSQL "SELECT push_token_hash FROM monitors WHERE id='$MID_PUSH'")" = "$PUSH_HASH1" ] || { echo "FAIL restore: push token was NOT preserved across orphan→restore"; exit 1; }

# 7) NO RESTART — the whole lifecycle ran in one live process.
kill -0 $PID || { echo "FAIL: process restarted during the lifecycle"; exit 1; }
echo "PASS: create + scheduler-exec + in-place update (gen bump) + config-change propagation (revision bump + fresh heartbeat) + last-known-good + orphan-disable + restore (same id & push token), NO process restart"
