"""Mnemosyne provider for memory-sharing-mcp.

Usage: python -I -c <script> <required mnemosyne-memory version> <session> open|create

Protocol: one JSON request per line on stdin, one JSON response per line on
stdout, strictly one request in flight. The first response (id 0) reports
readiness or a startup failure. Validation and policy live in the Go gateway;
this script maps each request to one Mnemosyne call.
"""
import hashlib
import json
import math
import os
import sys
import traceback
from numbers import Real

# Keep the protocol stream private: library prints (Python or C level) go to stderr.
out = os.fdopen(os.dup(1), "w", buffering=1, encoding="utf-8")
os.dup2(2, 1)
sys.stdout = sys.stderr


def send(obj):
    out.write(json.dumps(obj, ensure_ascii=False, default=str) + "\n")


def fail(msg):
    send({"id": 0, "ok": False, "error": msg})
    sys.exit(1)


expected_version, SESSION, MODE = sys.argv[1], sys.argv[2], sys.argv[3]
data_dir = os.environ.get("MNEMOSYNE_DATA_DIR", "")
db_path = os.path.join(data_dir, "mnemosyne.db")
# Mnemosyne silently creates an empty store for a wrong path; refuse instead,
# unless asked to create one (store init).
if not data_dir or (MODE != "create" and not os.path.isfile(db_path)):
    fail(f"database not found: {db_path}")

# mnemosyne ships in the configured uv environment, not this analysis env;
# a missing or wrong version fails startup below.
import mnemosyne  # noqa: E402  # pyright: ignore[reportMissingImports]

found_version = mnemosyne.__version__  # pyright: ignore[reportAttributeAccessIssue]
if found_version != expected_version:
    fail(f"mnemosyne-memory {found_version} found, {expected_version} required")

from mnemosyne.core.memory import Mnemosyne  # noqa: E402  # pyright: ignore[reportMissingImports]

reader = Mnemosyne(session_id=SESSION, db_path=db_path)
writers = {}


def writer(author_id):
    if author_id not in writers:
        writers[author_id] = Mnemosyne(
            session_id=SESSION, db_path=db_path, author_id=author_id, author_type="api-key"
        )
    return writers[author_id]


def remember(a):
    memory_id = writer(a["author_id"]).remember(
        a["content"],
        source=a["source"],
        importance=a["importance"],
        scope="session",
        extract_entities=True,  # as Pi's CLI path does
    )
    return {"id": memory_id}


def item(r):
    # Keep the final rank score, not the individual scoring components.
    score = r.get("score")
    meta = {k: r[k] for k in ("source", "importance") if r.get(k) is not None}
    # recall cuts content to 500 characters; get() is a pure read of the whole memory,
    # needed only when the cut may have happened.
    full = reader.get(r["id"]) if len(r["content"]) >= 500 else None
    return {
        "id": r["id"],
        "memory": full["content"] if full else r["content"],
        "score": float(score) if isinstance(score, Real) and not isinstance(score, bool) and math.isfinite(score) else None,
        "created_at": r.get("timestamp"),
        "agent_id": r.get("author_id"),
        "metadata": meta,
    }


def forget(a):
    if reader.forget(a["id"]):
        return {"deleted": True, "hidden": False}
    # 3.15.1 cannot delete episodic memories (consolidated by sleep). invalidate
    # expires the row, which every recall path skips; only this session's or
    # global-scope memories are reachable, so both false means not found here.
    return {"deleted": False, "hidden": reader.invalidate(a["id"])}


def recall(a):
    return {"results": [item(r) for r in reader.recall(a["query"], top_k=a["top_k"])]}


_engine = None


class CursorMismatch(Exception):
    """The change log no longer holds a cursor's event: the store was restored,
    vacuumed, or rewritten, and positions after the cursor cannot be trusted."""


