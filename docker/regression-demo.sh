#!/usr/bin/env bash
# Demo of a plan-change regression on the compose demo
# (docker compose up -d --build): drops pgbench_accounts_pkey, which
# pgbench's account lookup uses, waits until a full 5-minute slot ran
# without it, then asks the exporter what got slower. The primary key is
# restored on exit, Ctrl-C included.
#
# The exporter reads pg_stat_monitor when /metrics is scraped; the
# demo's Prometheus does that every 15s. The exporter must have run for
# about 15 minutes, so the baseline window 10 minutes back is held.
#
# Usage: docker/regression-demo.sh   (from the repository root)
set -euo pipefail

EXPORTER=${EXPORTER:-http://localhost:9188}
COMPARE="$EXPORTER/api/v1/compare?window=5m&offset=10m"

psql() { docker compose exec -T postgres psql -U postgres -d postgres -qAt "$@"; }

if ! curl -sf "$EXPORTER/-/healthy" >/dev/null; then
	echo "The exporter is not answering on $EXPORTER: run docker compose up -d --build first." >&2
	exit 1
fi
code=$(curl -s -o /dev/null -w '%{http_code}' "$COMPARE")
if [ "$code" != 200 ]; then
	echo "The exporter cannot compare yet (HTTP $code): it needs about 15 minutes of data. Try again later." >&2
	exit 1
fi

restore() {
	echo "Restoring pgbench_accounts_pkey"
	psql -c 'ALTER TABLE pgbench_accounts ADD CONSTRAINT pgbench_accounts_pkey PRIMARY KEY (aid)' 2>/dev/null ||
		echo "pgbench_accounts_pkey is already there"
}
trap restore EXIT
trap 'exit 130' INT TERM

psql -c 'ALTER TABLE pgbench_accounts DROP CONSTRAINT pgbench_accounts_pkey'
dropped=$(date +%s)
echo "Dropped pgbench_accounts_pkey at $(date -u +%H:%M:%S) UTC"

# The comparison ends at the last complete 5-minute slot: wait for the
# first slot that starts after the drop to end, plus time for its last
# pg_stat_monitor bucket (60s) to complete and be scraped.
slot=300
ready=$(( (dropped / slot + 1) * slot + slot + 90 ))
wait=$(( ready - $(date +%s) ))
echo "Waiting $(( wait / 60 ))m$(( wait % 60 ))s for a full 5-minute slot without the index"
sleep "$wait"

echo "curl -s '$COMPARE'"
if command -v jq >/dev/null; then
	curl -s "$COMPARE" | jq '{before, after, counts, queries: [.queries[] | select(.status == "regressed")]}'
else
	curl -s "$COMPARE"
	echo
fi
