package replica

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/pixie-sh/memory-sharing-mcp/internal/gateway"
)

// Options configure a Runner. Zero values select the defaults noted.
type Options struct {
	Direction string // "pull", "push", or "both" (default), from this node's view
	Policy    string // "flag" (default) or "last_writer_wins"
	Deletes   bool   // propagate deletions; off by default
	History   bool   // on first contact, send existing memories too, not only later changes
	Batch     int    // changes per batch, default 50
	Retries   *int   // retries of a transient failure per step; nil means 3, 0 disables
	RetryBase time.Duration
}

func (o Options) withDefaults() Options {
	if o.Direction == "" {
		o.Direction = "both"
	}
	if o.Policy == "" {
		o.Policy = "flag"
	}
	if o.Batch <= 0 {
		o.Batch = 50
	}
	if o.Retries == nil || *o.Retries < 0 {
		n := 3
		if o.Retries != nil {
			n = 0
		}
		o.Retries = &n
	}
	if o.RetryBase <= 0 {
		o.RetryBase = time.Second
	}
	return o
}

// Local is this node's store; *gateway.Gateway satisfies it.
type Local interface {
	Replicate(ctx context.Context, op gateway.Op) (json.RawMessage, error)
}

type info struct {
	DeviceID string `json:"device_id"`
	Provider string `json:"provider"`
	Protocol int    `json:"protocol"`
}

type changes struct {
	Events     []json.RawMessage `json:"events"`
	NextCursor string            `json:"next_cursor"`
	HasMore    bool              `json:"has_more"`
}

type applied struct {
	EventID string          `json:"event_id"`
	Status  string          `json:"status"`
	Reason  string          `json:"reason"`
	Current json.RawMessage `json:"current"`
}

// store is one side of a transfer.
type store interface {
	info(ctx context.Context) (info, error)
	changes(ctx context.Context, op gateway.SyncChanges) (changes, error)
	apply(ctx context.Context, op gateway.SyncApply) ([]applied, error)
}

type localStore struct{ l Local }

// ErrCursorMismatch means a store's change log no longer holds a checkpoint's
// event: the store was restored, vacuumed, or rewritten.
var ErrCursorMismatch = errors.New("a store's change log no longer matches the saved checkpoint (restored or rewritten?); check both stores, then run 'sync reset' to replay")

func (s localStore) do(ctx context.Context, op gateway.Op, out any) error {
	raw, err := s.l.Replicate(ctx, op)
	if err != nil {
		if strings.HasPrefix(err.Error(), "CursorMismatch") {
			return ErrCursorMismatch
		}
		return err
	}
	return json.Unmarshal(raw, out)
}

func (s localStore) info(ctx context.Context) (i info, err error) {
	return i, s.do(ctx, gateway.SyncInfo{}, &i)
}

func (s localStore) changes(ctx context.Context, op gateway.SyncChanges) (c changes, err error) {
	return c, s.do(ctx, op, &c)
}

func (s localStore) apply(ctx context.Context, op gateway.SyncApply) ([]applied, error) {
	var r struct{ Results []applied }
	return r.Results, s.do(ctx, op, &r)
}

// Remote is the peer gateway's replication API, reached with a sync key.
type Remote struct {
	base, secret string
	client       http.Client
}

// maxRemoteBody bounds one response: a full batch of maximal memories.
const maxRemoteBody = 32 << 20

// NewRemote checks endpoint (as gateway.BaseURL) without contacting it.
func NewRemote(endpoint, secret string, timeout time.Duration) (*Remote, error) {
	base, err := gateway.BaseURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("sync.%w", err)
	}
	return &Remote{base: base, secret: secret, client: http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// transient marks failures worth retrying: transport errors, 429, and 5xx.
type transient struct{ error }

func (r *Remote) call(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.base+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+r.secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return transient{fmt.Errorf("peer %s: unreachable", path)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRemoteBody+1))
	if err != nil {
		return transient{fmt.Errorf("peer %s: read: %v", path, err)}
	}
	if resp.StatusCode != http.StatusOK {
		var e struct{ Error, Message string }
		json.Unmarshal(data, &e)
		if strings.Contains(e.Message, "CursorMismatch") {
			return ErrCursorMismatch
		}
		err := fmt.Errorf("peer %s: HTTP %d %s: %s", path, resp.StatusCode, e.Error, e.Message)
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			return transient{err}
		}
		return err
	}
	if len(data) > maxRemoteBody || json.Unmarshal(data, out) != nil {
		return fmt.Errorf("peer %s: malformed response", path)
	}
	return nil
}

