// Package replica replicates a store with one peer gateway. The node that runs
// it (the master) owns all replication state in its own SQLite file: one
// cursor per direction, both stores' identities, and the flagged changes a
// human must settle. The peer keeps no state about the master.
package replica

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS peers (
	endpoint      TEXT PRIMARY KEY,
	local_device  TEXT NOT NULL,
	remote_device TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS checkpoints (
	endpoint  TEXT NOT NULL,
	direction TEXT NOT NULL,
	cursor    TEXT NOT NULL,
	updated   TEXT NOT NULL,
	replay    INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (endpoint, direction)
);
CREATE TABLE IF NOT EXISTS conflicts (
	id        INTEGER PRIMARY KEY,
	endpoint  TEXT NOT NULL,
	direction TEXT NOT NULL,
	event_id  TEXT NOT NULL,
	memory_id TEXT NOT NULL,
	kind      TEXT NOT NULL,
	reason    TEXT NOT NULL DEFAULT '',
	incoming  TEXT NOT NULL,
	current   TEXT,
	decision  TEXT NOT NULL DEFAULT '',
	status    TEXT NOT NULL DEFAULT 'open',
	created   TEXT NOT NULL,
	resolved  TEXT,
	UNIQUE (endpoint, direction, event_id)
);`

// Conflict is one flagged change. Kind "conflict": both stores changed the
// memory independently; Incoming is the change that was not applied and Current
// the receiving store's version. Kind "error": Incoming could not be applied.
// Direction "pull" means Incoming came from the peer, "push" from this store.
type Conflict struct {
	ID                                     int64
	Endpoint, Direction, EventID, MemoryID string
	Kind, Reason, Decision, Status         string
	Incoming, Current                      json.RawMessage
	Created                                string
}

// Decisions a human can record; the runner applies them on its next run.
var Decisions = map[string]bool{"local": true, "remote": true, "retry": true, "dismiss": true}

// DB is the master's replication state.
type DB struct{ db *sql.DB }

// OpenDB opens or creates the owner-only state file at path.
func OpenDB(path string) (*DB, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("sync state %s: %w", path, err)
	}
	return &DB{db}, nil
}

func (d *DB) Close() error { return d.db.Close() }

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// CheckPeer records both stores' identities on first contact and refuses a
// later run where either has changed: a replaced or restored store needs a
// deliberate reset, not a silent replay against stale cursors.
func (d *DB) CheckPeer(endpoint, local, remote string) error {
	var l, r string
	err := d.db.QueryRow(`SELECT local_device, remote_device FROM peers WHERE endpoint = ?`, endpoint).Scan(&l, &r)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = d.db.Exec(`INSERT INTO peers VALUES (?, ?, ?)`, endpoint, local, remote)
		return err
	}
	if err != nil {
		return err
	}
	if l != local || r != remote {
		return errors.New("a store's sync identity changed since the last run (replaced or restored?); check both stores, then run 'sync reset'")
	}
	return nil
}

// Cursor returns the checkpoint for one direction, whether it is a recovery
// replay (see Reset), and whether there is one.
func (d *DB) Cursor(endpoint, dir string) (cursor string, replay, ok bool, err error) {
	err = d.db.QueryRow(`SELECT cursor, replay FROM checkpoints WHERE endpoint = ? AND direction = ?`, endpoint, dir).Scan(&cursor, &replay)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	return cursor, replay, err == nil, err
}

// Commit records a batch: its flagged changes and the new cursor, atomically.
// Replaying a batch is harmless: stores apply changes idempotently and a change
// is flagged at most once.
func (d *DB) Commit(endpoint, dir, cursor string, replay bool, flagged []Conflict) error {
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range flagged {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO conflicts
			(endpoint, direction, event_id, memory_id, kind, reason, incoming, current, created)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			endpoint, dir, c.EventID, c.MemoryID, c.Kind, c.Reason, string(c.Incoming), nullJSON(c.Current), now()); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`INSERT INTO checkpoints (endpoint, direction, cursor, updated, replay) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (endpoint, direction) DO UPDATE SET cursor = excluded.cursor, updated = excluded.updated, replay = excluded.replay`,
		endpoint, dir, cursor, now(), replay); err != nil {
		return err
	}
	return tx.Commit()
}

func nullJSON(r json.RawMessage) any {
	if len(r) == 0 || string(r) == "null" {
		return nil
	}
	return string(r)
}

// Conflicts lists flagged changes; with all false, only unsettled ones.
func (d *DB) Conflicts(all bool) ([]Conflict, error) {
	q := `SELECT id, endpoint, direction, event_id, memory_id, kind, reason, decision, status, incoming, COALESCE(current, ''), created FROM conflicts`
	if !all {
		q += ` WHERE status != 'resolved'`
	}
	rows, err := d.db.Query(q + ` ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conflict
	for rows.Next() {
		var c Conflict
		var in, cur string
		if err := rows.Scan(&c.ID, &c.Endpoint, &c.Direction, &c.EventID, &c.MemoryID, &c.Kind, &c.Reason, &c.Decision, &c.Status, &in, &cur, &c.Created); err != nil {
			return nil, err
		}
		c.Incoming = json.RawMessage(in)
		if cur != "" {
			c.Current = json.RawMessage(cur)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Decide records a human decision for an open flagged change.
func (d *DB) Decide(id int64, decision string) error {
	if !Decisions[decision] {
		return fmt.Errorf("decision must be local, remote, retry, or dismiss")
	}
	var kind, status string
	if err := d.db.QueryRow(`SELECT kind, status FROM conflicts WHERE id = ?`, id).Scan(&kind, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no flagged change %d", id)
		}
		return err
	}
	if status == "resolved" {
		return fmt.Errorf("flagged change %d is already resolved", id)
	}
	if kind == "error" && (decision == "local" || decision == "remote") {
		return errors.New("an error has no competing version: decide retry or dismiss")
	}
	_, err := d.db.Exec(`UPDATE conflicts SET decision = ?, status = 'decided' WHERE id = ?`, decision, id)
	return err
}

// settled marks a decided change resolved, or reopens it with reason. A
// local or remote decision supersedes every version of the memory, so it also
// resolves the memory's other open flags (such as the same conflict seen from
// the other direction).
func (d *DB) settled(id int64, reason string) error {
	if reason == "" {
		t := now()
		_, err := d.db.Exec(`UPDATE conflicts SET status = 'resolved', resolved = ?,
			decision = CASE WHEN id = ? THEN decision ELSE 'superseded' END
			WHERE id = ? OR (status != 'resolved' AND kind = 'conflict' AND (endpoint, memory_id) =
				(SELECT endpoint, memory_id FROM conflicts WHERE id = ? AND decision IN ('local', 'remote')))`, t, id, id, id)
		return err
	}
	_, err := d.db.Exec(`UPDATE conflicts SET status = 'open', decision = '', reason = ? WHERE id = ?`, reason, id)
	return err
}

// refresh reopens a stale decision with the master's newest version.
func (d *DB) refresh(id int64, local json.RawMessage) error {
	_, err := d.db.Exec(`UPDATE conflicts SET status = 'open', decision = '', reason = 'local version changed; review again',
		current = CASE WHEN direction = 'pull' THEN ? ELSE current END,
		incoming = CASE WHEN direction = 'push' THEN ? ELSE incoming END
		WHERE id = ? AND status = 'decided'`, string(local), string(local), id)
	return err
}

// reflag turns a retried error that now conflicts into an open conflict.
func (d *DB) reflag(id int64, current json.RawMessage) error {
	_, err := d.db.Exec(`UPDATE conflicts SET kind = 'conflict', reason = '', current = ?, status = 'open', decision = '' WHERE id = ?`, nullJSON(current), id)
	return err
}

// Status is the checkpoint of one direction.
type Status struct {
	Endpoint, Direction, Cursor, Updated string
	Replay                               bool
}

func (d *DB) Checkpoints() ([]Status, error) {
	rows, err := d.db.Query(`SELECT endpoint, direction, cursor, updated, replay FROM checkpoints ORDER BY endpoint, direction`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Status
	for rows.Next() {
		var s Status
		if err := rows.Scan(&s.Endpoint, &s.Direction, &s.Cursor, &s.Updated, &s.Replay); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Reset recovers from a restored, replaced, or rewritten store: it forgets
// peer identities and rewinds every checkpoint to a full replay that also
// sends each store its own changes, so changes a restore lost come back.
// Replaying is safe because applying a change twice is a no-op. Flagged
// changes are kept.
func (d *DB) Reset() error {
	_, err := d.db.Exec(`UPDATE checkpoints SET cursor = '0', replay = 1, updated = ?; DELETE FROM peers;`, now())
	return err
}
