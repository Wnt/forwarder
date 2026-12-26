// Command forwarder-server is the box-side half of the self-hosted reverse
// tunnel. It runs on the always-on lab box (vm-control), loopback-only, behind
// the lab's existing Caddy on :443:
//
//   - Caddy reverse-proxies the agent's control WebSocket and all public guest
//     traffic to this server's HTTP port (FORWARDER_HTTP_PORT, default 7080).
//   - Caddy's on-demand TLS asks the management port (FORWARDER_MGMT_PORT,
//     default 7001) /ask before minting a cert, so only live tunnel hostnames
//     (+ the control host) ever get one.
//
// Because Caddy already owns :443 and a valid Let's Encrypt cert, this server
// terminates no TLS of its own and opens no public port — nothing new in the box
// firewall. It is application-agnostic: any guest project runs the agent and
// registers its own *.lab.madekivi.fi subdomain.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Wnt/forwarder/internal/server"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("forwarder-server: ")

	bindHost := env("FORWARDER_BIND_HOST", "127.0.0.1")
	httpPort := envInt("FORWARDER_HTTP_PORT", 7080)
	mgmtPort := envInt("FORWARDER_MGMT_PORT", 7001)
	controlHost := env("FORWARDER_CONTROL_HOST", "")

	if os.Getenv("FORWARDER_AGENT_TOKEN") == "" {
		log.Fatal("FORWARDER_AGENT_TOKEN is required")
	}
	if controlHost == "" {
		log.Print("WARN: FORWARDER_CONTROL_HOST is empty — Caddy cannot obtain a " +
			"cert for the agent's control hostname; set it to the FQDN the agent " +
			"dials (e.g. tunnel.lab.madekivi.fi)")
	}

	// Raw TCP passthrough (Phase 2) — OFF unless FORWARDER_TCP_PORT_RANGE is set
	// (e.g. "10000-19999"). It binds real public ports, so the operator must also
	// open the range in the host firewall (redeploy.sh does this from the same var).
	tcpMin, tcpMax, err := parsePortRange(os.Getenv("FORWARDER_TCP_PORT_RANGE"))
	if err != nil {
		log.Fatalf("FORWARDER_TCP_PORT_RANGE: %v", err)
	}
	if tcpMax > 0 {
		log.Printf("tcp tunnels ENABLED on %s ports %d-%d", env("FORWARDER_TCP_BIND", "0.0.0.0"), tcpMin, tcpMax)
	}
	var policies map[string]server.HostPolicy
	if path := os.Getenv("FORWARDER_HOST_POLICIES_FILE"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			log.Fatal("read host policies: ", err)
		}
		if err := json.Unmarshal(data, &policies); err != nil {
			log.Fatal("parse host policies: ", err)
		}
	}

	s := server.New(server.Config{
		ControlPath:       env("FORWARDER_CONTROL_PATH", "/__forwarder/v1/control"),
		ControlHost:       controlHost,
		AgentToken:        os.Getenv("FORWARDER_AGENT_TOKEN"),
		MaxConnsPerTunnel: envInt("FORWARDER_MAX_CONNS_PER_TUNNEL", 256),
		HostPolicies:      policies,
		CacheDir:          os.Getenv("CACHE_DIRECTORY"), // systemd: CacheDirectory=
		CacheBytes:        int64(envInt("FORWARDER_CACHE_MB", 0)) << 20,
		CacheMbit:         envInt("FORWARDER_CACHE_MBIT", 0),
		TCPMinPort:        tcpMin,
		TCPMaxPort:        tcpMax,
		TCPBind:           env("FORWARDER_TCP_BIND", "0.0.0.0"),
		PublicHost:        os.Getenv("FORWARDER_PUBLIC_HOST"),
	}, log.Printf)

	// Management API — loopback only. Caddy's ask hits /ask; ops read /status.
	mgmtAddr := bindHost + ":" + strconv.Itoa(mgmtPort)
	go func() {
		log.Printf("management API on http://%s (ask/status/healthz)", mgmtAddr)
		srv := &http.Server{Addr: mgmtAddr, Handler: s.ManagementHandler(), ReadHeaderTimeout: 10 * time.Second}
		log.Fatalf("management listener: %v", srv.ListenAndServe())
	}()

	// Public + control listener. No WriteTimeout: the control WS and proxied
	// guest WebSockets are long-lived. ReadHeaderTimeout still guards slowloris.
	httpAddr := bindHost + ":" + strconv.Itoa(httpPort)
	srv := &http.Server{
		Addr:              httpAddr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 30 * time.Second,
		// Caddy is on this box, so a small send buffer costs no speed. Left to itself the
		// kernel keeps megabytes for each visitor who reads slowly, and a crowd fills the box.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			if tcp, ok := c.(*net.TCPConn); ok {
				_ = tcp.SetWriteBuffer(128 << 10)
			}
			return ctx
		},
	}
	log.Printf("ingress on http://%s", httpAddr)
	log.Fatalf("ingress listener: %v", srv.ListenAndServe())
}

func env(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// parsePortRange parses "" (disabled -> 0,0), "PORT", or "MIN-MAX".
func parsePortRange(s string) (min, max int, err error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, 0, nil
	}
	lo, hi, found := strings.Cut(s, "-")
	min, err = strconv.Atoi(strings.TrimSpace(lo))
	if err != nil {
		return 0, 0, fmt.Errorf("bad range %q", s)
	}
	if !found {
		max = min
	} else if max, err = strconv.Atoi(strings.TrimSpace(hi)); err != nil {
		return 0, 0, fmt.Errorf("bad range %q", s)
	}
	if min <= 0 || max < min {
		return 0, 0, fmt.Errorf("invalid range %q", s)
	}
	return min, max, nil
}

func envInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
