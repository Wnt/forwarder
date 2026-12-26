package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Wnt/forwarder/internal/framing"
	"github.com/hashicorp/yamux"
)

// HostPolicy applies only to the exact canonical HTTP Host, including when its
// agent is disconnected. Unconfigured hosts retain the shared agent limit.
type HostPolicy struct {
	MaxConns     int `json:"max_conns"`
	QueueSeconds int `json:"queue_seconds"` // how long a request waits for one of MaxConns; 0 for not at all
	// How many of MaxConns downloads under CachePrefixes may take, as each fills some memory of this
	// box while its visitor reads it. 0: no own limit.
	MaxFileConns         int      `json:"max_file_conns"`
	HeaderTimeoutSeconds int      `json:"header_timeout_seconds"`
	AllowedOrigins       []string `json:"allowed_origins"`
	CachePrefixes        []string `json:"cache_prefixes"` // public files kept on this box (cache.go)
}

type hostState struct {
	policy HostPolicy
	sem    chan struct{}
	files  chan struct{} // nil without MaxFileConns
	peak   atomic.Int64
	reject atomic.Int64
	queued atomic.Int64
	errors atomic.Int64
}

// fileWindow is how much of a stream waits in this box's memory for an agent whose host serves
// files to a crowd: enough for 100 Mbit/s a stream at 20 ms, where 1000 streams of 2 MB would fill the box.
const fileWindow = 256 << 10

func (s *Server) servesFiles(tunnels []framing.TunnelDef) bool {
	for _, t := range tunnels {
		if h := s.hosts[canonHost(t.Hostname)]; h != nil && h.files != nil {
			return true
		}
	}
	return false
}

func newHostState(policy HostPolicy) *hostState {
	h := &hostState{policy: policy, sem: make(chan struct{}, policy.MaxConns)}
	if policy.MaxFileConns > 0 {
		h.files = make(chan struct{}, policy.MaxFileConns)
	}
	return h
}

// isFile tells whether a request is for one of the host's public files.
func (h *hostState) isFile(r *http.Request) bool {
	if r.Method != http.MethodGet || isWebSocketUpgrade(r) {
		return false
	}
	for _, prefix := range h.policy.CachePrefixes {
		if prefix != "" && strings.HasPrefix(r.URL.Path, prefix) {
			return true
		}
	}
	return false
}

// acquire takes a connection slot, and for a file one of those too. When all are
// taken it waits in line for QueueSeconds, or until ctx ends.
func (h *hostState) acquire(ctx context.Context, file bool) (func(), bool) {
	if file && h.files != nil {
		if !h.enter(ctx, h.files) {
			return func() {}, false
		}
		release, ok := h.acquire(ctx, false)
		if !ok {
			<-h.files
			return release, false
		}
		return func() { release(); <-h.files }, true
	}
	if !h.enter(ctx, h.sem) {
		return func() {}, false
	}
	n := int64(len(h.sem))
	for peak := h.peak.Load(); n > peak; peak = h.peak.Load() {
		if h.peak.CompareAndSwap(peak, n) {
			break
		}
	}
	return func() { <-h.sem }, true
}

func (h *hostState) enter(ctx context.Context, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	if h.policy.QueueSeconds <= 0 {
		h.reject.Add(1)
		return false
	}
	h.queued.Add(1)
	late := time.NewTimer(time.Duration(h.policy.QueueSeconds) * time.Second)
	defer late.Stop()
	select {
	case slots <- struct{}{}:
		return true
	case <-late.C:
	case <-ctx.Done():
	}
	h.reject.Add(1)
	return false
}

func (s *Server) publicError(w http.ResponseWriter, r *http.Request, message string, code int) {
	if h := s.hosts[canonHost(r.Host)]; h != nil {
		h.errors.Add(1)
		header := w.Header()
		header.Set("Retry-After", "5")
		header.Set("Cache-Control", "no-store")
		header.Add("Vary", "Origin")
		for _, origin := range h.policy.AllowedOrigins {
			if origin != "" && r.Header.Get("Origin") == origin {
				header.Set("Access-Control-Allow-Origin", origin)
				header.Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
				header.Set("Access-Control-Allow-Headers", "If-None-Match")
				header.Set("Access-Control-Expose-Headers", "ETag, Retry-After")
				header.Set("Timing-Allow-Origin", origin)
				break
			}
		}
		s.log("host %s forwarder error %d: %s", canonHost(r.Host), code, message)
	}
	http.Error(w, message, code)
}

func gatewayStatus(err error) int {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

// yamux's OpenStream has no context API and can wait behind unacknowledged
// SYNs. A timed-out caller leaves no stream behind when that open completes.
func openStream(ctx context.Context, sess *yamux.Session) (*yamux.Stream, error) {
	type result struct {
		st  *yamux.Stream
		err error
	}
	ready := make(chan result)
	go func() {
		st, err := sess.OpenStream()
		select {
		case ready <- result{st, err}:
		case <-ctx.Done():
			if st != nil {
				st.SetDeadline(time.Now())
				st.Close()
			}
		}
	}()
	select {
	case res := <-ready:
		return res.st, res.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
