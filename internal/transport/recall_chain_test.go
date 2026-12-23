package transport

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pixie-sh/memory-sharing-mcp/internal/gateway"
	"github.com/pixie-sh/memory-sharing-mcp/internal/provider"
)

func TestRecallChain(t *testing.T) {
	const empty = `{"results":[]}`
	const local = `{"results":[{"id":"same","memory":"local","score":0}]}`
	const peerReply = `{"results":[{"id":"memory:same","memory":"peer result","provider":"memory","score":0.8}]}`
	const secret = "peer-test-secret"
	for _, tc := range []struct {
		name, local, status string
		minScore            float64
		wantCalls           int32
		wantPeer, wantWarn  bool
	}{
		{name: "disabled", local: empty},
		{name: "strong", local: strings.Replace(local, `:0}`, `:0.7}`, 1), minScore: 0.5},
		{name: "unscored", local: strings.Replace(local, `,"score":0`, ``, 1), minScore: 0.5},
		{name: "threshold off", local: local},
		{name: "empty", local: empty, wantCalls: 1, wantPeer: true},
		{name: "weak", local: local, minScore: 0.5, wantCalls: 1, wantPeer: true},
		{name: "peer empty", local: local, minScore: 0.5, status: "empty", wantCalls: 1},
		{name: "down", local: empty, status: "down", wantWarn: true},
		{name: "timeout", local: empty, status: "timeout", wantCalls: 1, wantWarn: true},
		{name: "unauthorized", local: empty, status: "401", wantCalls: 1, wantWarn: true},
		{name: "server error", local: local, minScore: 0.5, status: "500", wantCalls: 1, wantWarn: true},
		{name: "bad response", local: empty, status: "malformed", wantCalls: 1, wantWarn: true},
		{name: "redirect not followed", local: empty, status: "redirect", wantCalls: 1, wantWarn: true},
		{name: "local error", local: "error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var in recallInput
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Query != "private query" || in.TopK != 2 || r.Method != "POST" || r.URL.Path != "/v1/recall" || r.Header.Get(gateway.RecallHopHeader) != "1" || r.Header.Get("Authorization") != "Bearer "+secret {
					t.Error("wrong peer request")
				}
				switch tc.status {
				case "timeout":
					<-r.Context().Done()
				case "401":
					w.WriteHeader(http.StatusUnauthorized)
				case "500":
					w.WriteHeader(http.StatusInternalServerError)
					io.WriteString(w, "private response")
				case "malformed":
					io.WriteString(w, `{"results":[null]}`)
				case "redirect":
					http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
				case "empty":
					io.WriteString(w, empty)
				default:
					io.WriteString(w, peerReply)
				}
			}))
			defer peer.Close()
			if tc.status == "down" {
				peer.Close()
			}
			var cfg gateway.Config
			logs := &syncBuf{}
			if tc.name != "disabled" {
				timeout := 2 * time.Second
				if tc.status == "timeout" {
					timeout = 100 * time.Millisecond
				}
				var err error
				cfg.Next, err = gateway.NewRecallPeer(peer.URL, secret, timeout, tc.minScore, slog.New(slog.NewTextHandler(logs, nil)))
				if err != nil {
					t.Fatal(err)
				}
			}
			e := newEnvWithConfig(t, cfg, func() (json.RawMessage, error) {
				if tc.local == "error" {
					return nil, &provider.OpError{Msg: "BackendError"}
				}
				return json.RawMessage(tc.local), nil
			})
			status, body := e.post("/v1/recall", e.ro, `{"query":"private query","top_k":2}`)
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("peer calls = %d, want %d", got, tc.wantCalls)
			}
			if line := logs.String(); strings.Contains(line, "level=WARN") != tc.wantWarn || strings.Contains(line, secret) || strings.Contains(line, "private") {
				t.Errorf("unexpected peer log: %q", line)
			}
			if tc.local == "error" {
				expectError(t, status, body, http.StatusUnprocessableEntity, "provider")
				return
			}
			if status != http.StatusOK {
				t.Fatalf("recall: %d %s", status, body)
			}
			wantLocal := strings.Replace(tc.local, `"id":"same","memory":"local"`, `"id":"memory:same","memory":"local","provider":"memory"`, 1)
			if !tc.wantPeer {
				if body != wantLocal {
					t.Fatalf("got %s, want unchanged local %s", body, wantLocal)
				}
				return
			}
			node := strings.TrimPrefix(peer.URL, "http://")
			id := "remote:" + node + ":memory:same"
			item := fmt.Sprintf(`{"id":%q,"memory":"peer result","provider":"memory","score":0.8,"node":%q,"peer_id":"memory:same"}`, id, node)
			want := `{"results":[` + item + `]}`
			if tc.local != empty {
				want = strings.Replace(wantLocal, `[{`, `[`+item+`,{`, 1)
			}
			if body != want {
				t.Fatalf("got %s, want %s", body, want)
			}
		})
	}
}

func TestRecallChainLoop(t *testing.T) {
	peer := httptest.NewUnstartedServer(nil)
	log := slog.New(slog.DiscardHandler)
	next, err := gateway.NewRecallPeer("http://"+peer.Listener.Addr().String(), "test-peer", 2*time.Second, 0, log)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvWithConfig(t, gateway.Config{Next: next}, nil)
	// Send peer requests back to the same gateway, without changing the hop marker.
	h := Handler(e.g, e.ks, log)
	peer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+e.ro)
		h.ServeHTTP(w, r)
	})
	peer.Start()
	defer peer.Close()
	// The visited marker stops the request on its first return, before the hop limit.
	status, body := e.post("/v1/recall", e.ro, `{"query":"loop"}`)
	if status != http.StatusOK || body != `{"results":[]}` || e.fb.count() != 1 {
		t.Fatalf("loop: status=%d body=%s provider calls=%d, want 1", status, body, e.fb.count())
	}

	// Without the visited marker, the hop limit still ends the loop.
	strip := peer.Config.Handler
	peer.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(gateway.VisitedHeader)
		strip.ServeHTTP(w, r)
	})
	if status, _ := e.post("/v1/recall", e.ro, `{"query":"loop"}`); status != http.StatusOK || e.fb.count() != 5 {
		t.Fatalf("hop backstop: status=%d provider calls=%d, want 5", status, e.fb.count())
	}

	req := httptest.NewRequest("POST", "/v1/recall", strings.NewReader(`{"query":"bad marker"}`))
	req.Header.Set("Authorization", "Bearer "+e.ro)
	req.Header.Set(gateway.RecallHopHeader, "bad")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || e.fb.count() != 6 {
		t.Fatalf("malformed marker forwarded: status=%d calls=%d", w.Code, e.fb.count())
	}

	req = httptest.NewRequest("POST", "/v1/recall", strings.NewReader(`{"query":"bad visited"}`))
	req.Header.Set("Authorization", "Bearer "+e.ro)
	req.Header.Set(gateway.VisitedHeader, "a,,b")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusOK || e.fb.count() != 7 {
		t.Fatalf("malformed visited forwarded: status=%d calls=%d", w.Code, e.fb.count())
	}
}
