package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pixie-sh/memory-sharing-mcp/internal/provider"
)

const (
	RecallHopHeader = "X-MSM-Hops"
	// VisitedHeader lists the per-process node IDs a chained request has passed
	// through, comma-separated, so a request never returns to a node it visited.
	VisitedHeader = "X-MSM-Visited"
	maxRecallHops = 3
	// MaxVisited bounds an inbound visited list: one ID per hop, plus the sender.
	MaxVisited  = maxRecallHops + 1
	maxPeerBody = 16 << 20 // up to 50 results with full, JSON-escaped content
)

type recallMemory struct {
	provider.Memory
	Node   string `json:"node,omitempty"`
	PeerID string `json:"peer_id,omitempty"`
}

type recallResult struct {
	Results []recallMemory `json:"results"`
}

// mayForward reports whether a request with these markers may go to the peer:
// within the hop limit, and not already through this node.
func (p *RecallPeer) mayForward(hops int, visited []string) bool {
	return hops >= 0 && hops < maxRecallHops && !slices.Contains(visited, p.self)
}

// markers sets the hop and visited headers for the next hop.
func (p *RecallPeer) markers(req *http.Request, hops int, visited []string) {
	req.Header.Set(RecallHopHeader, strconv.Itoa(hops+1))
	req.Header.Set(VisitedHeader, strings.Join(append(slices.Clip(visited), p.self), ","))
}

// BaseURL checks a peer's base URL: https, or http on loopback, with no path,
// credentials, query, or fragment. It returns the URL without a trailing slash.
func BaseURL(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(endpoint, "?#") || (u.EscapedPath() != "" && u.EscapedPath() != "/") {
		return "", errors.New("endpoint must be a base URL without a path, credentials, query, or fragment")
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback())) {
		return "", errors.New("endpoint requires https, or http on loopback")
	}
	u.Path = ""
	return u.String(), nil
}

// RecallPeer is one optional next hop. It is safe for concurrent recalls.
type RecallPeer struct {
	endpoint, node, secret string
	self                   string // this process's node ID for loop detection
	minScore               float64
	client                 http.Client
	log                    *slog.Logger
}

// NewRecallPeer configures a peer without contacting it.
func NewRecallPeer(endpoint, secret string, timeout time.Duration, minScore float64, log *slog.Logger) (*RecallPeer, error) {
	base, err := BaseURL(endpoint)
	if err != nil {
		return nil, fmt.Errorf("next.%w", err)
	}
	u, _ := url.Parse(base)
	return &RecallPeer{
		endpoint: base, node: u.Host, self: rand.Text(), secret: secret, minScore: minScore, log: log,
		client: http.Client{
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (p *RecallPeer) fallback(ctx context.Context, op Recall, local []recallMemory) []recallMemory {
	if !p.mayForward(op.Hops, op.Visited) {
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
	// A replicated memory keeps its provider ID on both stores: keep the local
	// copy. Same ID with different content is a diverged copy, so both stay.
	peer = slices.DeleteFunc(peer, func(m recallMemory) bool {
		return slices.ContainsFunc(local, func(l recallMemory) bool { return l.ID == m.PeerID && l.Memory.Memory == m.Memory.Memory })
	})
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
	p.markers(req, op.Hops, op.Visited)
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
func (p *RecallPeer) forget(ctx context.Context, id string, hops int, visited []string) (json.RawMessage, error) {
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
	p.markers(req, hops, visited)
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
