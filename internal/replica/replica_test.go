package replica

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/pixie-sh/memory-sharing-mcp/internal/gateway"
)

// fakeStore is an event log: changes pages it by index; apply records each
// event once and reports a conflict for memories listed in conflicts.
type fakeStore struct {
	mu        sync.Mutex
	device    string
	provider  string
	log       []json.RawMessage
	seen      map[string]bool
	conflicts map[string]bool
	failApply int // transient failures before apply succeeds
	resolved  []gateway.SyncResolve
	stale     bool
}

func newFake(device string) *fakeStore {
	return &fakeStore{device: device, provider: "mnemosyne", seen: map[string]bool{}, conflicts: map[string]bool{}}
}

func (f *fakeStore) write(id, memory string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, json.RawMessage(fmt.Sprintf(`{"event_id":%q,"memory_id":%q,"device_id":%q}`, id, memory, f.device)))
	f.seen[id] = true
}

func (f *fakeStore) info(context.Context) (info, error) {
	return info{DeviceID: f.device, Provider: f.provider, Protocol: gateway.SyncProtocol}, nil
}

func (f *fakeStore) changes(_ context.Context, op gateway.SyncChanges) (changes, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if op.Tail {
		return changes{NextCursor: strconv.Itoa(len(f.log))}, nil
	}
	from, _ := strconv.Atoi(op.Cursor)
	var c changes
	i := from
	for ; i < len(f.log) && len(c.Events) < op.Limit; i++ {
		var ev struct {
			DeviceID string `json:"device_id"`
		}
		json.Unmarshal(f.log[i], &ev)
		if ev.DeviceID != op.ExcludeDevice {
			c.Events = append(c.Events, f.log[i])
		}
	}
	c.NextCursor, c.HasMore = strconv.Itoa(i), i < len(f.log)
	return c, nil
}

func (f *fakeStore) apply(_ context.Context, op gateway.SyncApply) ([]applied, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failApply > 0 {
		f.failApply--
		return nil, transient{errors.New("peer down")}
	}
	var out []applied
	for _, raw := range op.Events {
		var ev struct {
			EventID, MemoryID string `json:"-"`
		}
		var m map[string]string
		json.Unmarshal(raw, &m)
		ev.EventID, ev.MemoryID = m["event_id"], m["memory_id"]
		switch {
		case f.seen[ev.EventID]:
			out = append(out, applied{EventID: ev.EventID, Status: "duplicate"})
		case f.conflicts[ev.MemoryID]:
			cur := fmt.Sprintf(`{"event_id":"cur-%s","memory_id":%q}`, f.device, ev.MemoryID)
			out = append(out, applied{EventID: ev.EventID, Status: "conflict", Current: json.RawMessage(cur)})
		default:
			f.seen[ev.EventID] = true
			f.log = append(f.log, raw) // applied events join the log, as in Mnemosyne
			out = append(out, applied{EventID: ev.EventID, Status: "applied"})
		}
	}
	return out, nil
}

// Replicate lets the fake serve as the runner's resolver.
func (f *fakeStore) Replicate(_ context.Context, op gateway.Op) (json.RawMessage, error) {
	r, ok := op.(gateway.SyncResolve)
	if !ok {
		return nil, errors.New("unexpected op")
	}
	f.mu.Lock()
	f.resolved = append(f.resolved, r)
	f.mu.Unlock()
	if f.stale {
		return json.RawMessage(`{"stale":true,"current":{"event_id":"new","memory_id":"m1"}}`), nil
	}
	return json.RawMessage(`{"event_id":"r"}`), nil
}

func newRunner(t *testing.T, db *DB, local, remote *fakeStore, opt Options) *Runner {
	t.Helper()
	opt.RetryBase = time.Millisecond
	return &Runner{db: db, endpoint: "https://peer", local: local, remote: remote, resolver: local,
		opt: opt.withDefaults(), log: slog.New(slog.DiscardHandler)}
}