class _LazyEvent:
    # mnemosyne.core.sync imports heavy modules; load it on first sync call only.
    def __getattr__(self, name):
        from mnemosyne.core.sync import SyncEvent as real  # noqa: E402  # pyright: ignore[reportMissingImports]

        return getattr(real, name)


SyncEvent = _LazyEvent()


def engine():
    global _engine
    if _engine is None:
        from mnemosyne.core.sync import SyncEngine  # noqa: E402  # pyright: ignore[reportMissingImports]

        # Clock skew matters only to last_writer_wins; keep its window small.
        e = SyncEngine(reader, allow_unscoped_sync=True, max_future_skew_seconds=60)
        # Mnemosyne's native discovery compares all sessions. Only index events
        # created here: older, unscoped events cannot be attributed safely.
        e.device_id += "-" + hashlib.sha256(SESSION.encode()).hexdigest()[:32]
        e.conn.execute("""CREATE TABLE IF NOT EXISTS msm_events (
            seq INTEGER PRIMARY KEY, session TEXT NOT NULL, event_id TEXT UNIQUE NOT NULL,
            memory_id TEXT NOT NULL, fingerprint TEXT)""")
        e.conn.execute("""CREATE INDEX IF NOT EXISTS msm_versions
                          ON msm_events(session, memory_id, seq) WHERE fingerprint IS NOT NULL""")
        e._state_set = lambda mid, fp, op, eid, ts: _index(e, mid, eid, fp)
        e._working_payload = lambda memory_id: _session_payloads(e, memory_id).get(memory_id)
        _engine = e
    return _engine


def _meta(raw):
    try:
        m = json.loads(raw) if isinstance(raw, str) else raw
    except ValueError:
        return {}
    return m if isinstance(m, dict) else {}


def _session_payloads(e, memory_id=None):
    """Sync payloads of this session's working memories (only memory_id's, if
    given). Mnemosyne's sync strips author fields, so the writing key travels
    in metadata as msm_author."""
    # Column names come from the table schema, never from a request.
    q = f"SELECT {', '.join(e._working_columns())}, author_id AS msm_author FROM main.working_memory WHERE session_id = ?"  # noqa: S608
    params = [SESSION]
    if memory_id is not None:
        q += " AND id = ?"
        params.append(memory_id)
    out = {}
    for row in e.conn.execute(q + " ORDER BY id", params).fetchall():
        author = row["msm_author"]
        mid, p = e._row_to_payload(row)  # sanitizing drops msm_author
        meta = _meta(p.get("metadata_json"))
        if meta.get("msm_author") != author:  # the stored author wins
            meta.pop("msm_author", None)
            if author:
                meta["msm_author"] = author
            p["metadata_json"] = json.dumps(meta, sort_keys=True, separators=(",", ":"))
        out[mid] = p
    return out


def _index(e, mid, event_id, fingerprint=None):
    # A null fingerprint records a known event without making it current.
    e.conn.execute("INSERT INTO msm_events(session, event_id, memory_id, fingerprint) VALUES (?, ?, ?, ?)",
                   (SESSION, event_id, mid, fingerprint))


def _discover(e, mid=None):
    """Record changes under the caller's write lock, including local deletions."""
    current = _session_payloads(e, mid)
    if mid is None:
        rows = e.conn.execute("""SELECT memory_id, fingerprint, event_id, MAX(seq) FROM msm_events
                                 WHERE session = ? AND fingerprint IS NOT NULL GROUP BY memory_id""", (SESSION,))
        previous = {r[0]: r for r in rows}
    else:
        state = _state(e, mid)
        previous = {mid: state} if state else {}
    for key in sorted(current.keys() | previous.keys()):
        payload = current.get(key)
        fp = e._payload_fingerprint(payload) if payload else ""
        old = previous.get(key)
        if old and old["fingerprint"] == fp:
            continue
        op = "UPDATE" if old and old["fingerprint"] else "CREATE"
        ev = e.log_event(key, op if payload else "DELETE", payload=payload or {"deleted": True},
                         importance=float(payload.get("importance") or 0.5) if payload else 0.5,
                         parent_event_ids=[old["event_id"]] if old else [], commit=False)
        _index(e, key, ev.event_id, fp)


