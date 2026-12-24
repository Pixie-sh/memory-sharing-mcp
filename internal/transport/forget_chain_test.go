package transport

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pixie-sh/memory-sharing-mcp/internal/gateway"
	"github.com/pixie-sh/memory-sharing-mcp/internal/keys"
)

func TestForgetChain(t *testing.T) {
	for _, tc := range []struct {
		name, local, id, peer, hops string
		noNext, fast                bool
		wantStatus                  int
		wantPeerID                  string
	}{
		{name: "local hit", local: `{"deleted":true,"hidden":false}`, id: "memory:m1", wantStatus: 200},
		{name: "local hide does not chain", local: `{"deleted":false,"hidden":true}`, id: "memory:m1", wantStatus: 200},
		{name: "local miss, peer hit", local: `{}`, id: "memory:m1", peer: "ok", wantStatus: 200, wantPeerID: "memory:m1"},
		{name: "remote id routed", local: `{}`, id: "remote:NODE:memory:p9", peer: "ok", wantStatus: 200, wantPeerID: "memory:p9"},
		{name: "not found anywhere", local: `{}`, id: "memory:m1", peer: "404", wantStatus: 404, wantPeerID: "memory:m1"},
		{name: "no next", local: `{}`, id: "memory:m1", noNext: true, wantStatus: 404},
		{name: "peer forbidden", local: `{}`, id: "memory:m1", peer: "403", wantStatus: 403, wantPeerID: "memory:m1"},
		{name: "peer down", local: `{}`, id: "memory:m1", peer: "down", wantStatus: 502},
		{name: "hop limit", local: `{}`, id: "memory:m1", hops: "3", wantStatus: 404},
		{name: "malformed hop header", local: `{}`, id: "memory:m1", hops: "abc", wantStatus: 404},
		{name: "other node id forwarded unchanged", local: `{}`, id: "remote:OTHER:memory:p9", peer: "ok", wantStatus: 200, wantPeerID: "remote:OTHER:memory:p9"},
		{name: "same host, other port forwarded unchanged", local: `{}`, id: "remote:NODE:8443:memory:p9", peer: "ok", wantStatus: 200, wantPeerID: "remote:NODE:8443:memory:p9"},
		{name: "peer 401 is forbidden", local: `{}`, id: "memory:m1", peer: "401", wantStatus: 403, wantPeerID: "memory:m1"},
		{name: "peer 500 is indeterminate", local: `{}`, id: "memory:m1", peer: "500", wantStatus: 502, wantPeerID: "memory:m1"},
		{name: "peer timeout", local: `{}`, id: "memory:m1", peer: "timeout", fast: true, wantStatus: 502, wantPeerID: "memory:m1"},
		{name: "peer malformed 200", local: `{}`, id: "memory:m1", peer: "garbage", wantStatus: 502, wantPeerID: "memory:m1"},
		{name: "peer both false", local: `{}`, id: "memory:m1", peer: "bothfalse", wantStatus: 404, wantPeerID: "memory:m1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var gotID atomic.Value
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var in struct{ ID string }
				json.NewDecoder(r.Body).Decode(&in)
				gotID.Store(in.ID)
				if r.URL.Path != "/v1/forget" || r.Header.Get("Authorization") != "Bearer s" || r.Header.Get(gateway.RecallHopHeader) != "1" {
					t.Error("wrong peer request")
				}
				switch tc.peer {
				case "404":
					writeError(w, 404, "not_found", "x")
				case "401", "403":
					writeError(w, 403, "forbidden", "x")
				case "500":
					w.WriteHeader(http.StatusInternalServerError)
				case "timeout":
					<-r.Context().Done()
				case "garbage":
					io.WriteString(w, `{"deleted":`)
				case "bothfalse":
					io.WriteString(w, `{"deleted":false,"hidden":false}`)
				default:
					io.WriteString(w, `{"deleted":true,"hidden":false}`)
				}
			}))
			defer peer.Close()
			if tc.peer == "down" {
				peer.Close()
			}
			cfg := gateway.Config{AllowForget: true}
			if !tc.noNext {
				timeout := time.Second
				if tc.fast {
					timeout = 100 * time.Millisecond
				}
				var err error
				cfg.Next, err = gateway.NewRecallPeer(peer.URL, "s", timeout, 0, slog.New(slog.DiscardHandler))
				if err != nil {
					t.Fatal(err)
				}
			}
			e := newEnvWithConfig(t, cfg, func() (json.RawMessage, error) { return json.RawMessage(tc.local), nil })
			maint, _, err := keys.Generate(e.path, "maint", keys.Maintenance)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.ks.Reload(); err != nil {
				t.Fatal(err)
			}
			id := strings.Replace(tc.id, "NODE", strings.TrimPrefix(peer.URL, "http://"), 1)
			req, _ := http.NewRequestWithContext(t.Context(), "POST", e.url+"/v1/forget", strings.NewReader(`{"id":"`+id+`"}`))
			req.Header.Set("Authorization", "Bearer "+maint)
			if tc.hops != "" {
				req.Header.Set(gateway.RecallHopHeader, tc.hops)
			}
			status, body := do(t, req)
			if status != tc.wantStatus {
				t.Fatalf("status %d body %s, want %d", status, body, tc.wantStatus)
			}
			if tc.wantPeerID != "" && gotID.Load() != strings.Replace(tc.wantPeerID, "NODE", strings.TrimPrefix(peer.URL, "http://"), 1) {
				t.Fatalf("peer got id %v, want %s", gotID.Load(), tc.wantPeerID)
			}
			if status == http.StatusOK && calls.Load() > 0 && !strings.Contains(body, `"node":"`+strings.TrimPrefix(peer.URL, "http://")+`"`) {
				t.Fatalf("success body lacks the acting node: %s", body)
			}
			if tc.wantPeerID == "" && calls.Load() != 0 {
				t.Fatalf("peer called %d times", calls.Load())
			}
			if strings.HasPrefix(tc.id, "remote:") && e.fb.count() != 0 {
				t.Fatal("remote id reached the local provider")
			}
		})
	}
}

