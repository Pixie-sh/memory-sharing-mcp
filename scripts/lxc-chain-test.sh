#!/usr/bin/env bash
# Recall/forget chain test of this Mac's gateway against the LXC node.
#
#   scripts/lxc-chain-test.sh <mnemosyne python> <copy of mnemosyne.db> \
#       <https peer url> <peer maintenance key file>
#
# The local store is copied into a temporary directory and never written; the
# live gateway on this Mac keeps running on the real store. The test writes
# ONE synthetic memory to the peer store (it cannot be found locally) and
# deletes it again through the chain. min_score is set above every plausible
# score so every recall here falls back to the peer deterministically.
set -euo pipefail

[ $# -eq 4 ] || { echo "usage: $0 <mnemosyne python> <mnemosyne.db copy> <https peer url> <peer maintenance key file>" >&2; exit 2; }
py=$1 db=$2 peer=$3 keyfile=$4
case $peer in https://*) ;; *) echo "peer url must be https://" >&2; exit 2 ;; esac
port=${MSM_TEST_PORT:-18791}
base=http://127.0.0.1:$port

work=$(mktemp -d)
chmod 700 "$work"
pid=
cleanup() {
	[ -n "$pid" ] && kill "$pid" 2>/dev/null && wait "$pid" 2>/dev/null
	rm -rf "$work"
}
trap cleanup EXIT

mkdir -m 700 "$work/data"
cp "$db" "$work/data/mnemosyne.db"
go build -o "$work/msm" ./cmd/memory-sharing-mcp
key=$(cat "$keyfile")
node=${peer#https://}
cat >"$work/config.json" <<EOF
{
  "listen": "127.0.0.1:$port",
  "mnemosyne": {"data_dir": "$work/data", "python": "$py"},
  "state_dir": "$work/state",
  "credentials_dir": "$work/creds",
  "next": {
    "endpoint": "$peer",
    "credential_file": "$keyfile",
    "timeout": "5s",
    "min_score": 99
  }
}
EOF
"$work/msm" --config "$work/config.json" http serve 2>"$work/serve.log" &
pid=$!
fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok   $*"; }

# Best-effort cleanup of the synthetic memory if a step failed midway.
marker="lxc-chain-$RANDOM-$RANDOM"
peer_forget() {
	curl -s -o /dev/null -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
		-d "{\"id\":\"$1\"}" "$peer/v1/forget" || true
}
trap 'peer_forget "${stored_id:-}"; cleanup' EXIT

for _ in $(seq 100); do
	curl -fs "$base/readyz" >/dev/null && break
	sleep 0.2
done
curl -fs "$base/readyz" >/dev/null || { cat "$work/serve.log" >&2; fail "local service not ready"; }
ok "local test gateway ready (store copy, next -> $node)"

# local <op> <json> [extra curl args...] -> "<status> <body>"
local_post() {
	local extra=()
	while [ "${1:-}" = -H ]; do extra+=(-H "$2"); shift 2; done
	local code
	# ${extra[@]+...}: bash 3.2 treats an empty "${extra[@]}" as unbound under set -u.
	code=$(curl -s -o "$work/body" -w '%{http_code}' "${extra[@]+"${extra[@]}"}" \
		-H 'Content-Type: application/json' -d "$2" "$base/v1/$1")
	printf '%s %s\n' "$code" "$(cat "$work/body")"
}
peer_post() {
	local code
	code=$(curl -s -o "$work/pbody" -w '%{http_code}' -H "Authorization: Bearer $key" \
		-H 'Content-Type: application/json' -d "$2" "$peer/v1/$1")
	printf '%s %s\n' "$code" "$(cat "$work/pbody")"
}

# 1. The synthetic memory goes to the peer (this node has no local provider
#    key of its own here; the peer key is maintenance, so remember is allowed).
got=$(peer_post remember "{\"content\":\"memory-sharing-mcp $marker\",\"source\":\"lxc-chain-test\"}")
[ "${got%% *}" = 200 ] || fail "peer remember: $got"
stored_id=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["results"][0]["id"])' "$work/pbody")
ok "peer stored $stored_id"

# 2. Local recall finds nothing (local copy lacks the marker, and min_score
#    99 forces fallback even on a weak match) -> peer results with origin.
got=$(local_post recall "{\"query\":\"$marker\",\"top_k\":3}")
[ "${got%% *}" = 200 ] || fail "local recall: $got"
grep -q "$marker" "$work/body" || fail "recall did not return the peer memory: $got"
grep -q "\"id\":\"remote:$node:" "$work/body" || fail "id not namespaced with the node: $got"
grep -q '"peer_id":"' "$work/body" || fail "no peer_id in $got"
ok "empty local result fell back to the peer; id and origin present"

# 3. A hop marker at the limit stops the chain: local only, no marker.
got=$(local_post -H "X-MSM-Hops: 3" recall "{\"query\":\"$marker\",\"top_k\":3}")
[ "${got%% *}" = 200 ] || fail "hop-limited recall: $got"
grep -q "$marker" "$work/body" && fail "hop limit did not stop the chain: $got"
ok "X-MSM-Hops: 3 served locally only"

# 4. A forget no node has returns 404, not deleted:false.
got=$(local_post forget '{"id":"mnemosyne:does-not-exist-anywhere"}')
[ "$got" = "404 {\"error\":\"not_found\",\"message\":\"not found: memory not found on any node\"}" ] \
	|| fail "bogus forget: $got"
ok "forget miss anywhere -> 404 not_found"

# 5. Forgetting the peer's memory through the chain deletes it there.
local_post recall "{\"query\":\"$marker\",\"top_k\":3}" >/dev/null
remote_id=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["results"][0]["id"])' "$work/body")
got=$(local_post forget "{\"id\":\"$remote_id\"}")
[ "${got%% *}" = 200 ] || fail "chained forget: $got"
grep -q '"deleted":true' "$work/body" || fail "forget not deleted: $got"
grep -q "\"node\":\"$node\"" "$work/body" || fail "forget lacks the acting node: $got"
ok "remote id forgotten on the peer through the chain"

# 6. Gone everywhere: the recall falls back and finds nothing.
got=$(local_post recall "{\"query\":\"$marker\",\"top_k\":3}")
[ "${got%% *}" = 200 ] && ! grep -q "$marker" "$work/body" || fail "memory survived: $got"
ok "deleted memory no longer recalled"

# 7. No memory content or the peer secret in the local log.
grep -q "$marker" "$work/serve.log" && fail "memory content in the local log"
grep -qF "$key" "$work/serve.log" && fail "peer secret in the local log"
ok "no content or secrets in the local log"

stored_id=
echo "chain test passed (peer store touched only by the synthetic memory, now deleted)"
