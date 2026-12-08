# Next steps (after Task 1 + Task 2)

Order matters; the forget fix is last by request.

## A. Task 1 hardening
1. Independent reviewer pass on the Task 1 diff (parent supplies diff + test output).
2. README: `min_score` assumes higher score = better (Mnemosyne hybrid, mem0/Qdrant cosine). Vector stores that return distances invert it; leave `min_score` at 0 there.
3. Chain latency: worst case is local + timeout per hop (3 hops x 5s). Upgrade path: one chain-wide deadline forwarded to peers. Documented for now.
4. Live check against a copy of the Mac store and the LXC peer (owner-run; not authorized here). Confirm the proxy forwards `X-MSM-Hops`.
5. Log one info line when fallback fires, to calibrate `min_score`.

## B. Task 2 runbook (blocked on owner decision 1: may the Mac depend on the LAN?)
6. Cutover: per-agent keys on the LXC, switch each agent's `endpoint`.
7. Merge Mac-only memories: script against a DB copy, dedup by id then content hash, dry-run count first.
8. Rollback: `.backup` of the LXC store before the merge.
9. LXC ops: backup (Litestream or nightly `.backup`), `sleep` schedule, `/readyz` monitoring.
10. Offline behaviour of Mac agents.

## C. Forget for agents (last)
Symptom: `memory_forget` -> `forbidden: role read-write may not forget`.
Cause: by design, forget needs a **maintenance** key **and** `"allow_forget": true`
(`internal/gateway/gateway.go` `permitted`; README role table).
Fix, no code change, on the node that owns the store:
1. `"allow_forget": true` in that node's config; restart `http serve`.
2. `memory-sharing-mcp mcp keygen --name <agent>-maint --role maintenance`.
3. Point the agent's `credential_file` at the new key; revoke the old read-write key.
Maintenance keys can also remember/recall; `sleep` stays off unless `allow_sleep`.
Forget on peer results (`remote:<node>:...`) is rejected locally by design:
forget must be sent to the node that owns the memory.
Open choice: if every agent should forget without a separate key, add a config
switch letting read-write forget. Not done: it widens every existing key.
