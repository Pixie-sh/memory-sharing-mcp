#!/usr/bin/env bash
# Two disposable loopback gateways. Run from the repository root.
set -euo pipefail
a='' b='' pid=''
if [[ $# -gt 1 || ( $# == 1 && $1 != --sync ) ]]; then
  echo "Usage: bash lab/two-nodes.sh [--sync]" >&2
  exit 2
fi
umask 077
demo=$(mktemp -d)
cleanup() {
  for p in "$a" "$b" "$pid"; do
    if [[ -n $p ]]; then kill "$p" 2>/dev/null || true; fi
  done
  wait
  rm -rf "$demo"
}
trap cleanup EXIT
go build -o "$demo/msm" ./cmd/memory-sharing-mcp
py=${MSM_TEST_PYTHON:-$HOME/.local/share/uv/tools/mnemosyne-memory/bin/python}
node() { "$demo/msm" --config "$demo/$1.json" "${@:2}"; }

# Each gateway has its own store, key registry and inbound read-only key.
for port in 18791 18792; do
  peer=$((18791 + 18792 - port))
  jq -n --arg d "$demo" --arg py "$py" --arg p "$port" --arg peer "$peer" '
    {listen: ("127.0.0.1:" + $p), state_dir: ($d + "/" + $p + "-state"),
     mnemosyne: {python: $py, data_dir: ($d + "/" + $p + "-data")},
     next: {endpoint: ("http://127.0.0.1:" + $peer),
            credential_file: ($d + "/" + $peer + ".key")}}' > "$demo/$port.json"
  node "$port" store init
  node "$port" mcp keygen --name peer --role read-only --print > "$demo/$port.key"
done
node 18792 mcp keygen --name writer --role read-write --print > "$demo/write.key"
node 18791 mcp keygen --name reader --role read-only --print > "$demo/read.key"
if [[ ${1:-} == --sync ]]; then
  jq '.sync_server = {}' "$demo/18792.json" > "$demo/b.json"
  mv "$demo/b.json" "$demo/18792.json"
  jq --arg key "$demo/sync.key" '.sync = {interval: "0", history: true,
    peers: [{endpoint: .next.endpoint, credential_file: $key}]}' "$demo/18791.json" > "$demo/a.json"
  mv "$demo/a.json" "$demo/18791.json"
  node 18792 mcp keygen --name replica --role sync --print > "$demo/sync.key"
fi

start() {
  "$demo/msm" --config "$demo/$1.json" http serve > "$demo/$1.log" 2>&1 &
  pid=$!
  for _ in {1..100}; do
    kill -0 "$pid" || { echo "Cannot start gateway on $1" >&2; return 1; }
    if curl --noproxy '*' -fs "http://127.0.0.1:$1/readyz" >/dev/null; then return; fi
    sleep 0.1
  done
  echo "Timed out waiting for $1" >&2
  return 1
}
start 18792
b=$pid pid=''
start 18791
a=$pid pid=''
post() {
  printf 'Authorization: Bearer %s\n' "$(<"$demo/$1.key")" |
    curl --noproxy '*' -fsS -H @- -H 'Content-Type: application/json' -d "$3" "http://127.0.0.1:$2"
  echo
}
recall() { post read 18791/v1/recall '{"query":"Orchid rollout","top_k":1}'; }
echo 'Remember on B:'
post write 18792/v1/remember '{"content":"Orchid rollout starts on Tuesday."}'
echo 'Recall on A with B online:'
recall | jq -e 'select(.results[0].node == "127.0.0.1:18792")'
if [[ ${1:-} == --sync ]]; then
  kill -USR1 "$a"
  for _ in {1..100}; do
    if grep -q 'sync run"' "$demo/18791.log"; then break; fi
    sleep 0.1
  done
  grep -q 'sync run"' "$demo/18791.log" || { echo 'Sync did not finish' >&2; exit 1; }
fi
kill "$b"
wait "$b"
b=
echo 'Recall on A with B offline:'
if [[ ${1:-} == --sync ]]; then
  recall | jq -e 'select(.results[0].memory == "Orchid rollout starts on Tuesday." and .results[0].node == null)'
else
  recall | jq -e 'select(.results == [])'
fi
