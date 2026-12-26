package e2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wnt/forwarder/internal/agent"
	"github.com/Wnt/forwarder/internal/framing"
	"github.com/Wnt/forwarder/internal/server"
)

// A file of many pieces, larger than a stream window, crosses the tunnel once for a crowd.
func TestCacheKeepsLargeFiles(t *testing.T) {
	body := bytes.Repeat([]byte("museum"), 500_000)
	var asked atomic.Int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=600, immutable")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(backend.Close)
	s := server.New(server.Config{
		AgentToken: token, CacheDir: t.TempDir(), CacheBytes: 10 << 20,
		HostPolicies: map[string]server.HostPolicy{pubHost: {MaxConns: 8, MaxFileConns: 2, QueueSeconds: 10, CachePrefixes: []string{"/hall/"}}},
	}, discard)
	ingress := httptest.NewServer(s.Handler())
	t.Cleanup(ingress.Close)
	mgmt := httptest.NewServer(s.ManagementHandler())
	t.Cleanup(mgmt.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go agent.Run(ctx, agent.Config{
		ServerURL: "ws://" + mustHost(t, ingress.URL) + "/__forwarder/v1/control", Token: token,
		Tunnels: []framing.TunnelDef{{ID: "web", Proto: framing.ProtoHTTP, Hostname: pubHost, LocalPort: mustPort(t, backend.URL)}},
	})
	waitRegistered(t, mgmt.URL, pubHost)
	client := clientVia(mustHost(t, ingress.URL))
	t.Cleanup(client.CloseIdleConnections)

	get := func(path string) {
		resp, err := client.Get("http://" + pubHost + path)
		if err != nil {
			t.Error(err)
			return
		}
		defer resp.Body.Close()
		got, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != 200 || !bytes.Equal(got, body) {
			t.Errorf("%s: %d, %d bytes, %v", path, resp.StatusCode, len(got), err)
		}
	}
	crowd := func(path string) {
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() { defer wg.Done(); get(path) }()
		}
		wg.Wait()
	}
	crowd("/hall/aula.bin")
	crowd("/hall/aula.bin")
	if n := asked.Load(); n != 1 {
		t.Fatalf("the app was asked %d times for a kept file", n)
	}
	crowd("/other") // not kept: through the queue of slots
	if n := asked.Load(); n != 21 {
		t.Fatalf("the app was asked %d times", n)
	}
}
