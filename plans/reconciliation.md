# Reconciliation design (Task 2, read-only)

Paths: `MN` = `~/.local/share/uv/tools/mnemosyne-memory/lib/python3.12/site-packages/mnemosyne`.
No memory database was opened. Line numbers are for mnemosyne-memory 3.15.1.

## Headline

Do not build multi-master sync into memory-sharing-mcp. Make the LXC
authoritative, point the Mac's agents at it, and keep `next` chaining for
the window before the switch. Merge the diverged Mac-only memories once.
The steer holds, with one correction: Mnemosyne already ships a sync engine,
but it does not fit this store as used.

## Findings

| # | Finding | Evidence | Status |
|---|---|---|---|
| 1 | The provider contract has no list or export op. Enumeration means a new op in both `.py` providers, or Go reading the SQLite directly (which bypasses the provider and the single-owner model). | `internal/provider/provider.go:17-21` | Verified |
| 2 | Mnemosyne ids are node-local text keys. The two stores began as a copy, so pre-divergence memories share ids. Memories written after divergence do not. Content hash is the only cross-node key for those, and it misses near-duplicates. | `MN/core/beam.py:599-631` (`id TEXT PRIMARY KEY`, no hash column) | Verified |
| 3 | Mnemosyne has a built-in event-log sync: `memory_events` with CREATE/UPDATE/DELETE/CONSOLIDATE, device_id, cursors, conflict resolution, DELETE tombstones, and an HTTP server (`/sync/pull`, `/sync/push`). | `MN/core/beam.py:745-760`, `MN/core/sync.py:65` (cursor), `:636` (SyncEngine), `:1581-1620` (DELETE applied), `MN/core/sync_server.py:1-10` | Verified |
| 4 | That sync only covers `working_memory`, not episodic memory produced by `sleep`. | `MN/core/sync.py:1180-1193` (`_working_payloads`) | Verified |
| 5 | Network sync refuses a private DB: it needs `surface_only=True`, a dedicated shared-surface DB. The CLI says "use the dedicated shared-surface DB, not a private DB". Our stores are private DBs. | `MN/core/sync.py:1919-1922`; `MN/cli.py` sync parser (`--db` help) | Verified |
| 6 | Sync payloads strip `author_id`, `author_type`, `session_id`. Our `agent_id` (the writing key) would be lost. | `MN/core/sync.py:31-39`, `:1124` | Verified |
| 7 | `sleep` is additive since E3: working rows are kept, episodic summaries added. Each node's summaries differ, so syncing episodic rows would duplicate content. | `MN/core/beam.py:8266-8290` (docstring) | Verified |
| 8 | `forget` deletes, else `invalidate` hides (episodic rows cannot be deleted). Neither is recorded anywhere our gateway can read, so a naive copy resurrects them. | `internal/provider/mnemosyne/mnemosyne.py` `forget`; `MN/core/memory.py:559-610` | Verified |
| 9 | `remember` cannot carry `created_at` or the original author: the gateway sets `author_id` to the calling key. A replicated memory would look new and written by the sync key. | `internal/gateway/gateway.go` `prepare` (Remember) | Verified |
| 10 | Embeddings are recomputed per node on `remember`; mem0 uses a different store and id scheme (UUIDs). Mixed-provider sync can only be content-level. | `internal/provider/mem0/mem0.py` `remember`/`forget` | Verified (mem0 lib not installed; behaviour from our script) |
| 11 | The gateway is the sole owner of the store, one job at a time, guarded by a lock file. An external sync process writing the same SQLite would sidestep that guarantee. | `internal/gateway/gateway.go` (`New`, `run`); `cmd/memory-sharing-mcp/main.go` `httpServe` (`AcquireLock`) | Verified that the lock is ours, not SQLite's; not tested whether SQLite contention would surface as errors |

## The nine questions, briefly

1. **Enumeration:** a provider op (`export {since, limit}`) is the only clean option. Reading SQLite from Go breaks the provider abstraction and needs Mnemosyne's schema in Go.
2. **Identity:** store `origin_node` + `origin_id` in metadata, and dedup on them plus a content hash. Echo loops are avoided by never re-exporting rows whose origin is another node.
3. **Protocol:** pull-only, per peer, with a cursor file per peer in `state_dir`, batches of about 100, and a peer that is down is skipped until the next run. Since Mnemosyne has no "changed since" on our side, the cursor would be `created_at`, which misses edits.
4. **Deletes:** tombstones would need a new table and a forget hook. Not propagating deletes means anything forgotten on one node comes back from the other. This is the reason against v1 multi-master.
5. **Consolidation and metadata:** sync working memory only, never episodic. `created_at` and the author are lost through `remember` unless the contract grows. Mixed providers sync only content.
6. **Scheduling:** if built, use a `reconcile` subcommand under the existing launchd/systemd install, calling the local gateway over REST so it queues like any client and respects the owner lock. An in-process ticker adds lifecycle code for no gain.
7. **Auth:** pulling needs a key that can export. A new `replicator` role would be needed, because export is bulk read and read-only keys should not get it.
8. **Alternatives:**
   - *One authoritative node:* already supported (README "Across machines"). No ids, deletes or consolidation diverge. The cost is that the Mac needs the network to reach memory. **Best fit.**
   - *Periodic `sqlite .backup` copy:* fine for one-way backup or a read-only replica, but it overwrites the other side, so it is not a merge.
   - *Mnemosyne native sync:* well built, but working-memory only, requires dedicated surface DBs, and strips author ids (findings 4-6).
   - *Litestream:* one-writer replication and backup, not multi-master. It suits backing up the LXC.
   - *cr-sqlite:* a CRDT extension that must be loaded by Mnemosyne's own connection, plus vec0/FTS virtual tables. Not viable without forking Mnemosyne.
9. **Recommended v1:**
   - Make the LXC the store. Mac agents use `endpoint: https://rs-memory.lan.nptr.pt/mcp` with their own key.
   - Run a one-time merge: recall or export Mac-only memories (a throwaway script against a copy of the Mac DB) and `remember` them on the LXC, labelled `source: mac-merge`. Accept that their `created_at` is reset.
   - Keep the Mac's local gateway either retired, or as a read-only fallback with `next` pointing to the LXC.
   - Back up the LXC with Litestream or a nightly `.backup`.
   - **Left out:** offline writes on the Mac, delete propagation, episodic sync, mixed providers.

## Decisions for the owner

1. Is the Mac allowed to depend on the LAN (or a VPN) for memory? If not, the authoritative model fails offline and real sync is needed.
2. For the one-time merge, are the reset `created_at` and author on Mac-only memories acceptable?
3. Should the Mac's local store be retired, or kept as an offline read-only cache?
4. If offline writes are a must, would a dedicated Mnemosyne surface DB be acceptable for shared memories, with private DBs staying local? That is the only route where Mnemosyne's native sync fits.
