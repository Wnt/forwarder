package e2e

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wnt/forwarder/internal/agent"
	"github.com/Wnt/forwarder/internal/framing"
	"github.com/Wnt/forwarder/internal/server"
)

// A session that is still held by the server when its agent connects anew (after
// a stall, say) must not cost the agent its hostnames for good: it asks for the
// rejected ones again, and the ones it got go on working meanwhile.
func TestRejectedTunnelsAreAskedForAgain(t *testing.T) {
	const second = "second.test"
	for name, held := range map[string][]string{
		"all":  {pubHost, second},
		"some": {second},
	} {
		t.Run(name, func(t *testing.T) {
			backend := newBackend(t)
			s := server.New(server.Config{AgentToken: token, ControlHost: "tunnel.test"}, discard)
			ingress := httptest.NewServer(s.Handler())
			t.Cleanup(ingress.Close)
			mgmt := httptest.NewServer(s.ManagementHandler())
			t.Cleanup(mgmt.Close)

			run := func(ctx context.Context, logf func(string, ...any), hosts ...string) {
				var tunnels []framing.TunnelDef
				for _, h := range hosts {
					tunnels = append(tunnels, framing.TunnelDef{ID: h, Proto: framing.ProtoHTTP, Hostname: h, LocalPort: mustPort(t, backend.URL)})
				}
				agent.Run(ctx, agent.Config{
					ServerURL: agent.ControlURL("ws://" + mustHost(t, ingress.URL) + "/__forwarder/v1/control"),
					Token:     token, Tunnels: tunnels, Logf: logf,
				})
			}
			oldCtx, dropOld := context.WithCancel(context.Background())
			defer dropOld()
			go run(oldCtx, discard, held...)
			for _, h := range held {
				waitRegistered(t, mgmt.URL, h)
			}

			rejected, ended := make(chan struct{}, 100), make(chan struct{}, 100)
			newCtx, stop := context.WithCancel(context.Background())
			defer stop()
			go run(newCtx, func(f string, _ ...any) {
				if strings.Contains(f, "REJECTED") {
					rejected <- struct{}{}
				} else if strings.Contains(f, "session ended") {
					ended <- struct{}{}
				}
			}, pubHost, second)
			select {
			case <-rejected:
			case <-time.After(5 * time.Second):
				t.Fatal("the new session was not rejected")
			}
			if name == "some" {
				waitRegistered(t, mgmt.URL, pubHost)
				<-ended // the retry over its own connection, rejected in turn
			}
			dropOld()

			// Three in a row, so that the old session's last moment does not count.
			deadline := time.Now().Add(12 * time.Second)
			for good := 0; good < 3; time.Sleep(200 * time.Millisecond) {
				if askCode(t, mgmt.URL, pubHost) != 200 {
					good = 0
					if name == "some" {
						t.Fatal("the working tunnel was cut while the other was asked for")
					}
				} else if askCode(t, mgmt.URL, second) == 200 {
					good++
				} else {
					good = 0
				}
				if time.Now().After(deadline) {
					t.Fatal("a hostname stayed without a tunnel after the old session ended")
				}
			}
		})
	}
}