func openDB(t *testing.T) *DB {
	t.Helper()
	db, err := OpenDB(filepath.Join(t.TempDir(), "sync.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestRunBothDirectionsAndSecondRunEmpty(t *testing.T) {
	db := openDB(t)
	local, remote := newFake("L"), newFake("R")
	local.write("l1", "m1")
	remote.write("r1", "m2")
	remote.write("r2", "m3")
	r := newRunner(t, db, local, remote, Options{History: true, Batch: 1})
	rep, err := r.Run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if rep["pull"]["applied"] != 2 || rep["push"]["applied"] != 1 {
		t.Fatalf("first run: %v", rep)
	}
	// Applied events must not echo back: the second run moves nothing.
	if rep, err = r.Run(t.Context()); err != nil || len(rep["pull"])+len(rep["push"]) != 0 {
		t.Fatalf("second run: %v %v", rep, err)
	}
}

func TestWithoutHistoryStartsAtTail(t *testing.T) {
	db := openDB(t)
	local, remote := newFake("L"), newFake("R")
	remote.write("old", "m1")
	r := newRunner(t, db, local, remote, Options{})
	if rep, err := r.Run(t.Context()); err != nil || rep["pull"]["applied"] != 0 {
		t.Fatalf("first run copied history: %v %v", rep, err)
	}
	remote.write("new", "m2")
	if rep, err := r.Run(t.Context()); err != nil || rep["pull"]["applied"] != 1 {
		t.Fatalf("later change not pulled: %v %v", rep, err)
	}
}

func TestConflictFlaggedAndSettled(t *testing.T) {
	db := openDB(t)
	local, remote := newFake("L"), newFake("R")
	local.conflicts["m1"] = true
	remote.write("r1", "m1")
	r := newRunner(t, db, local, remote, Options{History: true, Direction: "pull"})
	rep, err := r.Run(t.Context())
	if err != nil || rep["pull"]["conflict"] != 1 {
		t.Fatalf("run: %v %v", rep, err)
	}
	// A replayed batch (cursor lost after apply) must not flag twice.
	if err := db.Commit("https://peer", "pull", "0", false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	cs, _ := db.Conflicts(false)
	if len(cs) != 1 || cs[0].Kind != "conflict" || cs[0].MemoryID != "m1" || len(cs[0].Current) == 0 {
		t.Fatalf("conflicts: %+v", cs)
	}
	if err := db.Decide(cs[0].ID, "local"); err != nil {
		t.Fatal(err)
	}
	if rep, err = r.Run(t.Context()); err != nil || rep["settled"]["local"] != 1 {
		t.Fatalf("settle: %v %v", rep, err)
	}
	// local on a pull conflict: this store's version (Current) wins over Incoming.
	if len(local.resolved) != 1 || string(local.resolved[0].Event) != string(cs[0].Current) || local.resolved[0].Parents[0] != "r1" {
		t.Fatalf("resolve: %+v", local.resolved)
	}
	if cs, _ = db.Conflicts(false); len(cs) != 0 {
		t.Fatalf("still open: %+v", cs)
	}
}

func TestStaleDecisionReopensWithLatestLocalVersion(t *testing.T) {
	for _, dir := range []string{"pull", "push"} {
		t.Run(dir, func(t *testing.T) {
			db := openDB(t)
			local, remote := newFake("L"), newFake("R")
			if dir == "pull" {
				remote.write("peer", "m1")
				local.conflicts["m1"] = true
			} else {
				local.write("cur-L", "m1")
				remote.conflicts["m1"] = true
			}
			r := newRunner(t, db, local, remote, Options{History: true, Direction: dir})
			if _, err := r.Run(t.Context()); err != nil {
				t.Fatal(err)
			}
			local.stale = true
			for i, version := range []string{"cur-L", "new"} {
				cs, err := db.Conflicts(false)
				if err != nil || len(cs) != 1 || cs[0].Status != "open" || cs[0].Decision != "" {
					t.Fatalf("open flags: %v %v", cs, err)
				}
				if err := db.Decide(cs[0].ID, "remote"); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(t.Context()); err != nil {
					t.Fatal(err)
				}
				if len(local.resolved) != i+1 || local.resolved[i].ExpectedLocal != version {
					t.Fatalf("want local version %s, got %+v", version, local.resolved)
				}
				local.stale = false
			}
		})
	}
}

func TestDecideRules(t *testing.T) {
	db := openDB(t)
	err := db.Commit("p", "pull", "1", false, []Conflict{{EventID: "e", MemoryID: "m", Kind: "error", Incoming: json.RawMessage(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	cs, _ := db.Conflicts(false)
	for _, d := range []string{"local", "remote", "newest"} {
		if db.Decide(cs[0].ID, d) == nil {
			t.Errorf("decision %q accepted for an error", d)
		}
	}
	if err := db.Decide(cs[0].ID, "dismiss"); err != nil {
		t.Fatal(err)
	}
	if db.Decide(999, "dismiss") == nil {
		t.Error("unknown id accepted")
	}
}

func TestTransientApplyRetried(t *testing.T) {
	db := openDB(t)
	local, remote := newFake("L"), newFake("R")
	local.write("l1", "m1")
	remote.failApply = 2
	r := newRunner(t, db, local, remote, Options{History: true, Direction: "push"})
	if rep, err := r.Run(t.Context()); err != nil || rep["push"]["applied"] != 1 {
		t.Fatalf("run: %v %v", rep, err)
	}
	remote.failApply = 10
	local.write("l2", "m2")
	if _, err := r.Run(t.Context()); err == nil {
		t.Fatal("run succeeded past the retry limit")
	}
	// The failed batch's cursor did not advance: the next run sends it.
	remote.failApply = 0
	if rep, err := r.Run(t.Context()); err != nil || rep["push"]["applied"] != 1 {
		t.Fatalf("resume: %v %v", rep, err)
	}
}

func TestPeerChecks(t *testing.T) {
	db := openDB(t)
	local := newFake("L")
	for _, tc := range []struct {
		name   string
		remote *fakeStore
	}{
		{"same identity", newFake("L")},
		{"other provider", func() *fakeStore { f := newFake("R"); f.provider = "mem0"; return f }()},
	} {
		if _, err := newRunner(t, db, local, tc.remote, Options{}).Run(t.Context()); err == nil {
			t.Errorf("%s: run accepted", tc.name)
		}
	}
	if _, err := newRunner(t, db, local, newFake("R"), Options{}).Run(t.Context()); err != nil {
		t.Fatal(err)
	}
	// A restored or replaced peer store has a new identity: refuse until reset.
	if _, err := newRunner(t, db, local, newFake("R2"), Options{}).Run(t.Context()); err == nil {
		t.Fatal("changed identity accepted")
	}
	if err := db.Reset(); err != nil {
		t.Fatal(err)
	}
	if _, err := newRunner(t, db, local, newFake("R2"), Options{}).Run(t.Context()); err != nil {
		t.Fatalf("after reset: %v", err)
	}
}
