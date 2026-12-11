#!/usr/bin/env bash
# One overload run: a server, then load/main.go against it at a fixed rate
# for 60 s, and the report of the load on standard output.
#
#   ./run.sh BIN RATE [NAME=value...]            the plain page (server.php)
#   LARAVEL=/path/to/app ./run.sh BIN RATE [octane:cairo options...]
#
#   ./run.sh old/cairo 750 MODE=isolated
#   ./run.sh ../../cairo/bin/cairo 750 IN_FLIGHT=8 MAX_QUEUE_WAIT=1
#   LARAVEL=/srv/app PAGE=/api/v1/chirps ./run.sh ../../cairo/bin/cairo 900 --mode=fibers --stop-when-client-leaves
#
# The server runs on CPUs 0 and 1 with 2 PHP threads and the load on CPU 2
# (LOAD_CPUS). With LARAVEL the app is served through Octane
# (`php artisan octane:cairo`, PHP being the PHP of the command line), its
# database is the app's own to have running, and PAGE is the path to ask for.
# TIMEOUT (5s) is when a client gives up, MAX (1500) how many requests are
# under way at most, DUR (60) the seconds.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
bin=$(realpath "$1"); rate=$2; shift 2
port=${PORT:-8099}
url="http://127.0.0.1:${port}${PAGE:-/}"
log=$(mktemp)

if curl -s -o /dev/null -m 1 "$url"; then
  echo "port ${port} is taken: a run against another server's page says nothing" >&2
  exit 1
fi
if [ -n "${LARAVEL:-}" ]; then
  cd "$LARAVEL"
  taskset -c 0,1 "${PHP:-php}" artisan octane:cairo --workers=2 --max-requests=0 --port="$port" --binary="$bin" "$@" > "$log" 2>&1 &
else
  env "$@" CAIRO_HTTP="127.0.0.1:${port}" taskset -c 0,1 "$bin" serve "$here/server.php" > "$log" 2>&1 &
fi
server=$!
# The server ends once the requests it holds have ended.
stop() {
  kill "$server" 2>/dev/null || true
  for _ in $(seq 1 300); do kill -0 "$server" 2>/dev/null || break; sleep 0.1; done
}
trap stop EXIT

for _ in $(seq 1 150); do
  curl -s -o /dev/null -m 1 "$url" && break
  if ! kill -0 "$server" 2>/dev/null; then
    echo "the server did not start:" >&2
    cat "$log" >&2
    exit 1
  fi
  sleep 0.2
done
# Every thread has booted the app and has its connections before the load.
for _ in $(seq 1 200); do curl -s -o /dev/null -m 5 "$url"; done

(cd "$here/.." && go build -o "$here/load/load" ./overload/load)
taskset -c "${LOAD_CPUS:-2}" "$here/load/load" -url "$url" -rate "$rate" -dur "${DUR:-60}" -timeout "${TIMEOUT:-5s}" -max "${MAX:-1500}"
