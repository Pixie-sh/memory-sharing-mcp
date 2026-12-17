#!/usr/bin/env bash
# Drive the five-device sync lab.
#   lab/lab.sh up                    build, start, seed every device
#   lab/lab.sh master deviceN        make deviceN the master (recreates containers; stores kept)
#   lab/lab.sh interval 30m|0        change the sync interval ("0": only on 'sync')
#   lab/lab.sh sync                  trigger a sync run on the master now (SIGUSR1)
#   lab/lab.sh logs                  follow sync log lines of all devices
#   lab/lab.sh on deviceN CMD ...    run msm-lab on a device: remember, recall, memories,
#                                    edit, status, conflicts, decide, reset
#   lab/lab.sh down [-v]             stop (with -v: delete stores and keys too)
set -euo pipefail
cd "$(dirname "$0")"
envf=.lab.env
touch "$envf"
dc() { docker compose --env-file "$envf" -f compose.yaml "$@"; }
setenv() { grep -v "^$1=" "$envf" >"$envf.tmp" || true; echo "$1=$2" >>"$envf.tmp"; mv "$envf.tmp" "$envf"; }
master() { sed -n 's/^MASTER=//p' "$envf" | tail -1 | grep . || echo device1; }
cmd=${1:-}; shift || true
case $cmd in
up)
	dc up -d --build --wait
	for n in 1 2 3 4 5; do printf 'device%s: ' $n; dc exec -T device$n msm-lab seed; done
	echo "master: $(master). Follow the sync with: lab/lab.sh logs"
	;;
master) setenv MASTER "$1"; dc up -d --wait; echo "master is now $1" ;;
interval) setenv SYNC_INTERVAL "$1"; dc up -d --wait; echo "interval is now $1" ;;
sync) dc kill -s SIGUSR1 "$(master)"; echo "sync triggered on $(master)" ;;
logs) dc logs -f --no-log-prefix=false | grep --line-buffered -E '"msg":"sync|lab:|recall fallback|sync_in_progress' ;;
on) node=$1; shift; dc exec -T "$node" msm-lab "$@" ;;
down) dc down "$@" ;;
*) sed -n '2,10p' "$0"; exit 2 ;;
esac
