package main

import (
	"bytes"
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
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

type config struct {
	checks                                        *checksPolicy
	mode, supervisorDiscovery, supervisorCA       string
	gateway, serverName, ca, cert, key, tokenFile string
	publicHost, domain, output                    string
	workspaces                                    []string
	maxRoutes                                     int
	interval, timeout, maxStale                   time.Duration
}

func options() (config, error) {
	var c config
	flag.StringVar(&c.mode, "routing-mode", "gateway", "application upstream: gateway or supervisor")
	flag.StringVar(&c.supervisorDiscovery, "supervisor-discovery", "watch", "watch or snapshot")
	flag.StringVar(&c.supervisorCA, "supervisor-ca", "/etc/supervisor/ca.crt", "Supervisor CA path inside Envoy")
	flag.StringVar(&c.gateway, "gateway", "", "Gateway gRPC host:port")
	flag.StringVar(&c.serverName, "server-name", "", "Gateway TLS server name")
	flag.StringVar(&c.ca, "ca", "/etc/gateway/ca.crt", "Gateway CA bundle")
	flag.StringVar(&c.cert, "cert", "", "discovery TLS client certificate")
	flag.StringVar(&c.key, "key", "", "discovery TLS client key")
	flag.StringVar(&c.tokenFile, "token-file", "", "rotating discovery bearer token file")
	flag.StringVar(&c.publicHost, "public-host", "", "application DNS name")
	flag.StringVar(&c.domain, "service-domain", "", "service hostname suffix")
	workspaces := flag.String("workspaces", "", "comma separated workspace names")
	flag.StringVar(&c.output, "output", "/routes/routes.json", "file RDS destination")
	flag.DurationVar(&c.interval, "interval", 10*time.Second, "poll period")
	flag.DurationVar(&c.timeout, "timeout", 8*time.Second, "deadline for one workspace including pagination")
	flag.DurationVar(&c.maxStale, "max-stale", 2*time.Minute, "expire unavailable workspace routes after this duration")
	flag.IntVar(&c.maxRoutes, "max-routes", 4096, "combined service limit across all workspaces")
	policy := flag.String("checks-policy", "", "enable dedicated checks ingress with this policy file")
	flag.Parse()
	if *policy != "" {
		data, err := os.ReadFile(*policy)
		if err != nil {
			return c, err
		}
		c.checks = new(checksPolicy)
		decoder := json.NewDecoder(bytes.NewReader(data))
		decoder.DisallowUnknownFields()
		if !json.Valid(data) || decoder.Decode(c.checks) != nil {
			return c, errors.New("invalid checks policy")
		}
	}
	c.workspaces = strings.Split(*workspaces, ",")
	return c, c.validate()
}

func (c config) validate() error {
	if c.checks != nil {
		if len(c.workspaces) != 1 {
			return errors.New("checks requires one workspace")
		}
		if err := c.checks.validate(); err != nil {
			return err
		}
	}
	switch c.mode {
	case "gateway":
	case "supervisor":
		if c.supervisorCA == "" || (c.supervisorDiscovery != "watch" && c.supervisorDiscovery != "snapshot") {
			return errors.New("supervisor requires a CA and watch or snapshot discovery")
		}
		if c.supervisorDiscovery == "watch" && len(c.workspaces) > 4 {
			return errors.New("OpenShell v0.1.11 permits four watches per principal; use snapshot discovery for more workspaces")
		}
	default:
		return errors.New("routing-mode must be gateway or supervisor")
	}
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

type expectedConfig struct {
	rds      string
	clusters map[string]bool
}
type readiness struct {
	version atomic.Pointer[expectedConfig]
}

func (ready *readiness) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	version := ready.version.Load()
	if version != nil && envoyLoaded(req.Context(), *version) {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.WriteHeader(http.StatusServiceUnavailable)
}

// The admin listener is bound to loopback. Expose only a boolean to kubelet.
func envoyLoaded(ctx context.Context, version expectedConfig) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var dump struct {
		Configs []struct {
			Version string `json:"version_info"`
		} `json:"configs"`
	}
	if !adminDump(ctx, "dynamic_route_configs&mask=version_info", &dump) || len(dump.Configs) != 1 || dump.Configs[0].Version != version.rds {
		return false
	}
	if version.clusters == nil {
		return true
	}
	var active struct {
		Configs []struct {
			Cluster struct {
				Name string `json:"name"`
			} `json:"cluster"`
		} `json:"configs"`
	}
	if !adminDump(ctx, "dynamic_active_clusters&mask=cluster.name", &active) || len(active.Configs) != len(version.clusters) {
		return false
	}
	for _, entry := range active.Configs {
		if !version.clusters[entry.Cluster.Name] {
			return false
		}
	}
	return true
}

func adminDump(ctx context.Context, resource string, dst any) bool {
	url := "http://127.0.0.1:9901/config_dump?resource=" + resource
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == 200 && json.NewDecoder(resp.Body).Decode(dst) == nil
}

func run(ctx context.Context, c config) error {
	updates := make(chan result)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	startDiscovery(ctx, c, updates)
	return reconcile(ctx, c, updates)
}

func startDiscovery(ctx context.Context, c config, updates chan<- result) {
	slots := make(chan struct{}, 4)
	for _, ws := range c.workspaces {
		if c.mode == "supervisor" && c.supervisorDiscovery == "watch" {
			go watch(ctx, c, ws, updates)
		} else {
			go poll(ctx, c, ws, updates, slots)
		}
	}
}

func reconcile(ctx context.Context, c config, updates <-chan result) error {
	var handler *checksHandler
	failures := make(chan error, 2)
	if c.checks != nil {
		tc, err := checksTLS(c.publicHost, c.checks.ClientURI, "/etc/apps/tls.crt", "/etc/apps/tls.key", "/etc/visitors/ca.crt")
		if err != nil {
			return err
		}
		handler = newChecksHandler(c, "/checks/envoy.sock")
		ingress := handler.server(tc)
		go func() { failures <- ingress.ListenAndServeTLS("", "") }()
		defer handler.proxy.CloseIdleConnections()
		defer ingress.Close()
	}
	return publishRoutes(ctx, c, updates, handler, failures)
}

func publishRoutes(ctx context.Context, c config, updates <-chan result, handler *checksHandler, failures chan error) error {
	var ready readiness
	server := &http.Server{Addr: ":8081", Handler: &ready, ReadHeaderTimeout: 3 * time.Second}
	go func() { failures <- server.ListenAndServe() }()
	defer server.Close()

	states := registry{}
	var lastVersion, lastCDS string
	build := snapshot
	if handler != nil {
		build = checksSnapshot
	}

	// Overwrite emptyDir state left by a previous container before serving traffic.
	for {
		services, next := states.current(time.Now())
		if handler != nil {
			ws := c.workspaces[0]
			for key := range services {
				if key.workspace != ws || key.service != c.checks.Service || c.checks.Targets[key.sandbox] == nil {
					delete(services, key)
				}
			}
			// Publish a fresh immutable map before writing files. Expiry is also
			// checked on every request, independently of Envoy's asynchronous reload.
			handler.current.Store(&checksView{services, states[ws].expires})
		}
		var expected expectedConfig
		if c.mode == "supervisor" {
			cds, version, clusters, err := clusterSnapshot(services, c.supervisorCA)
			if err != nil {
				return err
			}
			if version != lastCDS {
				if err := publish(filepath.Join(filepath.Dir(c.output), "clusters.json"), cds); err != nil {
					return err
				}
				lastCDS = version
			}
			expected.clusters = clusters
		}
		data, version, err := build(c.publicHost, services)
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
			expected.rds = version
			ready.version.Store(&expected)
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
