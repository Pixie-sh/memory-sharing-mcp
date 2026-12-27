// Package transport exposes the gateway over authenticated Streamable HTTP MCP and a
// small JSON REST API, plus unauthenticated health probes. Both surfaces map
// gateway errors the same way; MCP failures are tool errors on HTTP 200.
package transport

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/pixie-sh/memory-sharing-mcp/internal/gateway"
	"github.com/pixie-sh/memory-sharing-mcp/internal/keys"
	"github.com/pixie-sh/memory-sharing-mcp/internal/provider"
)

const (
	maxBody     = 256 << 10 // REST and MCP: fits maximal content even with every byte JSON-escaped, plus framing
	maxSyncBody = 32 << 20  // one sync batch of up to gateway.MaxSyncBatch changes
	// retryAfter is the Retry-After, in seconds, sent while a sync batch holds the store.
	// shortcut: fixed; make it configurable if batches routinely take longer.
	retryAfter    = "5"
	indeterminate = "the operation may or may not have been applied; do not retry blindly"
	// CallerHeader carries an optional, self-reported caller nickname for the logs.
	// It is not authenticated: the key decides what a caller may do.
	CallerHeader = "X-Caller"
)

// Handler returns the routes: /mcp (Streamable HTTP), /v1/* (REST), /healthz, and /readyz.
func Handler(g *gateway.Gateway, ks *keys.Set, log *slog.Logger) http.Handler {
	xo := http.NewCrossOriginProtection()
	srv := newServer(g, log)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{
		// Stateless: every request is authenticated on its own and the tools need no
		// server-to-client messages, so sessions would only add expiry and hijack risks.
		Stateless:           true,
		MaxRequestBodyBytes: maxBody,
	})
	bearer := auth.RequireBearerToken(verifyKey(ks), &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})

	mux := http.NewServeMux()
	mux.Handle("/mcp", xo.Handler(bearer(mcpHandler)))
	mux.Handle("POST /v1/recall", xo.Handler(rest(g, ks, log, "recall", recallInput.op)))
	mux.Handle("POST /v1/remember", xo.Handler(rest(g, ks, log, "remember", rememberInput.op)))
	mux.Handle("POST /v1/stats", xo.Handler(rest(g, ks, log, "stats", statsInput.op)))
	mux.Handle("POST /v1/forget", xo.Handler(rest(g, ks, log, "forget", forgetInput.op)))
	mux.Handle("POST /v1/sleep", xo.Handler(rest(g, ks, log, "sleep", sleepInput.op)))
	// Replication, for sync keys only; the bodies carry whole batches of changes.
	mux.Handle("POST /v1/sync/info", xo.Handler(restLimit(g, ks, log, "sync_info", func(struct{}) gateway.Op { return gateway.SyncInfo{} }, maxBody)))
	mux.Handle("POST /v1/sync/changes", xo.Handler(restLimit(g, ks, log, "sync_changes", syncChangesInput.op, maxBody)))
	mux.Handle("POST /v1/sync/apply", xo.Handler(restLimit(g, ks, log, "sync_apply", syncApplyInput.op, maxSyncBody)))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, "ok")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !g.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, "not ready")
			return
		}
		io.WriteString(w, "ready")
	})
	return loopbackHost(mux)
}

// loopbackHost rejects requests that arrived on a loopback address with a
// non-loopback Host header (DNS rebinding), for every route. The SDK applies
// the same rule to /mcp only.
func loopbackHost(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr); ok && isLoopback(local.String()) && !isLoopback(r.Host) {
			writeError(w, http.StatusForbidden, "forbidden", "invalid Host header")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func isLoopback(hostport string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// verifyKey is the MCP token verifier. The key rides in TokenInfo so tools can read
// it on each request.
func verifyKey(ks *keys.Set) auth.TokenVerifier {
	return func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		k, ok := ks.Authenticate(token)
		if !ok {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: k.ID, Extra: map[string]any{"key": k}}, nil
	}
}

// bearerKey authenticates the request's Authorization header the same way verifyKey does.
func bearerKey(ks *keys.Set, r *http.Request) (keys.Key, bool) {
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") {
		return keys.Key{}, false
	}
	return ks.Authenticate(fields[1])
}

// rest authenticates the request, decodes the body into In, and runs the operation.
// Each request logs one line.
func rest[In any](g *gateway.Gateway, ks *keys.Set, log *slog.Logger, name string, mk func(In) gateway.Op) http.Handler {
	return restLimit(g, ks, log, name, mk, maxBody)
}

