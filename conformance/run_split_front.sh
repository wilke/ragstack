#!/usr/bin/env bash
# Tier B of docs/design/go-api-phase1.md 6.1 (step P22): the whole keyed
# conformance suite through the SPLIT FRONT, with the Go API answering the 16
# phase-1 operations and the Python API answering everything else, both on the
# same state.
#
#   conformance/run_split_front.sh [pytest args]
#
# How: this script does not copy the keyed runner. It runs
# conformance/run_authz_keyed.sh (keys, the four principals, the stub sidecar,
# provisioning, the vacuity check, the create-gate and gowe-guard boots, the
# redaction) with RAGSTACK_API_CMD pointing back at THIS script in `--serve`
# mode. Each boot the runner makes is then a pair plus a front:
#
#   1. a fresh state dir (mode 700) with SQLite registry, ACL and job stores;
#   2. the Python API on a free 127.0.0.1 port; it creates the SQLite schema and
#      runs its boot writes (ACL backfill), so it starts first;
#   3. the Go API (go/bin/ragstack-api) on a free port, on the same files;
#   4. split_front.py on the port the runner chose, routing by method and path.
#
# The suite runs with RAGSTACK_IMPL=go (the phase-1 operations) and
# RAGSTACK_WRITE_IMPL=python (everything else); conftest.py's `write_impl` and
# `served_by` fixtures make each implementation branch ask about the route it
# tests.
#
# Shared vector and text stores. In-memory stores live inside one process, so
# Python's writes would be invisible to Go. The plan's answer is real Qdrant and
# Elasticsearch (6.1: "Tier B needs real Qdrant and Elasticsearch"), which this
# script never starts: it takes their URLs and REFUSES without them.
#
# Env knobs:
#   SPLIT_FRONT_QDRANT_URL   scratch Qdrant both APIs use (required)
#   SPLIT_FRONT_ES_URL       scratch Elasticsearch both APIs use (required)
#   SPLIT_FRONT_SCRATCH_STORES=1
#                            required with the two URLs: says they are
#                            throwaway (CI service containers). The suite
#                            creates and PURGES collections; pointing it at a
#                            tenant's stores destroys data.
#   SPLIT_FRONT_STORES=memory
#                            instead of the two URLs: each process gets its
#                            own in-memory stores. NOT Tier B: Go cannot see
#                            what Python ingested, so every test that ingests
#                            and then reads through Go fails. It still proves
#                            the routing, the shared SQLite registry/ACL/job
#                            state, registry reload and the branch rewrite.
#   SPLIT_FRONT_DB           sqlite (default) | postgres. postgres is refused:
#                            the Go phase-1 readers refuse
#                            COLLECTION_STORE_BACKEND/USER_STORE_BACKEND/
#                            JOB_STORE_BACKEND=postgres (no driver yet, plan Q1).
#   RAGSTACK_GO_API          Go binary (default go/bin/ragstack-api; build it
#                            with `make build-go-api`)
#   PYTHON                   interpreter (default `python`)
#   AUTHZ_CONF_PORT          front port of the main boot (default: a free port
#                            above 30000; the runner also uses +1 and +2)
#   SPLIT_FRONT_LOG_DIR      keep each boot's python-<port>.log and go-<port>.log here
#   AUTHZ_CONF_SCOPE, AUTHZ_CONF_CREATE_GATE, AUTHZ_CONF_GOWE_GUARD
#                            as in run_authz_keyed.sh; defaults here: `.`, 1, 1
#
# Every process listens on 127.0.0.1, is started by pid and stopped by pid.
set -euo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"   # the conformance/ dir
REPO="$(cd "$HERE/.." && pwd)"
PYTHON="${PYTHON:-python}"
GO_API="${RAGSTACK_GO_API:-$REPO/go/bin/ragstack-api}"

