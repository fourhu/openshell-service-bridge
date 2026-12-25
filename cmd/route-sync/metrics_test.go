package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
)

func TestSkipMetricsUseCompleteLists(t *testing.T) {
	h2 := service("private-h2", "h2")
	h2.Endpoint.BackendHttpVersion = pb.ServiceBackendHttpVersion_SERVICE_BACKEND_HTTP_VERSION_HTTP2
	h2.GatewayUrl = ""
	disabled := service("private-off", "off")
	disabled.Endpoint.Domain = false
	missing := service("private-missing", "missing")
	missing.GatewayUrl = ""
	metrics := &skipMetrics{}
	list := func(page *pb.ListServicesResponse) error {
		got, err := collect(t.Context(), pages{second: page}, "dev", "apps.internal", "", 10, metrics)
		if err == nil && len(got) != 1 {
			t.Fatalf("skipped service was published: %v", got)
		}
		return err
	}
	check := func(count string) {
		t.Helper()
		w := httptest.NewRecorder()
		metrics.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		for _, reason := range []string{"http2_only", "missing_gateway_url", "domain_disabled"} {
			if !strings.Contains(w.Body.String(), "openshell_service_bridge_skipped_services{reason=\""+reason+"\"} "+count+"\n") || strings.Contains(w.Body.String(), "private-") {
				t.Fatal(w.Body.String())
			}
		}
	}
	for range 2 {
		if err := list(&pb.ListServicesResponse{Services: []*pb.ServiceEndpointResponse{h2, disabled, missing}}); err != nil {
			t.Fatal(err)
		}
		check("1")
	}
	if err := list(nil); err == nil {
		t.Fatal("expected failed page")
	}
	check("1")
	if err := list(&pb.ListServicesResponse{}); err != nil {
		t.Fatal(err)
	}
	check("0")
}

func TestJitterBound(t *testing.T) {
	for _, interval := range []time.Duration{time.Nanosecond, time.Second, 30 * time.Second} {
		for range 100 {
			got := jitter(interval)
			if got > interval || got < interval-interval/10 {
				t.Fatalf("delay %s outside budget %s", got, interval)
			}
		}
	}
}
