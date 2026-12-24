"""Real-provider regression tests invoked by TestRealSync, with an isolated HOME."""
import json
import os
import runpy
import sqlite3
import sys
import tempfile
from unittest.mock import patch


def store(directory, session):
    with patch.dict(os.environ, MNEMOSYNE_DATA_DIR=directory), patch.object(
        sys, "argv", ["mnemosyne.py", sys.argv[1], session, "create"]
    ):
        return runpy.run_path("mnemosyne.py")


def changes(node, cursor="0"):
    return node["sync_changes"]({"cursor": cursor, "limit": 10})


def apply(node, event, status, deletes=False):
    result = node["sync_apply"]({"events": [event], "policy": "flag", "deletes": deletes})["results"][0]
    assert result["status"] == status, result
    return result


def edit(conn, content):
    with conn:
        conn.execute("UPDATE working_memory SET content = ? WHERE id = ?", (content, mid))


with tempfile.TemporaryDirectory() as src, tempfile.TemporaryDirectory() as dst:
    a = store(src, "alpha")
    mid = a["remember"]({"content": "original", "source": "test", "importance": 0.5, "author_id": "test"})["id"]
    page = changes(a)
    create, = page["events"]
    other = store(src, "beta")
    assert not changes(other)["events"]
    assert changes(a)["events"] == [create]
    assert not changes(a, page["next_cursor"])["events"]
    assert a["sync_info"]({}) != other["sync_info"]({})

    b = store(dst, "alpha")
    apply(b, create, "applied")
    # Restart after a lost acknowledgement and replay the same event.
    b = store(dst, "alpha")
    apply(b, create, "duplicate")
    # A reused event ID with other content must not pass as a duplicate.
    apply(b, dict(create, payload=create["payload"].replace("original", "forged"), event_hash=""), "error")
    assert changes(b)["events"] == [create]
    # The stored author wins over an msm_author already in the metadata.
    conn = a["engine"]().conn
    with conn:
        conn.execute("""UPDATE working_memory SET metadata_json = '{"msm_author":"someone-else"}' WHERE id = ?""", (mid,))
    exported = a["_session_payloads"](a["engine"](), mid)[mid]
    assert json.loads(exported["metadata_json"])["msm_author"] == "test", exported
    with conn:
        conn.execute("UPDATE working_memory SET metadata_json = ? WHERE id = ?",
                     (json.loads(create["payload"])["metadata_json"], mid))
    edit(a["engine"]().conn, "remote edit")
    update, = changes(a, page["next_cursor"])["events"]
    apply(store(dst, "beta"), update, "error")
    engine = b["engine"]()
    writer = sqlite3.connect(os.path.join(dst, "mnemosyne.db"))
    # An external writer commits between initial discovery and the write lock.
    with patch.object(engine, "_prepare_embedding", lambda _: edit(writer, "concurrent edit")):
        conflict = apply(b, update, "conflict")
    local = conflict["current"]
    edit(writer, "newer edit")
    decision = {"event": local, "parents": [update["event_id"]], "expected_local": local["event_id"]}
    stale = b["sync_resolve"](decision)
    assert stale["stale"] and stale["current"]["event_id"] != local["event_id"]
    assert engine._working_payload(mid)["content"] == "newer edit"
    current = stale["current"]["event_id"]
    b["sync_resolve"]({"event": update, "parents": [current], "expected_local": current})
    assert engine._working_payload(mid)["content"] == "remote edit"
    writer.close()

    # Applying another author must not look like a local edit afterwards.
    with engine.conn:
        engine.conn.execute("UPDATE working_memory SET author_id = 'older' WHERE id = ?", (mid,))
    tail = changes(b)["events"][-1]
    new = b["sync_resolve"]({"event": update, "parents": [tail["event_id"]], "expected_local": tail["event_id"]})
    assert changes(b)["events"][-1]["event_id"] == new["event_id"]

    winner = changes(b)["events"][-1]
    apply(a, winner, "applied")
    assert a["forget"]({"id": mid})["deleted"]
    delete = changes(a)["events"][-1]
    assert delete["operation"] == "DELETE" and not changes(other)["events"]
    apply(b, delete, "skipped")
    assert engine._working_payload(mid)
    apply(b, delete, "applied", deletes=True)
    assert not engine._working_payload(mid)
