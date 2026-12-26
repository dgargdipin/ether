#!/bin/sh
# Run from any directory with a disposable PostgreSQL cluster available.
set -eu
cd "$(dirname "$0")/.."
: "${ETHER_PERF_GATE_PG:?Set ETHER_PERF_GATE_PG to an integrator-owned PostgreSQL URL with CREATE DATABASE access}"
mode=${ETHER_ROUTE_SWEEP_MODE:-large}
timeout=${ETHER_ROUTE_SWEEP_TIMEOUT:-90m}
report_dir=${ETHER_ROUTE_SWEEP_REPORT_DIR:-briefs/w2}
mkdir -p "$report_dir"

sqlite_status=0
postgres_status=0
ETHER_PERF_GATE_PG='' ETHER_ROUTE_SWEEP_REPORT="$report_dir/route-sweep-042-sqlite.txt" \
	go test ./internal/app -run '^TestRouteScalingSweep$' -count=1 -v -timeout "$timeout" -args -perf-gate="$mode" || sqlite_status=$?
ETHER_ROUTE_SWEEP_REPORT="$report_dir/route-sweep-042-postgres.txt" \
	go test ./internal/app -run '^TestRouteScalingSweep$' -count=1 -v -timeout "$timeout" -args -perf-gate="$mode" || postgres_status=$?

if [ "$sqlite_status" -ne 0 ]; then
	exit "$sqlite_status"
fi
exit "$postgres_status"