def _parents(ev):
    try:
        p = json.loads(ev.parent_event_ids or "[]")
    except (TypeError, ValueError):
        return []
    return p if isinstance(p, list) else []


def _ancestors(e, event_id, limit=10000):
    """Event ids event_id descends from, as recorded in this store's log.
    Parent ids count even when the parent event itself never reached here."""
    seen, stack = set(), [event_id]
    while stack and len(seen) < limit:
        row = e.conn.execute("""SELECT parent_event_ids FROM memory_events JOIN msm_events USING(event_id)
                                WHERE session = ? AND event_id = ?""", (SESSION, stack.pop())).fetchone()
        try:
            parents = json.loads(row[0] or "[]") if row else []
        except (TypeError, ValueError):
            parents = []
        for p in parents if isinstance(parents, list) else []:
            if isinstance(p, str) and p not in seen:
                seen.add(p)
                stack.append(p)
    return seen


def _builds_on_current(e, ev, st):
    """Whether ev was made on top of this store's current version: a parent is
    the current event, or a known event with the same content (versions that
    converged on different stores)."""
    for p in _parents(ev):
        if p == st["event_id"]:
            return True
        known = _event(e, p)
        if known and known["operation"] != "DELETE" and st["last_operation"] != "DELETE":
            try:
                body = e._sanitize_sync_payload(e._decode_payload(SyncEvent.from_dict(known)) or {})
            except Exception:
                continue
            if e._payload_fingerprint(body) == st["fingerprint"]:
                return True
    return False


def _known(e, ev):
    """Whether ev is already logged. An ID reused for other contents is an
    error: calling it a duplicate would drop the change."""
    row = e.conn.execute("SELECT event_hash FROM memory_events WHERE event_id = ?", (ev.event_id,)).fetchone()
    if row and row[0] and row[0].lower() != ev.event_hash:
        raise ValueError("event_id is already used by a different event")
    return row is not None


def _state(e, memory_id):
    return e.conn.execute(
        """SELECT fingerprint, operation AS last_operation, event_id FROM msm_events
           JOIN memory_events USING(event_id) WHERE session = ? AND msm_events.memory_id = ?
           AND fingerprint IS NOT NULL ORDER BY seq DESC LIMIT 1""", (SESSION, memory_id),
    ).fetchone()


def _event(e, event_id):
    row = e.conn.execute("""SELECT memory_events.* FROM memory_events JOIN msm_events USING(event_id)
                            WHERE session = ? AND event_id = ?""", (SESSION, event_id)).fetchone()
    return SyncEvent.from_row(dict(row)).to_dict() if row else None


def sync_info(a):
    return {"device_id": engine().device_id}


def sync_changes(a):
    """Page the change log by rowid. A cursor is "<rowid>:<event_id>": the
    event anchors the position, so a log that was restored or rewritten under
    the cursor fails with CursorMismatch instead of silently skipping changes."""
    e = engine()
    with e.conn:
        e.conn.execute("BEGIN IMMEDIATE")
        _discover(e)
    if a.get("tail"):
        row = e.conn.execute("SELECT seq, event_id FROM msm_events WHERE session = ? ORDER BY seq DESC LIMIT 1", (SESSION,)).fetchone()
        return {"events": [], "next_cursor": f"{row[0]}:{row[1]}" if row else "0", "has_more": False}
    cursor = a.get("cursor") or "0"
    seq, _, anchor = cursor.partition(":")
    if not seq.isdigit() or (seq != "0" and not anchor):
        raise ValueError("malformed cursor")
    if int(seq):
        row = e.conn.execute("SELECT event_id FROM msm_events WHERE session = ? AND seq = ?", (SESSION, int(seq))).fetchone()
        if row is None or row[0] != anchor:
            raise CursorMismatch("the change log no longer holds the cursor's event")
    rows = e.conn.execute(
        """SELECT seq, memory_events.* FROM msm_events JOIN memory_events USING(event_id)
           WHERE session = ? AND seq > ? AND apply_state IN ('applied', 'relayed') AND device_id != ?
           ORDER BY seq LIMIT ?""",
        (SESSION, int(seq), a.get("exclude_device") or "", a["limit"] + 1),
    ).fetchall()
    more = len(rows) > a["limit"]
    rows = rows[: a["limit"]]
    events = [SyncEvent.from_row(dict(r)).to_dict() for r in rows]
    nxt = f"{rows[-1]['seq']}:{rows[-1]['event_id']}" if rows else cursor
    return {"events": events, "next_cursor": nxt, "has_more": more}