type remoteStore struct{ r *Remote }

func (s remoteStore) info(ctx context.Context) (i info, err error) {
	return i, s.r.call(ctx, "/v1/sync/info", struct{}{}, &i)
}

func (s remoteStore) changes(ctx context.Context, op gateway.SyncChanges) (c changes, err error) {
	in := map[string]any{"cursor": op.Cursor, "limit": op.Limit, "exclude_device": op.ExcludeDevice, "tail": op.Tail}
	return c, s.r.call(ctx, "/v1/sync/changes", in, &c)
}

func (s remoteStore) apply(ctx context.Context, op gateway.SyncApply) ([]applied, error) {
	var r struct{ Results []applied }
	in := map[string]any{"events": op.Events, "policy": op.Policy, "deletes": op.Deletes}
	return r.Results, s.r.call(ctx, "/v1/sync/apply", in, &r)
}

// Runner replicates between this node's store and one peer.
type Runner struct {
	db       *DB
	endpoint string
	local    store
	remote   store
	resolver Local // settles flagged changes on this node's store
	opt      Options
	log      *slog.Logger
	mu       sync.Mutex
	li, ri   info // both stores' identities, from start
}

func NewRunner(db *DB, local Local, remote *Remote, opt Options, log *slog.Logger) *Runner {
	return &Runner{db: db, endpoint: remote.base, local: localStore{local}, resolver: local, remote: remoteStore{remote}, opt: opt.withDefaults(), log: log}
}

// Report counts change outcomes per direction ("pull", "push") and status.
type Report map[string]map[string]int

// ErrRunning means another run holds the runner.
var ErrRunning = errors.New("a sync run is already in progress")

// Run syncs once: it settles decided flags, then transfers each direction
// until both change logs are drained. Every committed batch advances its
// checkpoint, so a failed run resumes where it stopped.
func (r *Runner) Run(ctx context.Context) (Report, error) {
	if !r.mu.TryLock() {
		return nil, ErrRunning
	}
	defer r.mu.Unlock()
	rep := Report{}
	if err := r.start(ctx, rep); err != nil {
		return rep, err
	}
	if err := r.pull(ctx, rep); err != nil {
		return rep, err
	}
	return rep, r.push(ctx, rep)
}

// start checks both stores' identities and settles decided flags.
func (r *Runner) start(ctx context.Context, rep Report) error {
	if err := r.retry(ctx, func() (err error) { r.li, err = r.local.info(ctx); return }); err != nil {
		return fmt.Errorf("local store: %w", err)
	}
	if err := r.retry(ctx, func() (err error) { r.ri, err = r.remote.info(ctx); return }); err != nil {
		return err
	}
	li, ri := r.li, r.ri
	switch {
	case ri.Protocol != gateway.SyncProtocol:
		return fmt.Errorf("peer speaks sync protocol %d, this node %d", ri.Protocol, gateway.SyncProtocol)
	case ri.Provider != li.Provider:
		return fmt.Errorf("peer provider %q differs from %q", ri.Provider, li.Provider)
	case ri.DeviceID == "" || ri.DeviceID == li.DeviceID:
		return errors.New("peer reports this store's own sync identity (a copied store?); give one of them a fresh identity")
	}
	if err := r.db.CheckPeer(r.endpoint, li.DeviceID, ri.DeviceID); err != nil {
		return err
	}
	return r.settle(ctx, rep)
}

func (r *Runner) pull(ctx context.Context, rep Report) error {
	if r.opt.Direction == "push" {
		return nil
	}
	return r.transfer(ctx, "pull", r.remote, r.local, r.li.DeviceID, rep)
}

func (r *Runner) push(ctx context.Context, rep Report) error {
	if r.opt.Direction == "pull" {
		return nil
	}
	return r.transfer(ctx, "push", r.local, r.remote, r.ri.DeviceID, rep)
}

