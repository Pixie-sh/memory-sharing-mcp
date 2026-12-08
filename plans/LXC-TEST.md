# LXC chain test runbook

Tests recall and forget chaining between this Mac and the LXC node
(https://rs-memory.lan.nptr.pt). Everything here is run by the owner; the
repo changes stay uncommitted.

Prepared artifacts:

- `dist/lxc-test/memory-sharing-mcp-linux-amd64` and `-arm64`
  (CGO_ENABLED=0, version `lxc-test-<git describe>`), with `SHA256SUMS`.
- `scripts/lxc-chain-test.sh` — Mac-side harness. It runs a throwaway
  gateway on port 18791 over a COPY of the Mac store (the live service and
  store are untouched) with `next` pointing at the LXC, then exercises:
  1. peer remember of one synthetic memory,
  2. empty local recall -> peer result with `node`, `peer_id`, `remote:` id,
  3. `X-MSM-Hops: 3` -> served locally only,
  4. forget miss everywhere -> `404 not_found`,
  5. `remote:` forget -> deletes on the peer, `deleted:true` + `node`,
  6. the memory is gone from recall afterwards,
  7. no content or secrets in the local log.

  It writes exactly one memory to the LXC store and deletes it again.
  `min_score` is 99 in the test config so every recall falls back
  deterministically; production should start at 0.

## 1. LXC (rsvm-agents-memory59, 10.166.1.59)

```bash
uname -m                                   # x86_64 -> amd64, aarch64 -> arm64
# copy the matching binary over, then on the LXC:
sha256sum memory-sharing-mcp-linux-ARCH   # compare with SHA256SUMS
cp memory-sharing-mcp ~/.local/bin/memory-sharing-mcp.test   # keep the live one
```

Config and service (edit the LXC's `~/.config/memory-sharing-mcp/config.json`):

- add `"allow_forget": true` (needed for chained forget to succeed there),
- keep everything else; do NOT add `next` on the LXC for this test.

Restart the service with the test binary and a test config, e.g.:

```bash
systemctl --user list-units | grep memory          # find the unit
# run the test binary on a scratch config so the live service is untouched:
memory-sharing-mcp.test --config /tmp/lxc-test.json version   # sanity
# then point the service's config at the new binary, or run the test
# binary manually with the real config on a spare port, e.g. :18792
```

Create the Mac's key (maintenance, so it may chain forget):

```bash
memory-sharing-mcp mcp keygen --name mac-chain-test --role maintenance
# prints a 0600 key file path; copy it to the Mac over a secure channel
```

Check the proxy forwards `X-MSM-Hops` (Caddy does by default): the hop-limit
test in the harness proves it end to end — if it fails, the proxy strips the
header.

## 2. Mac

```bash
cp ~/.pi/agent/mnemosyne/mnemosyne.db /tmp/msm-test-copy.db   # never the live file
scripts/lxc-chain-test.sh \
  ~/.local/share/uv/tools/mnemosyne-memory/bin/python \
  /tmp/msm-test-copy.db \
  https://rs-memory.lan.nptr.pt \
  ~/path-to/mac-chain-test.key
```

Expected output: seven `ok` lines and `chain test passed`.

## 3. Cleanup and rollback

- The harness deletes its temp dir and its synthetic memory; on any failure
  its exit trap best-effort forgets the synthetic memory on the peer.
- Revoke the test key on the LXC: `mcp keys list`, `mcp keys revoke <id>`.
- Remove `allow_forget` and the test binary from the LXC when done, or keep
  them if forget is now wanted in production (then restart the service).
- The Mac's live gateway, store and config are never touched by the test.

## Notes

- The LXC's own store is a copy that diverged from the Mac's; the test
  memory is created on the peer only, so no id collision can occur.
- Scores on the LXC are unknown; that is why the harness forces fallback
  with `min_score: 99` instead of relying on weak-match thresholds.
- Loop protection (A->B->A) needs a `next` on both nodes; not tested here.
