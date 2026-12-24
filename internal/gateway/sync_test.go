package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/pixie-sh/memory-sharing-mcp/internal/keys"
)

var syncer = keys.Key{ID: "key_sy", Name: "master", Role: keys.Sync}

func TestSyncPermissions(t *testing.T) {
	ev := []json.RawMessage{json.RawMessage(`{"event_id":"e"}`)}
	for _, tc := range []struct {
		key    keys.Key
		op     Op
		server bool
		want   bool
	}{
		{syncer, SyncInfo{}, true, true},
		{syncer, SyncChanges{}, true, true},
		{syncer, SyncApply{Events: ev, Policy: "flag"}, true, true},
		{syncer, SyncInfo{}, false, false},
		{syncer, Recall{Query: "q"}, true, false},
		{syncer, Remember{Content: "c"}, true, false},
		{syncer, SyncResolve{Event: ev[0]}, true, false}, // Replicate only
		{admin, SyncInfo{}, true, false},
		{reader, SyncChanges{}, true, false},
	} {
		f := &fake{call: func(context.Context, string, any) (json.RawMessage, error) {
			return json.RawMessage(`{"device_id":"d","results":[]}`), nil
		}}
		g, _ := open(t, Config{SyncServer: tc.server}, newKeys(syncer, admin, reader), f)
		_, err := g.Do(context.Background(), tc.key, tc.op)
		if tc.want != (err == nil) || (!tc.want && !errors.Is(err, ErrForbidden)) {
			t.Errorf("%s %s server=%v: err = %v, want allowed=%v", tc.key.Role, tc.op.name(), tc.server, err, tc.want)
		}
	}
}

// Without SyncAcceptDeletes, a peer's request to apply deletions is overridden.
func TestSyncApplyDeletesNeedServerOptIn(t *testing.T) {
	ev := []json.RawMessage{json.RawMessage(`{"event_id":"e"}`)}
	for _, accept := range []bool{false, true} {
		f := &fake{call: func(context.Context, string, any) (json.RawMessage, error) {
			return json.RawMessage(`{"results":[]}`), nil
		}}
		g, _ := open(t, Config{SyncServer: true, SyncAcceptDeletes: accept}, newKeys(syncer), f)
		if _, err := g.Do(context.Background(), syncer, SyncApply{Events: ev, Policy: "flag", Deletes: true}); err != nil {
			t.Fatal(err)
		}
		if got := f.argsSeen()[0].(map[string]any)["deletes"]; got != accept {
			t.Errorf("accept=%v: deletes sent to provider = %v", accept, got)
		}
	}
}

func TestSyncValidation(t *testing.T) {
	g, _ := open(t, Config{SyncServer: true}, newKeys(syncer), &fake{})
	ev := json.RawMessage(`{}`)
	for _, op := range []Op{
		SyncChanges{Limit: MaxSyncBatch + 1},
		SyncApply{Policy: "flag"},
		SyncApply{Events: []json.RawMessage{ev}, Policy: "newest"},
		SyncApply{Events: make([]json.RawMessage, MaxSyncBatch+1), Policy: "flag"},
	} {
		if _, err := g.Do(context.Background(), syncer, op); !errors.Is(err, ErrValidation) {
			t.Errorf("%s %+v: err = %v, want ErrValidation", op.name(), op, err)
		}
	}
	if _, err := g.Replicate(context.Background(), Recall{Query: "q"}); !errors.Is(err, ErrValidation) {
		t.Errorf("Replicate(Recall) = %v, want ErrValidation", err)
	}
	if _, err := g.Replicate(context.Background(), SyncResolve{}); !errors.Is(err, ErrValidation) {
		t.Errorf("SyncResolve without event = %v, want ErrValidation", err)
	}
}

// While an apply is queued or running, new work is refused at once with
// ErrSyncInProgress; the lock is released when the apply finishes.
func TestSyncApplyLock(t *testing.T) {
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	g, _ := open(t, Config{SyncServer: true}, newKeys(syncer, reader), blocking(started, release))
	ev := []json.RawMessage{json.RawMessage(`{"event_id":"e"}`)}
	apply := asyncDo(context.Background(), g, syncer, SyncApply{Events: ev, Policy: "flag"})
	wait(t, started)
	if !g.Syncing() {
		t.Fatal("Syncing() = false during apply")
	}
	if _, err := g.Do(context.Background(), reader, Stats{}); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("stats during apply: %v, want ErrSyncInProgress", err)
	}
	if _, err := g.Do(context.Background(), syncer, SyncApply{Events: ev, Policy: "flag"}); !errors.Is(err, ErrSyncInProgress) {
		t.Fatalf("second apply: %v, want ErrSyncInProgress", err)
	}
	close(release)
	if r := wait(t, apply); r.err != nil {
		t.Fatal(r.err)
	}
	if _, err := g.Do(context.Background(), reader, Stats{}); err != nil {
		t.Fatalf("stats after apply: %v", err)
	}
}

// A provider error during apply still releases the lock.
func TestSyncApplyLockReleasedOnError(t *testing.T) {
	f := &fake{call: func(_ context.Context, op string, _ any) (json.RawMessage, error) {
		if op == "sync_apply" {
			return nil, errors.New("backend died")
		}
		return json.RawMessage(`{}`), nil
	}}
	g, _ := open(t, Config{SyncServer: true}, newKeys(syncer, reader), f, &fake{})
	ev := []json.RawMessage{json.RawMessage(`{"event_id":"e"}`)}
	if _, err := g.Do(context.Background(), syncer, SyncApply{Events: ev, Policy: "flag"}); err == nil {
		t.Fatal("apply succeeded on a dead backend")
	}
	if g.Syncing() {
		t.Fatal("lock held after a failed apply")
	}
}
