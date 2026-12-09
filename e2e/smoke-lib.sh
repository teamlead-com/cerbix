# shellcheck shell=bash
# Sourced by the real-binary smokes (e2e/mac-smoke.sh, e2e/secret-inventory-smoke.sh).
#
# Two runs share a machine and its Docker daemon — two worktrees, two terminals, a run left behind by
# an interrupted one. Every name a run creates (container, database, role) therefore carries the run's
# own id, every port it listens on or publishes is free when it is taken, and its cleanup removes what
# the run created and nothing else (iter-0232 round 3 item 32). A fixed name made the second run drop
# the first one's database WITH (FORCE), remove its containers and fail to bind its ports.

# SMOKE_RUN is this run's id: the clock and the shell's pid, so two runs on one machine never draw the
# same one. It suffixes every container, database and role the run creates and labels its containers.
SMOKE_RUN="$(date +%s)_$$"

# The containers this run started, removed by smoke_cleanup_containers and by nothing else.
SMOKE_CONTAINERS=()

# smoke_free_port prints a TCP port of 127.0.0.1 that nothing accepts connections on at this moment.
# Another process can take it before the run binds it; smoke_serve sees that and draws again.
smoke_free_port() {
  local port
  for _ in $(seq 1 200); do
    port=$(( (RANDOM * 32768 + RANDOM) % 40000 + 20000 ))
    if ! (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
      echo "$port"
      return 0
    fi
  done
  echo "smoke: no free port on 127.0.0.1 after 200 draws" >&2
  return 1
}

# smoke_listens <pid> <port>: the process <pid> itself listens on <port> — not another process that
# took the port while this one failed to bind it. Without lsof: the process is alive and the port
# answers.
smoke_listens() {
  if command -v lsof >/dev/null 2>&1; then
    lsof -nP -a -p "$1" -iTCP:"$2" -sTCP:LISTEN >/dev/null 2>&1
  else
    kill -0 "$1" 2>/dev/null && curl -s -o /dev/null "http://127.0.0.1:$2/readyz"
  fi
}

# smoke_serve <pid-var> <port-var> <log> <writer> <binary> [serve args...] starts `<binary> serve` on a
# free port: <writer> <port> writes the configuration for that port and prints its path. A port taken
# between the draw and the bind ends the process with "address already in use"; the helper then draws
# another port, five times at most. On success the process's pid and port are in the named variables.
smoke_serve() {
  local pidvar=$1 portvar=$2 log=$3 writer=$4 bin=$5
  shift 5
  local port cfg pid
  for _ in 1 2 3 4 5; do
    port="$(smoke_free_port)" || return 1
    cfg="$("$writer" "$port")"
    "$bin" serve --config "$cfg" "$@" >"$log" 2>&1 &
    pid=$!
    for _ in $(seq 1 120); do
      kill -0 "$pid" 2>/dev/null || break
      if smoke_listens "$pid" "$port"; then
        printf -v "$pidvar" %s "$pid"
        printf -v "$portvar" %s "$port"
        return 0
      fi
      sleep 0.25
    done
    if kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
      echo "FAIL: cerbix serve did not listen on 127.0.0.1:$port within 30 s"
      cat "$log"
      return 1
    fi
    wait "$pid" 2>/dev/null || true
    if ! grep -qi "address already in use" "$log"; then
      echo "FAIL: cerbix serve exited before it listened"
      cat "$log"
      return 1
    fi
    echo "smoke: port $port was taken before cerbix bound it; drawing another" >&2
  done
  echo "FAIL: five ports in a row were taken before cerbix bound them"
  return 1
}

# smoke_host_port <container> <container-port> prints the host port Docker published for it.
smoke_host_port() {
  docker port "$1" "$2/tcp" | head -n1 | sed 's/.*://'
}

# smoke_postgres <user> <password>: the Postgres the run uses. A container the caller names in
# PG_CONTAINER is used as it is — the run creates and removes only its own database and role there.
# Otherwise the run starts one of its own, on a port Docker assigns, and removes it at the end. Sets
# PG_CONTAINER, PG_PORT and PG_OWN (1 when the container is the run's own).
smoke_postgres() {
  local user=$1 password=$2
  PG_OWN=0
  if [ -n "${PG_CONTAINER:-}" ]; then
    docker inspect "$PG_CONTAINER" >/dev/null 2>&1 || { echo "FAIL: PG_CONTAINER=$PG_CONTAINER does not exist"; return 1; }
  else
    PG_CONTAINER="cerbix-smoke-pg-$SMOKE_RUN"
    # Registered first: a run stopped while the container starts still removes it.
    SMOKE_CONTAINERS+=("$PG_CONTAINER")
    PG_OWN=1
    docker run -d --name "$PG_CONTAINER" --label "cerbix-smoke-run=$SMOKE_RUN" \
      -e POSTGRES_USER="$user" -e POSTGRES_PASSWORD="$password" \
      -p 127.0.0.1::5432 postgres:16-alpine >/dev/null
  fi
  # Through TCP inside the container: the image's first server, during its initialisation, listens
  # on the socket only and is then restarted.
  for _ in $(seq 1 120); do
    docker exec "$PG_CONTAINER" psql -h 127.0.0.1 -U "$user" -d postgres -Atc 'SELECT 1' >/dev/null 2>&1 && break
    sleep 0.5
  done
  docker exec "$PG_CONTAINER" psql -h 127.0.0.1 -U "$user" -d postgres -Atc 'SELECT 1' >/dev/null ||
    { echo "FAIL: Postgres in $PG_CONTAINER did not become ready"; return 1; }
  PG_PORT="$(smoke_host_port "$PG_CONTAINER" 5432)"
  [ -n "$PG_PORT" ] || { echo "FAIL: $PG_CONTAINER publishes no host port for 5432"; return 1; }
}

# smoke_container <name-prefix> <container-port> <image> [args...]: starts a container of this run's
# own, named <name-prefix>-<run id>, on a port Docker assigns. SMOKE_NAME and SMOKE_PORT hold its name
# and host port. Call it directly, not in $(...): the list of the run's containers must see it.
smoke_container() {
  SMOKE_NAME="$1-$SMOKE_RUN"
  local cport=$2
  shift 2
  SMOKE_CONTAINERS+=("$SMOKE_NAME")
  docker run -d --name "$SMOKE_NAME" --label "cerbix-smoke-run=$SMOKE_RUN" -p "127.0.0.1::$cport" "$@" >/dev/null
  SMOKE_PORT="$(smoke_host_port "$SMOKE_NAME" "$cport")"
}

# smoke_cleanup_containers removes the containers this run started, and no other.
smoke_cleanup_containers() {
  local c
  for c in "${SMOKE_CONTAINERS[@]+"${SMOKE_CONTAINERS[@]}"}"; do
    docker rm -f "$c" >/dev/null 2>&1 || true
  done
}