func (r *Runner) transfer(ctx context.Context, dir string, src, dst store, dstDevice string, rep Report) error {
	count := map[string]int{}
	rep[dir] = count
	cursor, replay, ok, err := r.db.Cursor(r.endpoint, dir)
	if err != nil {
		return err
	}
	if !ok && !r.opt.History {
		// Without history, replication starts at the source's newest change.
		var c changes
		if err := r.retry(ctx, func() (err error) { c, err = src.changes(ctx, gateway.SyncChanges{Tail: true}); return }); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		cursor = c.NextCursor
		if err := r.db.Commit(r.endpoint, dir, cursor, false, nil); err != nil {
			return err
		}
	}
	for {
		exclude := dstDevice
		if replay {
			exclude = "" // recovery: return each store's own changes too, in case a restore lost them
		}
		// Fetch first: the apply below holds the receiving store's lock, and
		// must never wait on the network.
		var c changes
		op := gateway.SyncChanges{Cursor: cursor, Limit: r.opt.Batch, ExcludeDevice: exclude}
		if err := r.retry(ctx, func() (err error) { c, err = src.changes(ctx, op); return }); err != nil {
			return fmt.Errorf("%s changes: %w", dir, err)
		}
		if len(c.Events) == 0 {
			if next := cmp.Or(c.NextCursor, cursor); next != cursor || replay {
				return r.db.Commit(r.endpoint, dir, next, false, nil)
			}
			return nil
		}
		if c.NextCursor == "" || len(c.Events) > r.opt.Batch {
			return fmt.Errorf("%s changes: malformed batch", dir)
		}
		var res []applied
		start := time.Now()
		aop := gateway.SyncApply{Events: c.Events, Policy: r.opt.Policy, Deletes: r.opt.Deletes}
		if err := r.retry(ctx, func() (err error) { res, err = dst.apply(ctx, aop); return }); err != nil {
			return fmt.Errorf("%s apply: %w", dir, err)
		}
		flagged, err := flags(c.Events, res, count)
		if err != nil {
			return fmt.Errorf("%s apply: %w", dir, err)
		}
		if err := r.db.Commit(r.endpoint, dir, c.NextCursor, replay && c.HasMore, flagged); err != nil {
			return err
		}
		r.log.Info("sync batch", "peer", r.endpoint, "direction", dir, "changes", len(c.Events), "flagged", len(flagged), "apply", time.Since(start), "cursor", c.NextCursor)
		cursor = c.NextCursor
		if !c.HasMore {
			return nil
		}
	}
}

// flags checks a batch's results against its events, counts them, and returns
// the changes a human must settle.
func flags(events []json.RawMessage, res []applied, count map[string]int) ([]Conflict, error) {
	if len(res) != len(events) {
		return nil, errors.New("result count does not match the batch")
	}
	var out []Conflict
	for i, a := range res {
		var ev struct {
			EventID  string `json:"event_id"`
			MemoryID string `json:"memory_id"`
		}
		if json.Unmarshal(events[i], &ev) != nil || ev.EventID == "" || a.EventID != ev.EventID {
			return nil, errors.New("results out of order with the batch")
		}
		count[a.Status]++
		switch a.Status {
		case "applied", "duplicate", "same", "superseded", "skipped", "stale":
		case "conflict", "error":
			out = append(out, Conflict{EventID: ev.EventID, MemoryID: ev.MemoryID, Kind: a.Status, Reason: a.Reason, Incoming: events[i], Current: a.Current})
		default:
			return nil, fmt.Errorf("unknown status %q", a.Status)
		}
	}
	return out, nil
}

func eventID(raw json.RawMessage) string {
	var ev struct {
		ID string `json:"event_id"`
	}
	if json.Unmarshal(raw, &ev) != nil {
		return ""
	}
	return ev.ID
}

