# Handoff: recall chaining + reconciliation design

Workspace: /Users/rs/.data/code/pixiesh/memory-sharing-mcp (Go, module
github.com/pixie-sh/memory-sharing-mcp). Go gateway in front of Python memory
providers (mnemosyne, mem0). Two independent tasks; run Task 1 as the only
writer, Task 2 read-only.

Deployment context: a Mac runs its own local gateway + Mnemosyne store; LXC
rsvm-agents-memory59 (10.166.1.59) runs another Mnemosyne store, exposed as
https://rs-memory.lan.nptr.pt (API key required). The two stores started as a
copy and have diverged; there is no sync today.

---

## Task 1 — Recall chaining (implementation)

Goal: when this node's recall finds nothing, or its best result is
low-confidence, the gateway asks the next node; that node does the same with
its own next node, and so on. If the next node is down, slow, unauthorized or
returns an error, behave exactly as if the chain ended: return the local
result, never an error caused by the peer.

Read first:
- internal/gateway/gateway.go (Do, contract, prepare)
- internal/transport/http.go (REST routes, auth, caller header)
- internal/transport/stdio.go (bearer client)
- internal/provider/provider.go
- internal/provider/mnemosyne/mnemosyne.py, internal/provider/mem0/mem0.py
  (recall result fields; scores are currently dropped in item())
- cmd/memory-sharing-mcp/config.go, main.go (httpServe, credential)
- README.md config section, existing tests

Design constraints (minimal, reuse existing code, no new dependencies):
- Config: one optional `next` object, e.g.
  `{"endpoint": "https://rs-memory.lan.nptr.pt", "credential_file": "~/...", "timeout": "5s", "min_score": 0}`.
  Absent = today's behaviour, unchanged. Read the credential like the existing
  client credential (reuse that code and its permission checks); never log or
  print the secret. The loopback-only rule applies to `listen`, not to this
  outbound endpoint.
- Only recall chains. remember/forget/stats/sleep stay local.
- Fallback trigger: zero local results, or (only if min_score > 0 and the
  provider reports a score) best local score below min_score. If a provider
  gives no usable score, only the empty-result trigger applies; document it.
  Expose a score from the Python providers only if it is a small, well-defined
  change; otherwise document min_score as empty-only and report that.
- Call the peer's existing authenticated REST recall route over HTTP(S) with a
  bounded timeout; forward query and top_k.
- Loop protection: hop-count header with a small max (and/or node id) so
  A->B->A cannot loop; a request arriving at the max is answered locally only.
- Peer results keep the peer's ids and are marked with their origin (e.g. a
  `node` field or metadata). Forget on a remote id need not work but must fail
  cleanly as not-found/invalid.
- A local provider error is still an error, as today.
- Peer failures logged at warn level, without memory content or secrets.

Acceptance:
- Tests with an httptest peer: local hit -> peer not called; local empty ->
  peer results returned; peer down / timeout / 500 / 401 -> local (empty)
  result, no error; hop limit stops a loop; no `next` -> unchanged behaviour.
- `go build ./... && go vet ./... && go test ./...` pass; report exact
  commands, exit codes and any failing output.
- README config section and CHANGELOG updated briefly.

Not authorized: git commit/push, installing dependencies, touching deployed
hosts or real config/credential files under ~/.config or ~/.local, network
calls to rs-memory.lan.nptr.pt.

Report: files changed, chosen config shape, how score/low-confidence works per
provider, test evidence, open questions.

---

## Task 2 — Reconciliation (design only, READ-ONLY, no code)

Question: how should several nodes eventually all hold every memory? Owner's
idea: a cron-like job with a configurable schedule, run by memory-sharing-mcp
itself, that walks its own SQLite store and reconciles with peers. Produce a
recommendation, with file:line evidence.

Inspect: internal/provider/provider.go (ops: recall, remember, stats, forget,
sleep; no list/export), internal/provider/mnemosyne/*, internal/provider/mem0/*,
internal/provider/pyproc, internal/gateway/gateway.go (single job queue, owner
lock, key roles, author_id), internal/keys, internal/transport/http.go,
cmd/memory-sharing-mcp/{config,main,service}.go, README.md. If mnemosyne-memory
is installed locally (uv tool env under ~/.local/share/uv/tools), read its
schema/source: ids, timestamps, content hash, episodic vs working memory, what
sleep rewrites, how forget/invalidate are recorded, per-row embeddings.
Do NOT read the user's actual memory database contents.

Cover concisely:
1. Enumeration: a provider op such as list/export-since-cursor vs reading the
   provider SQLite directly from Go.
2. Identity/dedup: ids are node-local; content hash vs origin node + origin id
   in metadata; avoiding duplicates on reruns and echo loops.
3. Protocol: push, pull or both; cursor/watermark state and where it lives
   (state_dir); batch size; peer-down behaviour.
4. Deletes: tombstone propagation vs explicitly not propagating; resurrection
   risk.
5. sleep/consolidation rewriting memories differently per node; preserving
   created_at, author/agent_id, source, importance through remember;
   per-node embeddings; mixed providers (mnemosyne vs mem0).
6. Scheduling: in-process ticker vs `reconcile` subcommand under systemd
   timer/launchd/cron; interaction with the job queue and owner lock.
7. Auth: which key role a peer needs, new role or existing; exposure of a
   bulk-export route.
8. Alternatives: one authoritative node with others as clients, periodic
   sqlite .backup copy, Litestream/cr-sqlite replication — fit or not, why.
9. Recommended minimal v1, what it leaves out, decisions the owner must make.

State what was verified in source vs assumed.

Parent's prior steer (to test, not accept blindly): reconciliation is the
riskier half. Ids are node-local, sleep rewrites memories differently per
node, and forget has no propagation path, so naive sync resurrects deleted
memories. The simplest fit may be one authoritative node with others as
clients (plus Task 1 chaining), rather than multi-master sync.