def _validate(e, raw):
    from datetime import datetime, timedelta, timezone

    from mnemosyne.core.sync import _parse_sync_timestamp  # noqa: E402  # pyright: ignore[reportMissingImports]

    if not isinstance(raw, dict):
        raise ValueError("event must be an object")
    ev = SyncEvent.from_dict(raw)
    if not ev.event_id or not ev.memory_id or not ev.device_id:
        raise ValueError("event_id, memory_id, and device_id are required")
    if ev.operation not in ("CREATE", "UPDATE", "DELETE"):
        raise ValueError(f"unsupported operation {ev.operation!r}")
    limit = datetime.now(timezone.utc) + timedelta(seconds=e.max_future_skew_seconds)  # noqa: UP017 (Python 3.10)
    if _parse_sync_timestamp(ev.timestamp) > limit:
        raise ValueError("event timestamp is too far in the future")
    computed = e._compute_event_hash(ev)
    if ev.event_hash and str(ev.event_hash).lower() != computed:
        raise ValueError("event_hash does not match the event")
    ev.event_hash = computed
    return ev


def _materialize(e, ev, payload, embedding):
    """Apply ev in the caller's transaction as a session memory of its author;
    Mnemosyne's apply would make it global."""
    e._apply_memory_event(ev, payload, embedding=embedding)
    if ev.operation != "DELETE":
        e.conn.execute(
            "UPDATE main.working_memory SET scope = 'session', author_id = COALESCE(?, author_id) WHERE id = ?",
            (_meta(payload.get("metadata_json")).get("msm_author"), ev.memory_id),
        )
        # The apply fingerprinted the row before its author was set; redo it, or
        # the next discovery reports a change nobody made.
        e.conn.execute("UPDATE msm_events SET fingerprint = ? WHERE event_id = ?",
                       (e._payload_fingerprint(e._working_payload(ev.memory_id)), ev.event_id))


def _record(e, ev, state):
    e._insert_incoming_event(ev, state)
    _index(e, ev.memory_id, ev.event_id)


def _lock_memory(e, mid):
    e.conn.execute("BEGIN IMMEDIATE")
    row = e.conn.execute("SELECT session_id FROM main.working_memory WHERE id = ?", (mid,)).fetchone()
    if row and row[0] != SESSION:
        raise ValueError("memory id belongs to another session")
    _discover(e, mid)
    return _state(e, mid)


