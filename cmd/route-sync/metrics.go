package main

import (
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"sync"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
)

const (
	http2Only    = "http2_only"
	noDomain     = "domain_disabled"
	noGatewayURL = "missing_gateway_url"
)

func skipReason(item *pb.ServiceEndpointResponse) string {
	ep := item.GetEndpoint()
	switch {
	case ep.GetBackendHttpVersion() == pb.ServiceBackendHttpVersion_SERVICE_BACKEND_HTTP_VERSION_HTTP2:
		return http2Only
	case !ep.GetDomain():
		return noDomain
	case item.GetGatewayUrl() == "":
		return noGatewayURL
	default:
		return ""
	}
}

// Keep the last complete list per workspace. A partial poll cannot clear
// diagnostics. Do not use workspace or service names as metric labels.
type skipMetrics struct {
	mu     sync.Mutex
	latest map[string]map[endpoint]string
}

func (m *skipMetrics) record(workspace string, skipped map[endpoint]string) {
	m.mu.Lock()
	previous := m.latest[workspace]
	if maps.Equal(previous, skipped) {
		m.mu.Unlock()
		return
	}
	if m.latest == nil {
		m.latest = make(map[string]map[endpoint]string)
	}
	m.latest[workspace] = skipped
	m.mu.Unlock()

	// Log a single example per changed reason to bound log volume on large lists.
	counts := map[string]int{}
	examples := map[string]endpoint{}
	for key, reason := range skipped {
		counts[reason]++
		if previous[key] != reason {
			examples[reason] = key
		}
	}
	for reason, key := range examples {
		message := "Gateway cannot route one or more services"
		if reason == http2Only {
			message = "HTTP/2 backends require Supervisor routing and an HTTP/2 client"
		}
		slog.Warn(message, "workspace", workspace, "reason", reason, "count", counts[reason], "example_sandbox", key.sandbox, "example_service", key.service)
	}
	if len(skipped) < len(previous) {
		slog.Info("fewer services skipped by Gateway routing", "workspace", workspace, "remaining", len(skipped))
	}
}

func (m *skipMetrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	counts := map[string]int{}
	m.mu.Lock()
	for _, view := range m.latest {
		for _, reason := range view {
			counts[reason]++
		}
	}
	m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	const metric = "openshell_service_bridge_skipped_services"
	fmt.Fprintf(w, "# HELP %s Services skipped in the latest complete Gateway lists.\n# TYPE %s gauge\n", metric, metric)
	for _, reason := range []string{http2Only, noDomain, noGatewayURL} {
		fmt.Fprintf(w, "%s{reason=%q} %d\n", metric, reason, counts[reason])
	}
}
