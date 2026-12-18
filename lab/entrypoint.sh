#!/usr/bin/env bash
# One lab device: creates its store and keys, publishes the keys other devices
# need on the shared volume, writes its config from the environment, opens a
# loopback "tunnel" (socat) to every other device, then runs the gateway.
#
# Device N's gateway is 127.0.0.1:8790 inside its container and
# 127.0.0.1:880N inside every other container. Recall chains in a ring
# (device1 -> device2 -> ... -> device1); MASTER replicates with all others.
set -euo pipefail
: "${NODE:?}" "${NODES:?}"
MASTER=${MASTER:-device1}
S=/lab/state SH=/lab/shared
cfg=$S/config.json
umask 077
mkdir -p "$S" "$SH"
msm() { memory-sharing-mcp --config "$cfg" "$@"; }
port() { echo $((8800 + ${1#device})); }
waitfor() {
	for _ in $(seq 120); do [ -s "$1" ] && return; sleep 1; done
	echo "lab: timed out waiting for $1" >&2
	exit 1
}

# Base config: enough for store init and keygen.
jq -n --arg s "$S" --arg pol "${SERVER_POLICY:-flag}" '{
	listen: "127.0.0.1:8790",
	mnemosyne: {data_dir: ($s + "/store"), python: "/opt/mnemosyne/bin/python"},
	state_dir: ($s + "/msm"), credentials_dir: ($s + "/creds"),
	sync_server: {policy: $pol}
}' >"$cfg"
[ -f "$S/store/mnemosyne.db" ] || msm store init >/dev/null

# key FILE ROLE creates a key once, written atomically for nodes waiting on it.
key() {
	[ -s "$1" ] && return
	msm mcp keygen --name "$NODE-$2" --role "$2" --print >"$1.tmp" 2>/dev/null
	mv "$1.tmp" "$1"
}
key "$S/rw.key" read-write
key "$SH/$NODE.ro.key" read-only
key "$SH/$NODE.sync.key" sync

read -ra all <<<"$NODES"
for i in "${!all[@]}"; do
	[ "${all[$i]}" = "$NODE" ] && next=${all[$(((i + 1) % ${#all[@]}))]}
done
waitfor "$SH/$next.ro.key"
full=$(jq --arg ep "http://127.0.0.1:$(port "$next")" --arg k "$SH/$next.ro.key" --argjson ms "${NEXT_MIN_SCORE:-0.3}" \
	'. + {next: {endpoint: $ep, credential_file: $k, timeout: "5s", min_score: $ms}}' "$cfg")
if [ "$NODE" = "$MASTER" ]; then
	peers='[]'
	for p in "${all[@]}"; do
		[ "$p" = "$NODE" ] && continue
		waitfor "$SH/$p.sync.key"
		peers=$(jq --arg ep "http://127.0.0.1:$(port "$p")" --arg k "$SH/$p.sync.key" \
			'. + [{endpoint: $ep, credential_file: $k}]' <<<"$peers")
	done
	full=$(jq --argjson peers "$peers" --arg iv "${SYNC_INTERVAL:-2m}" --arg dir "${SYNC_DIRECTION:-both}" --arg pol "${SYNC_POLICY:-flag}" \
		'. + {sync: {peers: $peers, interval: $iv, on_start: ($iv != "0"), history: true, direction: $dir, policy: $pol}}' <<<"$full")
fi
printf '%s\n' "$full" >"$cfg"

socat TCP-LISTEN:9790,fork,reuseaddr TCP:127.0.0.1:8790 &
for p in "${all[@]}"; do
	[ "$p" = "$NODE" ] || socat "TCP-LISTEN:$(port "$p"),bind=127.0.0.1,fork,reuseaddr" "TCP:$p:9790" &
done
echo "lab: $NODE master=$MASTER next=$next interval=${SYNC_INTERVAL:-2m}" >&2
exec memory-sharing-mcp --config "$cfg" http serve
