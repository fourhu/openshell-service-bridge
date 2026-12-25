package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	gateway, serverName, ca, cert, key, tokenFile string
	publicHost, domain, output                    string
	workspaces                                    []string
	maxRoutes                                     int
	interval, timeout, maxStale                   time.Duration
}

func options() (config, error) {
	var c config
	flag.StringVar(&c.gateway, "gateway", "", "Gateway gRPC host:port")
	flag.StringVar(&c.serverName, "server-name", "", "Gateway TLS server name")
	flag.StringVar(&c.ca, "ca", "/etc/gateway/ca.crt", "Gateway CA bundle")
	flag.StringVar(&c.cert, "cert", "", "discovery TLS client certificate")
	flag.StringVar(&c.key, "key", "", "discovery TLS client key")
	flag.StringVar(&c.tokenFile, "token-file", "", "rotating discovery bearer token file")
	flag.StringVar(&c.publicHost, "public-host", "", "application DNS name")
	flag.StringVar(&c.domain, "service-domain", "", "Gateway service hostname suffix")
	workspaces := flag.String("workspaces", "", "comma separated workspace names")
	flag.StringVar(&c.output, "output", "/routes/routes.json", "file RDS destination")
	flag.DurationVar(&c.interval, "interval", 10*time.Second, "poll period")
	flag.DurationVar(&c.timeout, "timeout", 8*time.Second, "deadline for one workspace including pagination")
	flag.DurationVar(&c.maxStale, "max-stale", 2*time.Minute, "expire unavailable workspace routes after this duration")
	flag.IntVar(&c.maxRoutes, "max-routes", 4096, "combined service limit across all workspaces")
	flag.Parse()
	c.workspaces = strings.Split(*workspaces, ",")
	return c, c.validate()
}

func (c config) validate() error {
	host, port, err := net.SplitHostPort(c.gateway)
	if err != nil || host == "" || port == "" {
		return errors.New("gateway must be host:port")
	}
	if !validDomain(c.publicHost) || !validDomain(c.domain) || !validDomain(c.serverName) {
		return errors.New("public-host, service-domain and server-name must be DNS names")
	}
	if (c.cert == "") != (c.key == "") || (c.cert == "" && c.tokenFile == "") {
		return errors.New("provide a client certificate and key or a token file for discovery")
	}
	if c.interval <= 0 || c.timeout <= 0 || c.maxStale <= c.interval || c.maxStale-c.interval <= c.timeout {
		return errors.New("interval and timeout must be positive and sum to less than max-stale")
	}
	if len(c.workspaces) == 0 || len(c.workspaces) > 64 || c.maxRoutes <= 0 {
		return errors.New("expected 1 to 64 workspaces and a positive route limit")
	}
	seen := map[string]bool{}
	for _, ws := range c.workspaces {
		if len(ws) > 19 || !label.MatchString(ws) || seen[ws] {
			return fmt.Errorf("invalid or duplicate workspace %q", ws)
		}
		seen[ws] = true
	}
	return nil
}

type readiness struct{ version atomic.Pointer[string] }

func (ready *readiness) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	version := ready.version.Load()
	if version != nil && envoyLoaded(req.Context(), *version) {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

// The admin listener is bound to loopback. Expose only a boolean to kubelet.
func envoyLoaded(ctx context.Context, version string) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	const url = "http://127.0.0.1:9901/config_dump?resource=dynamic_route_configs&mask=version_info"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	var dump struct {
		Configs []struct {
			Version string `json:"version_info"`
		} `json:"configs"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&dump) != nil {
		return false
	}
	return len(dump.Configs) == 1 && dump.Configs[0].Version == version
}

func run(ctx context.Context, c config) error {
	updates := make(chan result)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for _, ws := range c.workspaces {
		go poll(ctx, c, ws, updates)
	}
	var ready readiness
	server := &http.Server{Addr: ":8081", Handler: &ready, ReadHeaderTimeout: 3 * time.Second}
	failures := make(chan error, 1)
	go func() { failures <- server.ListenAndServe() }()
	defer server.Close()

	states := registry{}
	var lastVersion string

	// Overwrite emptyDir state left by a previous container before serving traffic.
	for {
		services, next := states.current(time.Now())
		data, version, err := snapshot(c.publicHost, services)
		if err != nil {
			return err
		}
		if version != lastVersion {
			if err := publish(c.output, data); err != nil {
				return err
			}
			slog.Info("published routes", "version", version, "services", len(services))
			lastVersion = version
		}
		if states.ready(len(c.workspaces)) {
			ready.version.Store(&version)
		} else {
			ready.version.Store(nil)
		}
		var expiry <-chan time.Time
		if !next.IsZero() {
			expiry = time.After(time.Until(next))
		}
		select {
		case <-ctx.Done():
			return nil
		case err := <-failures:
			return err
		case <-expiry:
		case change := <-updates:
			states.update(change, time.Now(), c.maxStale, c.maxRoutes)
		}
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := options()
	if err == nil {
		err = run(ctx, c)
	}
	if err != nil {
		slog.Error("route-sync stopped", "error", err)
		os.Exit(1)
	}
}
