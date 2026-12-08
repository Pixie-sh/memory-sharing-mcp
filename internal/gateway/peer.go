package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pixie-sh/memory-sharing-mcp/internal/provider"
)

const (
	RecallHopHeader = "X-MSM-Hops"
	maxRecallHops   = 3
	maxPeerBody     = 16 << 20 // up to 50 results with full, JSON-escaped content
)

type recallMemory struct {
	provider.Memory
	Node   string `json:"node,omitempty"`
	PeerID string `json:"peer_id,omitempty"`
}

type recallResult struct {
	Results []recallMemory `json:"results"`
}

// RecallPeer is one optional next hop. It is safe for concurrent recalls.
type RecallPeer struct {
	endpoint, node, secret string
	minScore               float64
	client                 http.Client
	log                    *slog.Logger
}

// NewRecallPeer configures a peer without contacting it.
func NewRecallPeer(endpoint, secret string, timeout time.Duration, minScore float64, log *slog.Logger) (*RecallPeer, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(endpoint, "?#") || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return nil, errors.New("next.endpoint must be a base URL without a path, credentials, query, or fragment")
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback())) {
		return nil, errors.New("next.endpoint requires https, or http on loopback")
	}
	u.Path = ""
	return &RecallPeer{
		endpoint: u.String(), node: u.Host, secret: secret, minScore: minScore, log: log,
		client: http.Client{
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (p *RecallPeer) fallback(ctx context.Context, op Recall, local []recallMemory) []recallMemory {
	if op.Hops < 0 || op.Hops >= maxRecallHops {
		return local
	}
	if len(local) > 0 {
		// Providers return the best match first. A missing score isn't a weak match.
		if score := local[0].Score; p.minScore == 0 || score == nil || *score >= p.minScore {
			return local
		}
	}
	if op.TopK == 0 {
		op.TopK = 5
	}
	peer := p.fetch(ctx, op)
	p.log.Info("recall fallback", "node", p.node, "local", len(local), "peer", len(peer))
	if len(peer) == 0 {
		return local
	}
	return append(peer, local...)[:min(op.TopK, len(peer)+len(local))]
}

func (p *RecallPeer) fetch(ctx context.Context, op Recall) []recallMemory {
	fail := func(reason string, status int) []recallMemory {
		p.log.Warn("recall peer failed", "node", p.node, "reason", reason, "status", status)
		return nil
	}
	body, _ := json.Marshal(struct {
		Query string `json:"query"`
		TopK  int    `json:"top_k"`
	}{op.Query, op.TopK})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/v1/recall", bytes.NewReader(body))
	if err != nil {
		return fail("request", 0)
	}
	req.Header.Set("Authorization", "Bearer "+p.secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(RecallHopHeader, strconv.Itoa(op.Hops+1))
	resp, err := p.client.Do(req)
	if err != nil {
		return fail("transport", 0)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fail("http", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPeerBody+1))
	var r recallResult
	if err != nil || len(data) > maxPeerBody || json.Unmarshal(data, &r) != nil || r.Results == nil || len(r.Results) > op.TopK {
		return fail("response", 0)
	}
	for i := range r.Results {
		m := &r.Results[i]
		if m.ID == "" || m.Memory.Memory == "" {
			return fail("response", 0)
		}
		if m.Node == "" || m.PeerID == "" {
			m.Node, m.PeerID = p.node, m.ID
		}
		// Copied stores can contain the same provider ID. Never let this ID
		// pass local forget validation, even if the underlying ID exists here.
		m.ID = "remote:" + m.Node + ":" + m.PeerID
	}
	return r.Results
}

// forget asks the peer to forget id. Unlike recall, every peer failure is the
// caller's error: a lost reply may hide an applied delete.
func (p *RecallPeer) forget(ctx context.Context, id string, hops int) (json.RawMessage, error) {
	// The host stays in the log only; client errors must not disclose the chain.
	fail := func(reason string, status int, err error) (json.RawMessage, error) {
		p.log.Warn("forget peer failed", "node", p.node, "reason", reason, "status", status)
		return nil, err
	}
	body, _ := json.Marshal(map[string]string{"id": id})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/v1/forget", bytes.NewReader(body))
	if err != nil {
		return fail("request", 0, ErrValidation)
	}
	req.Header.Set("Authorization", "Bearer "+p.secret)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(RecallHopHeader, strconv.Itoa(hops+1))
	resp, err := p.client.Do(req)
	if err != nil {
		return fail("transport", 0, provider.ErrIndeterminate)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	// 400: a well-formed ID never draws a 400, so one means a misconfigured peer.
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: memory not found on any node", ErrNotFound)
	case http.StatusBadRequest:
		return fail("http", resp.StatusCode, ErrNotFound)
	case http.StatusUnauthorized, http.StatusForbidden:
		return fail("http", resp.StatusCode, ErrForbidden)
	case http.StatusTooManyRequests:
		return fail("http", resp.StatusCode, ErrBusy)
	default:
		return fail("http", resp.StatusCode, provider.ErrIndeterminate)
	}
	var r struct {
		Deleted bool   `json:"deleted"`
		Hidden  bool   `json:"hidden"`
		Node    string `json:"node,omitempty"`
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil || json.Unmarshal(data, &r) != nil {
		return fail("response", 0, provider.ErrIndeterminate)
	}
	if !r.Deleted && !r.Hidden { // a peer older than forget chaining
		return nil, fmt.Errorf("%w: memory not found on any node", ErrNotFound)
	}
	if r.Node == "" {
		r.Node = p.node
	}
	return json.Marshal(r)
}