# The triple is picked now, but +1 and +2 are bound only after the main suite,
# by which time thousands of outbound connections (front -> APIs, APIs -> stub)
# have taken ephemeral local ports; a pick inside the ephemeral range can be
# gone by then (EADDRINUSE on the gowe-guard boot, once in three runs). So pick
# BELOW that range: 30001 up to its low end.
free_port() {
  "$PYTHON" - <<'PY'
import random
import socket

try:
    with open("/proc/sys/net/ipv4/ip_local_port_range") as f:
        eph_lo = int(f.read().split()[0])
except (OSError, ValueError, IndexError):
    eph_lo = 32768
hi = max(eph_lo - 3, 30100)
for _ in range(200):
    p = random.randint(30001, hi)
    ok = True
    for q in (p, p + 1, p + 2):
        s = socket.socket()
        try:
            s.bind(("127.0.0.1", q))
        except OSError:
            ok = False
        finally:
            s.close()
    if ok:
        print(p)
        break
else:
    raise SystemExit("no free port triple found")
PY
}

# --------------------------------------------------------------------------- #
# --serve HOST PORT: one Python + Go + front triple (started by the runner)
# --------------------------------------------------------------------------- #
if [[ "${1:-}" == "--serve" ]]; then
  HOST="$2"
  FRONT_PORT="$3"
  [[ "$HOST" == "127.0.0.1" ]] || { echo "[split-front] refusing host $HOST: loopback only" >&2; exit 2; }
  STATE="$(mktemp -d -t split-front-state-XXXXXX)"
  chmod 700 "$STATE"
  PY_PID= GO_PID= FRONT_PID=
  stop_all() {
    for pid in "$FRONT_PID" "$GO_PID" "$PY_PID"; do
      [[ -n "$pid" ]] || continue
      kill "$pid" 2>/dev/null || true
      wait "$pid" 2>/dev/null || true
    done
    if [[ -n "${SPLIT_FRONT_ROUTE_LOG_DIR:-}" && -f "$STATE/routes.log" ]]; then
      cp "$STATE/routes.log" "$SPLIT_FRONT_ROUTE_LOG_DIR/routes-$FRONT_PORT.log" || true
    fi
    # Server logs survive the run only when asked for (they hold request lines,
    # never key values, but they are the operator's to keep).
    if [[ -n "${SPLIT_FRONT_LOG_DIR:-}" ]]; then
      for f in python go; do
        cp "$STATE/$f.log" "$SPLIT_FRONT_LOG_DIR/$f-$FRONT_PORT.log" 2>/dev/null || true
      done
    fi
    rm -rf "$STATE"
  }
  trap stop_all EXIT
  trap 'exit 0' TERM INT

  # Shared state: one set of SQLite files for both processes.
  #
  # One configuration for both: the suite registers models on
  # http://localhost:<port>, which Python's portless MODEL_URL_ALLOWLIST
  # default permits on any port and the Go API, by default, only on port 80
  # (it warns at boot). MODEL_URL_ALLOWLIST_PORTLESS_ANY is the Go setting a
  # switching tenant with portless entries sets; without it the two halves
  # run different policies and the comparison is about configuration.
  # Checked 2026-12-24 (after D3, one unbuildable entry no longer 503s the
  # listing): the suite is green WITHOUT it too, because no test reads a
  # collection on a localhost:<port> model through Go; they only create, list
  # and delete one. A vector/hybrid read of such a collection is where the two
  # policies differ (Go strict: 503 "collection configuration unavailable",
  # Python: calls the endpoint). Kept so a test that adds such a read compares
  # the implementations, not two allowlist policies. =false shows the strict rule.
  export MODEL_URL_ALLOWLIST_PORTLESS_ANY="${MODEL_URL_ALLOWLIST_PORTLESS_ANY:-true}"
  export COLLECTION_STORE_BACKEND=sqlite COLLECTION_STORE_PATH="$STATE/registry.db"
  export USER_STORE_BACKEND=sqlite USER_STORE_PATH="$STATE/acl.db"
  export JOB_STORE_BACKEND=sqlite JOB_STORE_PATH="$STATE/jobs.db"
  if [[ "${SPLIT_FRONT_STORES:-}" == "memory" ]]; then
    export VECTOR_BACKEND=memory TEXT_BACKEND=memory
  else
    # The runner pinned every store URL dead (boot_env.sh); these two are the
    # ones this run was explicitly given. Each boot gets its own default
    # collection and index name, so the runner's three boots do not share one.
    tag="split$FRONT_PORT"
    export VECTOR_BACKEND=qdrant QDRANT_URL="$SPLIT_FRONT_QDRANT_URL" QDRANT_COLLECTION="$tag"
    export TEXT_BACKEND=elasticsearch ELASTICSEARCH_URL="$SPLIT_FRONT_ES_URL" ELASTICSEARCH_INDEX="$tag"
  fi

  read -r PY_PORT GO_PORT < <("$PYTHON" - <<'PY'
import socket

socks = [socket.socket() for _ in range(2)]
for s in socks:
    s.bind(("127.0.0.1", 0))
print(*(s.getsockname()[1] for s in socks))
for s in socks:
    s.close()
PY
)

  wait_health() {  # $1 port $2 pid $3 log $4 name
    for _ in $(seq 1 80); do
      curl -sf -m 2 "http://127.0.0.1:$1/health" >/dev/null 2>&1 && return 0
      if ! kill -0 "$2" 2>/dev/null; then
        echo "[split-front] the $4 API exited during boot:" >&2
        cat "$3" >&2
        return 1
      fi
      sleep 0.25
    done
    echo "[split-front] the $4 API did not become healthy:" >&2
    cat "$3" >&2
    return 1
  }

  "$PYTHON" -m uvicorn ragstack.api.main:app --host 127.0.0.1 --port "$PY_PORT" \
    >"$STATE/python.log" 2>&1 &
  PY_PID=$!
  wait_health "$PY_PORT" "$PY_PID" "$STATE/python.log" Python

  "$GO_API" --host 127.0.0.1 --port "$GO_PORT" >"$STATE/go.log" 2>&1 &
  GO_PID=$!
  wait_health "$GO_PORT" "$GO_PID" "$STATE/go.log" Go

  "$PYTHON" "$HERE/split_front.py" --go "http://127.0.0.1:$GO_PORT" \
    --python "http://127.0.0.1:$PY_PORT" --port "$FRONT_PORT" \
    --route-log "$STATE/routes.log" &
  FRONT_PID=$!
  echo "[split-front] front :$FRONT_PORT -> go :$GO_PORT (pid $GO_PID), python :$PY_PORT (pid $PY_PID)" >&2
  # Wait on the children; a TERM from the runner interrupts `wait` and runs
  # stop_all through the EXIT trap. A child that dies ends the triple.
  set +e
  wait -n "$PY_PID" "$GO_PID" "$FRONT_PID"
  echo "[split-front] a member of the triple exited; stopping the rest" >&2
  for f in python go; do echo "--- $f.log (tail)" >&2; tail -20 "$STATE/$f.log" >&2; done
  exit 1