// restLimit is rest with a body limit of limit bytes.
func restLimit[In any](g *gateway.Gateway, ks *keys.Set, log *slog.Logger, name string, mk func(In) gateway.Op, limit int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		caller := callerOf(r.Header)
		key, ok := bearerKey(ks, r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid API key")
			logCall(log, "rest", name, "", caller, "unauthorized", start)
			return
		}
		var in In
		if err := decode(w, r, &in, limit); err != nil {
			status, class, msg := http.StatusBadRequest, "validation", "body must be one JSON object with only the documented fields"
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				status, class, msg = http.StatusRequestEntityTooLarge, "too_large", "body exceeds the size limit"
			}
			writeError(w, status, class, msg)
			logCall(log, "rest", name, key.ID, caller, class, start)
			return
		}
		op := mk(in)
		hops := 0
		if vals := r.Header.Values(gateway.RecallHopHeader); len(vals) != 0 {
			n, err := strconv.Atoi(vals[0])
			if len(vals) != 1 || err != nil || n < 0 {
				n = -1 // malformed hop markers never restart the chain
			}
			hops = n
		}
		var visited []string
		if vals := r.Header.Values(gateway.VisitedHeader); len(vals) != 0 {
			visited = strings.Split(vals[0], ",")
			if len(vals) != 1 || len(vals[0]) > 1024 || len(visited) > gateway.MaxVisited || slices.Contains(visited, "") {
				hops, visited = -1, nil // as for a malformed hop marker
			}
		}
		switch o := op.(type) {
		case gateway.Recall:
			o.Hops, o.Visited = hops, visited
			op = o
		case gateway.Forget:
			o.Hops, o.Visited = hops, visited
			op = o
		}
		raw, err := g.Do(r.Context(), key, op)
		if err != nil {
			class, status, msg := outcome(err)
			if class == "sync_in_progress" {
				w.Header().Set("Retry-After", retryAfter)
			}
			writeError(w, status, class, msg)
			logCall(log, "rest", name, key.ID, caller, class, start)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(raw)
		logCall(log, "rest", name, key.ID, caller, "ok", start)
	})
}

// decode reads exactly one JSON object of at most maxBody bytes with no unknown
// fields. An empty body decodes as the zero value.
func decode(w http.ResponseWriter, r *http.Request, v any, limit int64) error {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err == nil {
		return errors.New("body must contain a single JSON object")
	} else if !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// outcome maps a gateway error to a stable class, an HTTP status, and a message
// that never includes memory content.
func outcome(err error) (class string, status int, msg string) {
	switch {
	case errors.Is(err, gateway.ErrValidation):
		return "validation", http.StatusBadRequest, err.Error()
	case errors.Is(err, gateway.ErrNotFound):
		return "not_found", http.StatusNotFound, err.Error()
	case errors.Is(err, gateway.ErrForbidden):
		return "forbidden", http.StatusForbidden, err.Error()
	case errors.Is(err, gateway.ErrSyncInProgress):
		return "sync_in_progress", http.StatusTooManyRequests, "a sync batch is being applied; retry in a few seconds"
	case errors.Is(err, gateway.ErrBusy):
		return "busy", http.StatusTooManyRequests, err.Error()
	case errors.Is(err, gateway.ErrUnavailable), errors.Is(err, gateway.ErrShuttingDown):
		return "unavailable", http.StatusServiceUnavailable, err.Error()
	case errors.Is(err, provider.ErrIndeterminate),
		// The caller stopped waiting; a dispatched call still runs to completion.
		errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "indeterminate", http.StatusBadGateway, indeterminate
	}
	var opErr *provider.OpError
	if errors.As(err, &opErr) {
		// Only the exception type: provider messages may quote memory content.
		typ, _, _ := strings.Cut(opErr.Msg, ":")
		if !isIdent(typ) {
			typ = "unknown"
		}
		return "provider", http.StatusUnprocessableEntity, "provider error: " + typ
	}
	return "internal", http.StatusInternalServerError, "internal error"
}

func writeError(w http.ResponseWriter, status int, class, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{class, msg})
}

// logCall writes the one log line per request or tool call. It never includes the
// secret, the Authorization header, or memory content.
func logCall(log *slog.Logger, transport, op, keyID, caller, outcome string, start time.Time) {
	log.Info("call", "transport", transport, "op", op, "key", keyID, "caller", caller, "outcome", outcome, "duration", time.Since(start))
}

// callerOf returns the X-Caller nickname, or "" when it is missing or not a ValidCaller.
func callerOf(h http.Header) string {
	if c := h.Get(CallerHeader); ValidCaller(c) {
		return c
	}
	return ""
}

// ValidCaller reports whether s is a usable caller nickname: 1-64 bytes of
// letters, digits, '.', '_' and '-', so it cannot forge or break a log line.
func ValidCaller(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

// isIdent reports whether s looks like an exception type name, so nothing else
// from a provider message can reach a client.
func isIdent(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}