// settle carries out recorded decisions. Every settlement is a new change on
// this store, which the push direction then carries to the peer.
func (r *Runner) settle(ctx context.Context, rep Report) error {
	cs, err := r.db.Conflicts(false)
	if err != nil {
		return err
	}
	count := map[string]int{}
	rep["settled"] = count
	for _, c := range cs {
		if c.Status != "decided" || c.Endpoint != r.endpoint {
			continue
		}
		var reason string
		switch c.Decision {
		case "dismiss":
		case "retry":
			target := r.local
			if c.Direction == "push" {
				target = r.remote
			}
			var res []applied
			op := gateway.SyncApply{Events: []json.RawMessage{c.Incoming}, Policy: r.opt.Policy, Deletes: r.opt.Deletes}
			if err := r.retry(ctx, func() (err error) { res, err = target.apply(ctx, op); return }); err != nil {
				return fmt.Errorf("retry flagged change %d: %w", c.ID, err)
			}
			if len(res) != 1 {
				return fmt.Errorf("retry flagged change %d: malformed result", c.ID)
			}
			switch res[0].Status {
			case "conflict":
				if err := r.db.reflag(c.ID, res[0].Current); err != nil {
					return err
				}
				count["reflagged"]++
				continue
			case "error":
				reason = res[0].Reason
			}
		case "local", "remote":
			local, remote := c.Current, c.Incoming
			if c.Direction == "push" {
				local, remote = remote, local
			}
			expected, other := eventID(local), eventID(remote)
			if expected == "" || other == "" {
				reason = "no competing version recorded; decide retry or dismiss"
				break
			}
			winner := local
			if c.Decision == "remote" {
				winner, other = remote, expected
			}
			raw, err := r.resolver.Replicate(ctx, gateway.SyncResolve{Event: winner, Parents: []string{other}, ExpectedLocal: expected})
			if errors.Is(err, gateway.ErrSyncInProgress) || errors.Is(err, gateway.ErrBusy) {
				return err
			}
			if err != nil {
				reason = "resolve failed: " + err.Error()
				break
			}
			var result struct {
				Stale   bool
				Current json.RawMessage
				EventID string `json:"event_id"`
			}
			if json.Unmarshal(raw, &result) != nil || (!result.Stale && result.EventID == "") {
				reason = "malformed resolution result"
			} else if result.Stale {
				if eventID(result.Current) == "" {
					reason = "local version missing; decide retry or dismiss"
					break
				}
				if err := r.db.refresh(c.ID, result.Current); err != nil {
					return err
				}
				count["reflagged"]++
				continue
			}
		}
		if err := r.db.settled(c.ID, reason); err != nil {
			return err
		}
		if reason == "" {
			count[c.Decision]++
		} else {
			count["failed"]++
		}
	}
	return nil
}

// retry runs fn, retrying transient failures with exponential backoff.
func (r *Runner) retry(ctx context.Context, fn func() error) error {
	d := r.opt.RetryBase
	for i := 0; ; i++ {
		err := fn()
		var t transient
		if err == nil || i >= *r.opt.Retries || !(errors.As(err, &t) || errors.Is(err, gateway.ErrSyncInProgress) || errors.Is(err, gateway.ErrBusy) || errors.Is(err, gateway.ErrUnavailable)) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d):
		}
		d = min(2*d, time.Minute)
	}
}

// Group replicates this node's store with several peers as a hub: each run
// first pulls from every peer, then pushes to every peer, so a change made on
// one peer reaches all the others in the same run. A peer that fails is
// skipped for the rest of the run; the others continue.
type Group struct {
	runners []*Runner
	log     *slog.Logger
	mu      sync.Mutex
}

func NewGroup(db *DB, local Local, remotes []*Remote, opt Options, log *slog.Logger) *Group {
	g := &Group{log: log}
	for _, rm := range remotes {
		g.runners = append(g.runners, NewRunner(db, local, rm, opt, log))
	}
	return g
}

// Run syncs once with every peer and returns each peer's report.
func (g *Group) Run(ctx context.Context) (map[string]Report, error) {
	if !g.mu.TryLock() {
		return nil, ErrRunning
	}
	defer g.mu.Unlock()
	reps := map[string]Report{}
	var errs []error
	ok := make([]bool, len(g.runners))
	for i, r := range g.runners {
		rep := Report{}
		reps[r.endpoint] = rep
		err := r.start(ctx, rep)
		if err == nil {
			err = r.pull(ctx, rep)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", r.endpoint, err))
			continue
		}
		ok[i] = true
	}
	for i, r := range g.runners {
		if ok[i] {
			if err := r.push(ctx, reps[r.endpoint]); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", r.endpoint, err))
			}
		}
	}
	return reps, errors.Join(errs...)
}

// Loop runs Run every interval (never, if 0) and on each trigger until ctx
// ends, first at once when onStart. Runs never overlap; ticks and triggers
// that arrive during a run are dropped, not queued.
func (g *Group) Loop(ctx context.Context, interval time.Duration, onStart bool, trigger <-chan struct{}) {
	var tick <-chan time.Time
	if interval > 0 {
		t := time.NewTicker(interval)
		defer t.Stop()
		tick = t.C
	}
	run := onStart
	for {
		if run {
			start := time.Now()
			reps, err := g.Run(ctx)
			if ctx.Err() != nil {
				return // shutting down: an interrupted run resumes from its checkpoint
			}
			for peer, rep := range reps {
				g.log.Info("sync peer", "peer", peer, "report", rep)
			}
			if err != nil {
				g.log.Error("sync run failed", "err", err, "duration", time.Since(start))
			} else {
				g.log.Info("sync run", "peers", len(reps), "duration", time.Since(start))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-tick:
		case <-trigger:
		}
		run = true
	}
}