def _apply_one(e, ev, policy):
    from mnemosyne.core.sync import _event_sort_key  # noqa: E402  # pyright: ignore[reportMissingImports]

    payload = e._sanitize_sync_payload(e._decode_payload(ev) or {})
    embedding = None if ev.operation == "DELETE" else e._prepare_embedding(payload)
    st = _lock_memory(e, ev.memory_id)
    if _known(e, ev):
        return {"status": "duplicate"}
    # Ancestry, not clocks: a change that builds on this store's version (or
    # a memory new here) applies; anything else diverged.
    if st is not None and st["event_id"] and not _builds_on_current(e, ev, st):
        if ev.event_id in _ancestors(e, st["event_id"]):
            # An older version this store's current one already supersedes
            # (e.g. a new master replaying history): keep it out of the way.
            _record(e, ev, "conflict")
            return {"status": "superseded"}
        if ev.operation != "DELETE" and st["last_operation"] != "DELETE" \
                and e._payload_fingerprint(payload) == st["fingerprint"]:
            # Same content (e.g. a copied store): record it, but keep the
            # current version, so changes built on either one apply.
            _record(e, ev, "applied")
            return {"status": "same"}
        current = _event(e, st["event_id"])
        if policy == "flag" or current is None:
            # current lets the master settle it either way without asking again.
            return {"status": "conflict", "current": current}
        if _event_sort_key(SyncEvent.from_dict(current)) >= _event_sort_key(ev):
            _record(e, ev, "conflict")
            return {"status": "stale"}  # last-writer-wins: the local change is later
    e._insert_incoming_event(ev, "applied")
    _materialize(e, ev, {} if ev.operation == "DELETE" else payload, embedding)
    return {"status": "applied"}


def sync_apply(a):
    e = engine()
    out = []
    for raw in a["events"]:
        res = {"event_id": str(raw.get("event_id") or "") if isinstance(raw, dict) else ""}
        try:
            ev = _validate(e, raw)
            if _known(e, ev):
                res["status"] = "duplicate"
            elif ev.operation == "DELETE" and not a.get("deletes"):
                res["status"] = "skipped"  # deletions stay local unless enabled
            else:
                with e.conn:
                    res.update(_apply_one(e, ev, a["policy"]))
        except Exception as ex:
            if e.conn.in_transaction:
                e.conn.rollback()
            res["status"], res["reason"] = "error", f"{type(ex).__name__}: {ex}"
        out.append(res)
    return {"results": out}


def sync_resolve(a):
    """Resolve only the two reviewed versions, never an intervening edit."""
    e = engine()
    ev = _validate(e, a["event"])
    payload = e._sanitize_sync_payload(e._decode_payload(ev) or {})
    delete = ev.operation == "DELETE"
    embedding = None if delete else e._prepare_embedding(payload)
    parents = [ev.event_id, *a["parents"]]
    with e.conn:
        st = _lock_memory(e, ev.memory_id)
        if not st or st["event_id"] != a["expected_local"]:
            return {"stale": True, "current": _event(e, st["event_id"]) if st else None}
        if not _known(e, ev):
            _record(e, ev, "conflict")
        new = e.log_event(
            ev.memory_id,
            "DELETE" if delete else "UPDATE",
            payload={"deleted": True} if delete else payload,
            importance=float(payload.get("importance") or ev.importance or 0.5),
            parent_event_ids=parents,
            commit=False,
        )
        _materialize(e, new, {} if delete else payload, embedding)
    return {"event_id": new.event_id}


OPS = {
    "sync_info": sync_info,
    "sync_changes": sync_changes,
    "sync_apply": sync_apply,
    "sync_resolve": sync_resolve,
    "remember": remember,
    "recall": recall,
    "stats": lambda a: reader.get_stats(),
    "forget": forget,
    "sleep": lambda a: reader.sleep(),
}

send({"id": 0, "ok": True, "result": {"version": found_version}})

for line in sys.stdin:
    req_id = 0
    try:
        req = json.loads(line)
        req_id = req["id"]
        result = OPS[req["op"]](req.get("args") or {})
    except Exception as e:  # reported to the caller as a tool error
        # The gateway forwards only the exception type to clients and logs
        # nothing; the traceback on stderr is the only diagnostic, and it is
        # seen only with provider_log enabled.
        traceback.print_exc()
        send({"id": req_id, "ok": False, "error": f"{type(e).__name__}: {e}"})
        continue
    send({"id": req_id, "ok": True, "result": result})
