#!/bin/sh
# scripts/schema-baseline-proof.sh: what the v280 schema baseline and step 281
# do to a real gateway binary. Throwaway state only: a temp HOME, config, state
# and data folder, and a listener on 127.0.0.1:0.
#
#   1. An empty data folder gets a version 281 store (the 280 baseline, then
#      step 281).
#   2. A file at 280 is upgraded to 281, and the upgrade keeps a backup.
#   3. A file at 279 or 261 is refused untouched, and the message names
#      v0.6.81 as the release that can upgrade it.
#
# Prints one line per step and the startup line the owner sees. Run it with
# `sh scripts/schema-baseline-proof.sh`.
set -u

cd "$(dirname "$0")/.."
GO="${GO:-go}"
T="$(mktemp -d "${TMPDIR:-/tmp}/agent-net-baseline.XXXXXX")"
PID=""
FAILS=0

cleanup() {
  if [ -n "$PID" ]; then kill "$PID" 2>/dev/null; wait "$PID" 2>/dev/null; fi
  if [ -z "${KEEP:-}" ]; then rm -rf "$T"; else echo "kept $T"; fi
}
trap cleanup EXIT

say() { echo; echo "=== $*"; }
check() { # check DESCRIPTION CONDITION-COMMAND...
  local d="$1"; shift
  if "$@"; then echo "PASS: $d"; else echo "FAIL: $d"; FAILS=$((FAILS + 1)); fi
}
fail() { echo "FAIL: $*"; FAILS=$((FAILS + 1)); }
contains() { grep -qF -- "$2" "$1"; }
lacks_path() { [ ! -e "$1" ]; }

env_run() { # env_run DATA_DIR...
  AGENT_NET_CONFIG_DIR="$T/config" AGENT_NET_STATE_DIR="$T/state" \
  AGENT_NET_CLAUDE_SESSIONS_DIR="$T/claude" HOME="$T/home" \
    "$T/agent-net" gateway --listen 127.0.0.1:0 --data "$1"
}

# start_wait DATA_DIR LOG starts the gateway and waits for its startup line.
start_wait() {
  env_run "$1" >"$2" 2>&1 &
  PID=$!
  local i=0
  while [ "$i" -lt 300 ]; do
    if grep -q 'event=gateway.started' "$2" 2>/dev/null; then return 0; fi
    if ! kill -0 "$PID" 2>/dev/null; then return 1; fi
    sleep 0.1
    i=$((i + 1))
  done
  return 1
}

stop() {
  if [ -n "$PID" ]; then
    kill "$PID" 2>/dev/null
    wait "$PID" 2>/dev/null
    PID=""
  fi
}

# db_version PATH prints MAX(version) of the store.
db_version() {
  python3 -c 'import sqlite3,sys
print(sqlite3.connect(sys.argv[1]).execute("select coalesce(max(version),0) from schema_version").fetchone()[0])' "$1"
}

# make_v280 PATH writes the 280 baseline: schema.sql and seed.sql, what the 280
# steps make, at version 280. A copy of a fresh store would carry step 281 with
# it.
make_v280() {
  python3 -c 'import sqlite3,sys
db = sqlite3.connect(sys.argv[1])
for name in sys.argv[2:]:
    db.executescript(open(name).read())
db.execute("create table if not exists schema_version (version integer not null)")
db.execute("insert into schema_version (version) values (280)")
db.commit()' "$1" internal/db/schema.sql internal/db/seed.sql
}

# rewind PATH VERSION makes a copy of the store at another schema version.
rewind() {
  python3 -c 'import sqlite3,sys
db = sqlite3.connect(sys.argv[1])
db.execute("delete from schema_version")
db.execute("insert into schema_version (version) values (?)", (int(sys.argv[2]),))
db.commit()' "$1" "$2"
}

printf 'Build: %s\n' "$(git rev-parse HEAD 2>/dev/null || echo unknown)"
printf 'Scenario: start a gateway on a fresh, a v280, a v279 and a v261 store\n'
printf 'Errors: any FAIL line, and the refusal message of step 3\n'

say "build the binary"
"$GO" build -o "$T/agent-net" ./cmd/agent-net
check "the agent-net binary was built" test -x "$T/agent-net"

say "step 1: an empty data folder gets version 281"
DATA="$T/gateway"
mkdir -p "$DATA"
if start_wait "$DATA" "$T/fresh.log"; then
  echo "frame: $(grep 'event=gateway.started' "$T/fresh.log" | tail -1)"
  check "a new store is at schema version 281" test "$(db_version "$DATA/gateway.db")" = 281
else
  fail "the gateway did not start on an empty data folder"
  sed -n '1,20p' "$T/fresh.log"
fi
stop
check "a new store needs no upgrade backup" lacks_path "$T/gateway-backups"

say "step 2: a file at 280 is upgraded to 281"
# The data folder keeps the gateway's keys, which the upgrade backup copies, so
# the 280 file gets a copy of them and only the database is replaced.
mkdir -p "$T/gateway280"
cp -R "$DATA/." "$T/gateway280/"
rm -f "$T/gateway280/gateway.db" "$T/gateway280/gateway.db-wal" "$T/gateway280/gateway.db-shm"
make_v280 "$T/gateway280/gateway.db"
check "the 280 file is at schema version 280" test "$(db_version "$T/gateway280/gateway.db")" = 280
if start_wait "$T/gateway280" "$T/v280.log"; then
  echo "frame: $(grep 'event=gateway.started' "$T/v280.log" | tail -1)"
  check "the store is upgraded to schema version 281" test "$(db_version "$T/gateway280/gateway.db")" = 281
else
  fail "a file at version 280 did not start"
  sed -n '1,20p' "$T/v280.log"
fi
stop
check "the upgrade from 280 keeps an upgrade backup" test -d "$T/gateway-backups"

# Step 2's upgrade wrote a backup under $T. Clear it, so the refusals below are
# checked for a backup of their own.
rm -rf "$T/gateway-backups"
for v in 279 261; do
  say "step 3: a file at $v is refused untouched"
  DIR="$T/gateway$v"
  cp -R "$DATA" "$DIR"
  rewind "$DIR/gateway.db" "$v"
  env_run "$DIR" >"$T/v$v.log" 2>&1
  echo "frame: $(grep -i 'older than' "$T/v$v.log" | tail -1)"
  check "version $v is refused with the v0.6.81 message" contains "$T/v$v.log" "install agent-net v0.6.81"
  check "the message says it needs 280" contains "$T/v$v.log" "needs 280"
  check "the refused file stays at version $v" test "$(db_version "$DIR/gateway.db")" = "$v"
  check "a refused file gets no upgrade backup" lacks_path "$T/gateway-backups"
done

echo
if [ "$FAILS" -eq 0 ]; then echo "all checks passed"; else echo "$FAILS check(s) failed"; exit 1; fi
