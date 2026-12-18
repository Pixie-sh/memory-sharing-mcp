# Bidirectional memory chaining and incremental sync

Status: proposed implementation, not a released feature.

## Goal and scope

Two trusted gateways should each be able to recall shared memories while the
other is offline. Use scheduled replication for routine access and recall
chaining for recent changes that have not yet synced. Chaining searches a peer;
it does not copy records or guarantee a search of both stores.

The first deployment is a Mac and a Linux container running Mnemosyne. Share
all existing and future memories in their configured sessions in both directions.
No per-memory visibility flags. Anyone who can read either store will be able
to read replicated memories, even after the connection is disabled.

Today the Mac can query the container using `next.min_score: 0.3`. A test with
`A/B testing` found a weak local match and the correct peer result. Reverse
chaining, replication and the installer flow below are not yet implemented.
Keep sync off by default and existing configurations working unchanged.

## Implementation sequence

### 1. Secure reciprocal recall

- Configure `next` in both directions with separate read-only credentials.
  Keep listeners on loopback. For the initial pair, evaluate a restricted
  reverse SSH tunnel for the return path rather than opening a public port.
- Prevent a forwarded query from returning to a node already visited. Retain
  the existing hop limit as a backstop. Never forward a sync request.
- Preserve local-first recall, result attribution and local fallback on peer
  failure. Avoid duplicate results when a replica is already present locally.
- Require explicit peer authorization for sync, separate from ordinary recall.
  Validate peer identity, protocol version, provider support and direction
  before exchanging records. Never give a read-only key replication rights.

### 2. Implement incremental replication

- Start with Mnemosyne. Define a provider contract for consistent snapshots,
  ordered changes and transactional batch application. Reject unsupported
  providers explicitly; do not copy live database files or replay recall hits.
- Establish stable node and record identities. Preserve origin, original ID,
  authorship, timestamps, importance and metadata. Detect divergent records
  sharing an ID rather than silently overwriting one.
- Bootstrap from a consistent snapshot with a change cursor. Page subsequent
  changes in bounded batches. Capture writes during bootstrap and avoid
  relying on wall-clock timestamps alone. If history is excluded, establish
  the starting cursor explicitly.
- Persist checkpoints per peer and direction. Apply changes and advance the
  receiving checkpoint atomically. Acknowledge only committed batches. Replays
  must be safe after a crash or lost response; imported changes must not echo
  back as new local writes. Keep provider search indexes consistent.
- Support optional deletion propagation through versioned tombstones. Prevent
  stale replicas from resurrecting deleted records. Do not infer deletion from
  absence or enable remote deletion implicitly through a recall credential.

### 3. Schedule work and bound database locks

- Run the scheduler inside the daemon, not system cron. Propose every 15
  minutes for the initial pair, with optional startup sync. Serialize runs,
  retry transient failures with bounded backoff and resume from checkpoints.
- Fetch and validate each batch before taking the exclusive apply lock. Drain
  in-flight provider work safely, block new database operations during apply,
  and release the lock on commit, rollback, cancellation or failure. Never
  wait on network I/O while holding the lock.
- Reject competing database requests promptly with HTTP `429`, `Retry-After`
  and `sync_in_progress`. Surface a retryable error to MCP clients. Keep
  health endpoints responsive and distinguish sync contention from queue load.
- Log counts, duration, checkpoint progress, retries and lock time without
  logging memory contents, queries or credentials.

### 4. Guide setup and reconfiguration

Extend `scripts/setup.sh` through `make setup`. Offer `make configure` for
existing installations without reinstalling or recreating a store.

1. Ask whether to enable chaining. Prompt for peer URL, credential file,
   timeout and `min_score`. Explain that `0` only forwards empty results.
2. Test authentication, connectivity and capabilities. Ask separately whether
   to sync. Declining must leave recall-only chaining usable.
3. Offer pull, push or bidirectional sync, explaining direction from this
   machine's perspective. Ask for the appropriate sync credential file.
4. Offer schedule presets and custom cron, startup sync, initial history and
   deletion propagation. Keep deletion propagation off unless confirmed.
5. Offer advanced batch size, retry policy, lock timeout and `Retry-After`.
   Show a redacted summary and warn who can read the resulting copies.
6. Require confirmation before enabling replication. Preserve unrelated
   settings, back up the config, validate and replace it atomically. Check
   readiness after restart and restore the old config if startup fails.

Non-interactive installs must never prompt or opt into sharing implicitly.
Document configuration, key setup, troubleshooting and recovery in `README.md`.

## Decisions before live replication

- Specify conflict resolution for concurrent edits, delete versus edit,
  tombstone retention and recovery after a checkpoint expires or a DB restore.
- Verify how Mnemosyne exposes changes, including consolidation, expiry and
  writes outside the daemon. Define which record types are authoritative.
- Finalize schedule syntax, time zone, missed-run behavior and which node
  initiates each direction. Confirm the tunnel and credential provisioning.
- Confirm deletion propagation separately from sharing all memories.

## Acceptance and rollout

- [ ] Run two isolated gateways with synthetic stores. Test reciprocal misses,
  weak matches, strong local hits, offline peers and no request loops.
- [ ] Verify bootstrap, concurrent writes, incremental updates in both directions,
  zero changes on a second run, replay after interruption and no duplicate IDs.
- [ ] Test conflicts, deletion policy, offline recovery, invalid credentials,
  revoked access and incompatible providers without partial writes.
- [ ] Hold a batch open to verify `429`, retry timing, MCP errors and recovery
  after rollback. Confirm that slow peer downloads do not block local access.
- [ ] Test interactive setup, cancellation, reconfiguration, non-interactive
  defaults and rollback on macOS and Linux. Run `go test ./...`.
- [ ] Rehearse on isolated, consistent database copies with no live peer access.
  Verify record identities and recall from both stores with the network down.
- [ ] Before live rollout, back up both stores, configs and binaries. Verify
  reverse recall first, then enable approved sync settings. Check convergence,
  logs and lock duration. If needed, stop sync on both sides before rollback;
  restoring a config does not remove copied data. Reconcile newer writes before
  restoring any database backup.
