#!/bin/bash
# Runtime tests against a built image: tests/smoke.sh IMAGE
# A second relay plays the upstream server: mail stays in its queue because it
# has nowhere to send it. Needs Docker and python3.
set -u

IMAGE="${1:?usage: smoke.sh IMAGE}"
ID="smtp-relay-smoke-$$"
RELAY="$ID-relay"
UPSTREAM="$ID-upstream"
BACKUP="$ID-backup"
HARDENED=(--read-only --cap-drop ALL --security-opt no-new-privileges:true)
failures=0

cleanup() {
  docker rm -fv "$RELAY" "$UPSTREAM" "$BACKUP" >/dev/null 2>&1
  docker volume rm "$ID" >/dev/null 2>&1
  docker network rm "$ID" >/dev/null 2>&1
}
trap cleanup EXIT

check() { # description, command...
  local description="$1"
  shift
  if "$@"; then
    echo "ok   - $description"
  else
    echo "FAIL - $description"
    docker logs "$RELAY" 2>&1 | tail -n 15
    failures=$((failures + 1))
  fi
}

wait_for() { # command...: waits up to 30 seconds
  for _ in $(seq 1 150); do
    "$@" >/dev/null 2>&1 && return 0
    sleep 0.2
  done
  return 1
}

queue() { docker exec "$1" /smtp-relay queue list; }
queued() { queue "$1" | grep -q "$2"; }
empty() { queue "$RELAY" | grep -q 'queue is empty'; }
healthy() { [ "$(docker inspect "$RELAY" --format '{{.State.Health.Status}}')" = healthy ]; }
exit_code() { [ "$(docker inspect "$RELAY" --format '{{.State.ExitCode}}')" = "$1" ]; }

start() { # description, docker arguments...
  local description="$1"
  shift
  docker rm -f "$RELAY" >/dev/null 2>&1
  docker run -d --name "$RELAY" --network "$ID" -p 127.0.0.1::2500 "${HARDENED[@]}" -v "$ID:/data" \
    --health-interval=1s -e SMTP_HOST=upstream -e SMTP_PORT=2500 -e SMTP_TLS=off "$@" "$IMAGE" >/dev/null
  check "$description" wait_for healthy
  [ "$failures" -eq 0 ] || exit 1 # nothing else can work
}

send() { # recipient
  python3 - "$(docker port "$RELAY" 2500 | head -n 1)" "$1" <<'PY'
import smtplib, sys
with smtplib.SMTP(sys.argv[1], timeout=20) as s:
    s.sendmail("app@x.example", [sys.argv[2]], "Subject: smoke\r\n\r\nbody\r\n")
PY
}

refused() { # expected error, docker arguments...
  local message="$1" output
  shift
  output="$(docker run --rm "$@" 2>&1)" && return 1
  [[ "$output" == *"$message"* ]]
}

docker network create "$ID" >/dev/null

echo "# the queue survives an outage, a crash and a new container"
start "relay is healthy"
check "mail is accepted while upstream is down" send first@x.example
check "delivery is postponed" wait_for queued "$RELAY" 'first@x.example  *dial'
docker kill "$RELAY" >/dev/null
docker run -d --name "$UPSTREAM" --network "$ID" --network-alias upstream "${HARDENED[@]}" \
  -e SMTP_HOST=127.0.0.1 "$IMAGE" >/dev/null
check "upstream is ready" wait_for queue "$UPSTREAM"
start "new container is healthy"
check "queue retry" docker exec "$RELAY" /smtp-relay queue retry all
check "queued mail is delivered" wait_for queued "$UPSTREAM" first@x.example
check "queue is empty" wait_for empty

echo "# normal delivery and shutdown"
check "mail is accepted" send second@x.example
check "mail is delivered" wait_for queued "$UPSTREAM" second@x.example
docker stop -t 10 "$RELAY" >/dev/null
check "clean stop" exit_code 0

echo "# failover to a backup server"
docker run -d --name "$BACKUP" --network "$ID" --network-alias backup "${HARDENED[@]}" \
  -e SMTP_HOST=127.0.0.1 "$IMAGE" >/dev/null
check "backup is ready" wait_for queue "$BACKUP"
start "relay with a backup is healthy" -e SMTP_2_HOST=backup -e SMTP_2_PORT=2500 -e SMTP_2_TLS=off
check "mail is accepted" send third@x.example
check "the first server is preferred" wait_for queued "$UPSTREAM" third@x.example
docker stop -t 10 "$UPSTREAM" >/dev/null
check "mail is accepted while the first server is down" send fourth@x.example
check "the backup gets the mail" wait_for queued "$BACKUP" fourth@x.example
check "queue is empty" wait_for empty
check "the backup only got that mail" [ "$(queue "$BACKUP" | grep -c x.example)" = 1 ]

echo "# invalid configuration is refused"
check "missing SMTP_HOST" refused "SMTP_HOST is required" "$IMAGE"
check "login without TLS" refused "requires SMTP_TLS=on" \
  -e SMTP_HOST=x -e SMTP_TLS=off -e SMTP_AUTH=on -e SMTP_USER=u -e SMTP_PASSWORD=p "$IMAGE"

echo
if [ "$failures" -ne 0 ]; then
  echo "$failures check(s) failed"
  exit 1
fi
echo "all checks passed"