fi

# --------------------------------------------------------------------------- #
# Preconditions
# --------------------------------------------------------------------------- #
die() { echo "[split-front] REFUSING: $*" >&2; exit 2; }

case "${SPLIT_FRONT_DB:-sqlite}" in
  sqlite) ;;
  postgres)
    die "SPLIT_FRONT_DB=postgres: the Go phase-1 API refuses a Postgres registry, ACL" \
        "and job store (go/internal/tenantapi/{registry,aclstore,jobstore}/store.go:" \
        "no Postgres driver, plan Q1). Tier B on postgres waits for that reader." ;;
  *) die "SPLIT_FRONT_DB must be sqlite or postgres, got '${SPLIT_FRONT_DB}'" ;;
esac

MODE=
if [[ "${SPLIT_FRONT_STORES:-}" == "memory" ]]; then
  [[ -z "${SPLIT_FRONT_QDRANT_URL:-}${SPLIT_FRONT_ES_URL:-}" ]] \
    || die "SPLIT_FRONT_STORES=memory and store URLs together: pick one"
  MODE=memory
  echo "[split-front] SPLIT_FRONT_STORES=memory: each process has its OWN in-memory" >&2
  echo "[split-front] vector and text store. This is NOT Tier B: data Python ingests" >&2
  echo "[split-front] is invisible to Go, and the tests that read it back through Go are skipped." >&2