// A remote: id must pass the same role and allow_forget checks as a local one,
// and must not reach the peer when refused.
func TestForgetRemoteNeedsMaintenanceAndAllowForget(t *testing.T) {
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"deleted":true}`)
	}))
	defer peer.Close()
	next, err := gateway.NewRecallPeer(peer.URL, "s", time.Second, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	id := `{"id":"remote:` + strings.TrimPrefix(peer.URL, "http://") + `:memory:p9"}`
	for _, allow := range []bool{true, false} {
		e := newEnvWithConfig(t, gateway.Config{Next: next, AllowForget: allow}, nil)
		maint, _, err := keys.Generate(e.path, "maint", keys.Maintenance)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.ks.Reload(); err != nil {
			t.Fatal(err)
		}
		for name, tok := range map[string]string{"read-only": e.ro, "read-write": e.rw, "maintenance": maint} {
			if status, _ := e.post("/v1/forget", tok, id); !(allow && name == "maintenance") && status != http.StatusForbidden {
				t.Errorf("allow=%v %s: status %d, want 403", allow, name, status)
			}
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("peer calls = %d, want 1 (only maintenance with allow_forget)", n)
	}
}

// An omitted top_k is sent to the peer as 5, and its results are kept.
func TestRecallChainDefaultTopK(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in recallInput
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.TopK != 5 {
			t.Errorf("peer top_k = %d, err %v; want 5", in.TopK, err)
		}
		io.WriteString(w, `{"results":[{"id":"memory:p1","memory":"from peer"}]}`)
	}))
	defer peer.Close()
	next, err := gateway.NewRecallPeer(peer.URL, "s", time.Second, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvWithConfig(t, gateway.Config{Next: next}, func() (json.RawMessage, error) {
		return json.RawMessage(`{"results":[]}`), nil
	})
	if status, body := e.post("/v1/recall", e.ro, `{"query":"q"}`); status != http.StatusOK || !strings.Contains(body, "from peer") {
		t.Fatalf("status %d body %s", status, body)
	}
}

// A key revoked while the local call runs must not let the miss be forwarded.
func TestForgetMissAfterRevocation(t *testing.T) {
	var calls atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"deleted":true}`)
	}))
	defer peer.Close()
	next, err := gateway.NewRecallPeer(peer.URL, "s", time.Second, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvWithConfig(t, gateway.Config{AllowForget: true, Next: next}, nil)
	maint, maintKey, err := keys.Generate(e.path, "maint", keys.Maintenance)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ks.Reload(); err != nil {
		t.Fatal(err)
	}
	// Revoke the key inside the local forget call: the miss handler must notice
	// before spending the peer's key.
	e.fb.mu.Lock()
	e.fb.reply = func() (json.RawMessage, error) {
		if err := keys.Revoke(e.path, maintKey.ID); err != nil {
			t.Error(err)
		}
		if err := e.ks.Reload(); err != nil {
			t.Error(err)
		}
		return json.RawMessage(`{}`), nil
	}
	e.fb.mu.Unlock()
	status, body := e.post("/v1/forget", maint, `{"id":"memory:m1"}`)
	if status != http.StatusForbidden || !strings.Contains(body, "no longer permits") {
		t.Fatalf("status %d body %s, want 403 no longer permits", status, body)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("peer calls = %d, want 0", n)
	}
}
