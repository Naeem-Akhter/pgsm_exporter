#!/usr/bin/env bash
# Measures what pg_stat_monitor (and the exporter reading it) costs a
# busy server, against no extension and against pg_stat_statements.
#
#   bench/overhead.sh                # defaults below
#   DURATION=120 RUNS=5 bench/overhead.sh
#
# Each configuration gets a fresh container from docker/postgres, pinned
# to the same CPUs, a pgbench database, one warm-up run, then RUNS timed
# runs of pgbench's select-only script (the cheapest statement, so
# per-statement overhead shows most). Writes bench/results/<date>.csv and
# prints the median TPS per configuration.
set -euo pipefail

DURATION=${DURATION:-60}   # seconds per run
RUNS=${RUNS:-3}
CLIENTS=${CLIENTS:-8}
SCALE=${SCALE:-20}         # pgbench scale: 20 = 2M accounts, fits in shared_buffers
CPUS=${CPUS:-4}            # docker --cpus for PostgreSQL
IMAGE=pgsm-bench-postgres
NAME=pgsm-bench

cd "$(dirname "$0")/.."
mkdir -p bench/results
out="bench/results/$(date -u +%Y%m%dT%H%M%SZ).csv"
echo "config,run,tps,latency_ms" > "$out"

docker build -q -t "$IMAGE" docker/postgres >/dev/null
docker build -q -t pgsm-bench-exporter . >/dev/null

# name|shared_preload_libraries|extra settings|run the exporter?
configs=(
  "none||| "
  "pg_stat_statements|pg_stat_statements|| "
  "pg_stat_monitor|pg_stat_monitor|| "
  # Plan capture is left out on purpose: with pgbench's literal values every
  # execution gets its own plan text and entry, pg_stat_monitor's hash
  # table fills within seconds and it stops recording, which looks faster
  # than no extension at all. See docs/benchmarks.md.
  "pg_stat_monitor+exporter|pg_stat_monitor||exporter"
)

cleanup() { docker rm -f "$NAME" "$NAME-exporter" >/dev/null 2>&1 || true; docker network rm "$NAME" >/dev/null 2>&1 || true; }
trap cleanup EXIT

for c in "${configs[@]}"; do
  IFS='|' read -r label preload extra exporter <<<"$c"
  cleanup
  docker network create "$NAME" >/dev/null
  args=(-c shared_buffers=1GB -c max_connections=100)
  [ -n "$preload" ] && args+=(-c "shared_preload_libraries=$preload")
  # shellcheck disable=SC2206
  [ -n "$extra" ] && args+=($extra)
  # The image's init script creates pg_stat_monitor and the exporter's
  # role; CREATE EXTENSION pg_stat_monitor fails unless it is preloaded,
  # so other configurations skip the init script.
  init=()
  [[ "$preload" == *pg_stat_monitor* ]] || init=(--tmpfs /docker-entrypoint-initdb.d)
  docker run -d --name "$NAME" --network "$NAME" --cpus="$CPUS" --shm-size=2g "${init[@]}" \
    -e POSTGRES_PASSWORD=postgres "$IMAGE" postgres "${args[@]}" >/dev/null
  until docker exec "$NAME" pg_isready -q -U postgres 2>/dev/null && \
        docker exec "$NAME" psql -U postgres -Atc 'select 1' >/dev/null 2>&1; do sleep 1; done
  sleep 3 # the image's init script restarts the server once
  until docker exec "$NAME" psql -U postgres -Atc 'select 1' >/dev/null 2>&1; do sleep 1; done
  [ -n "$preload" ] && docker exec "$NAME" psql -qU postgres -c "CREATE EXTENSION IF NOT EXISTS $preload" >/dev/null
  if [ "$exporter" = exporter ]; then
    docker run -d --name "$NAME-exporter" --network "$NAME" \
      -e PGSM_EXPORTER_DSN="postgres://pgsm_exporter:pgsm_exporter@$NAME:5432/postgres" \
      pgsm-bench-exporter --collector.activity >/dev/null
    # Scrape every 5 s, three times Prometheus' usual rate, while pgbench runs.
    docker run -d --rm --name "$NAME-scraper" --network "$NAME" curlimages/curl:8.11.1 \
      sh -c "while true; do curl -s -o /dev/null http://$NAME-exporter:9188/metrics; sleep 5; done" >/dev/null
  fi

  docker exec "$NAME" pgbench -U postgres -i -q -s "$SCALE" postgres >/dev/null 2>&1
  docker exec "$NAME" pgbench -U postgres -n -S -c "$CLIENTS" -j 4 -T 15 postgres >/dev/null 2>&1 # warm-up
  for run in $(seq "$RUNS"); do
    res=$(docker exec "$NAME" pgbench -U postgres -n -S -c "$CLIENTS" -j 4 -T "$DURATION" postgres 2>&1)
    tps=$(awk '/^tps/ {print $3; exit}' <<<"$res")
    lat=$(awk '/latency average/ {print $4; exit}' <<<"$res")
    echo "$label,$run,$tps,$lat" | tee -a "$out"
  done
  docker rm -f "$NAME-scraper" >/dev/null 2>&1 || true
done

echo
echo "Median TPS (select-only, $CLIENTS clients, $DURATION s x $RUNS runs, --cpus=$CPUS):"
awk -F, 'NR>1 {v[$1]=v[$1] " " $3} END {for (k in v) print k "|" v[k]}' "$out" |
while IFS='|' read -r label vals; do
  med=$(tr ' ' '\n' <<<"$vals" | grep . | sort -g | awk '{a[NR]=$1} END {print (NR%2 ? a[(NR+1)/2] : (a[NR/2]+a[NR/2+1])/2)}')
  printf '%-34s %10.0f\n' "$label" "$med"
done | sort
echo "Raw results: $out"