else
  [[ -n "${SPLIT_FRONT_QDRANT_URL:-}" && -n "${SPLIT_FRONT_ES_URL:-}" ]] || die \
    "Tier B needs a Qdrant and an Elasticsearch both APIs can share (plan 6.1);" \
    "set SPLIT_FRONT_QDRANT_URL and SPLIT_FRONT_ES_URL to SCRATCH instances" \
    "(the CI job's service containers) with SPLIT_FRONT_SCRATCH_STORES=1, or" \
    "SPLIT_FRONT_STORES=memory for the reduced local run. This script starts no store."
  [[ "${SPLIT_FRONT_SCRATCH_STORES:-}" == "1" ]] || die \
    "SPLIT_FRONT_SCRATCH_STORES=1 is required with store URLs: the suite creates and" \
    "purges collections there, so they must be throwaway instances."
  for u in "$SPLIT_FRONT_QDRANT_URL" "$SPLIT_FRONT_ES_URL"; do
    curl -sf -m 5 -o /dev/null "$u" || die "store $u does not answer"
  done
  # The acknowledgement alone is one typo away from a store somebody uses:
  # a store that already holds data is refused, whatever was acknowledged.
  n="$(curl -sf -m 10 "${SPLIT_FRONT_QDRANT_URL%/}/collections" \
        | "$PYTHON" -I -c 'import json,sys; print(len(json.load(sys.stdin)["result"]["collections"]))')" \
    || die "cannot list the collections of $SPLIT_FRONT_QDRANT_URL"
  [[ "$n" == "0" ]] || die "$SPLIT_FRONT_QDRANT_URL holds $n collections: not a scratch instance, refusing"
  n="$(curl -sf -m 10 "${SPLIT_FRONT_ES_URL%/}/_cat/indices?format=json&expand_wildcards=open,closed" \
        | "$PYTHON" -I -c 'import json,sys; print(sum(1 for i in json.load(sys.stdin) if not i["index"].startswith(".")))')" \
    || die "cannot list the indices of $SPLIT_FRONT_ES_URL"
  [[ "$n" == "0" ]] || die "$SPLIT_FRONT_ES_URL holds $n indices: not a scratch instance, refusing"
  MODE=stores
fi

[[ -x "$GO_API" ]] || die "no Go API binary at $GO_API (make build-go-api)"
command -v curl >/dev/null || die "curl is required"

export AUTHZ_CONF_PORT="${AUTHZ_CONF_PORT:-$(free_port)}"
export AUTHZ_CONF_SCOPE="${AUTHZ_CONF_SCOPE:-.}"
export AUTHZ_CONF_CREATE_GATE="${AUTHZ_CONF_CREATE_GATE:-1}"
export AUTHZ_CONF_GOWE_GUARD="${AUTHZ_CONF_GOWE_GUARD:-1}"
export AUTHZ_CONF_READONLY=0
export RAGSTACK_IMPL=go RAGSTACK_WRITE_IMPL=python
export RAGSTACK_API_CMD="$HERE/run_split_front.sh --serve {host} {port}"
export PYTHON RAGSTACK_GO_API="$GO_API" SPLIT_FRONT_STORES="${SPLIT_FRONT_STORES:-}"
export SPLIT_FRONT_QDRANT_URL="${SPLIT_FRONT_QDRANT_URL:-}" SPLIT_FRONT_ES_URL="${SPLIT_FRONT_ES_URL:-}"
ROUTES="$(mktemp -d -t split-front-routes-XXXXXX)"
trap 'rm -rf "$ROUTES"' EXIT
export SPLIT_FRONT_ROUTE_LOG_DIR="$ROUTES"

echo "[split-front] mode=$MODE db=sqlite front=127.0.0.1:$AUTHZ_CONF_PORT go=$GO_API" >&2
status=0
"$HERE/run_authz_keyed.sh" "$@" || status=$?

# Which side answered how much: a run in which Go answered nothing proves nothing.
for f in "$ROUTES"/routes-*.log; do
  [[ -f "$f" ]] || continue
  go_n="$(grep -c '^go ' "$f" || true)"
  py_n="$(grep -c '^python ' "$f" || true)"
  echo "[split-front] boot :${f##*/routes-}: go answered $go_n requests, python $py_n" >&2
  if [[ "${f##*/routes-}" == "$AUTHZ_CONF_PORT.log" ]] && [[ "$go_n" -eq 0 || "$py_n" -eq 0 ]]; then
    echo "[split-front] FAIL: on the main boot one side answered nothing; the split was not exercised" >&2
    status=1
  fi
done
exit "$status"
