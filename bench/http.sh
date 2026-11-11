#!/usr/bin/env bash
# Load test over real HTTP: GC settings and core counts.
#
#   bash bench/http.sh [seconds-per-route] [connections]
#   SET=gc bash bench/http.sh      only the 8-core GC comparison (with memory)
#
# Needs `hey` (go install github.com/rakyll/hey@latest). It builds ./hoosier,
# starts it in the background for each configuration, runs hey against four
# routes of bench/httpapp, and stops it again. The load generator runs on the
# same machine, so read absolute numbers as lower bounds; the ratios between
# rows are what matter. rss is the server's resident memory right after the
# route finished, in MiB; it is the figure to weigh against the speed.
# The raw output of the most recent hey run is kept in bench/hey-last.txt.

cd "$(dirname "$0")/.." || exit 1
SECS=${1:-5}
CONNS=${2:-64}
SET=${SET:-all}
PORT=18080
URL=http://127.0.0.1:$PORT

HEY=$(command -v hey)
[ -z "$HEY" ] && HEY="$(go env GOPATH)/bin/hey"
if [ ! -x "$HEY" ]; then
  echo "hey not found. Run: go install github.com/rakyll/hey@latest"
  exit 1
fi
go build -o hoosier ./cmd/hoosier || exit 1

run_one() {
  local label=$1 procs=$2 gogc=$3
  shift 3
  local vars=("GOMAXPROCS=$procs")
  [ -n "$gogc" ] && vars+=("GOGC=$gogc")
  env "${vars[@]}" ./hoosier serve -app bench/httpapp -addr "127.0.0.1:$PORT" -log-level warn "$@" >/dev/null 2>bench/server.log &
  local pid=$!
  local i
  for i in $(seq 1 50); do
    curl -fs "$URL/hello" >/dev/null 2>&1 && break
    sleep 0.1
  done
  local route out rps p99 rss
  for route in hello page json cpu; do
    out=$("$HEY" -z "${SECS}s" -c "$CONNS" "$URL/$route" 2>&1)
    echo "$out" >bench/hey-last.txt
    rps=$(echo "$out" | awk '/Requests\/sec/ {printf "%.0f", $2}')
    p99=$(echo "$out" | awk '/99%/ {for (i = 1; i <= NF; i++) if ($i == "in") printf "%.1f", $(i + 1) * 1000}')
    rss=$(ps -o rss= -p "$pid" 2>/dev/null | awk '{printf "%.0f", $1 / 1024}')
    printf "%-9s procs=%-2s %-5s %9s req/s   p99 %7s ms   rss %5s MiB\n" "$label" "$procs" "$route" "$rps" "$p99" "$rss"
  done
  kill "$pid" 2>/dev/null
  wait "$pid" 2>/dev/null
  echo
}

echo "hey: ${SECS}s per route, ${CONNS} connections"
echo
if [ "$SET" = gc ]; then
  run_one gogc100 8 100
  run_one auto    8 ""
  run_one gc1600  8 "" -gc-percent 1600
  run_one gc3200  8 "" -gc-percent 3200
  run_one off1g   8 off -memory-limit-mib 1024
else
  # GC setting at 8 cores
  run_one gogc100 8 100
  run_one auto    8 ""
  run_one gc1600  8 "" -gc-percent 1600
  # Core curve: Go default GC versus the automatic default
  run_one gogc100 1 100
  run_one auto    1 ""
  run_one gogc100 2 100
  run_one auto    2 ""
  run_one gogc100 4 100
  run_one auto    4 ""
fi
