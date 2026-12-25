package main

import (
	"bytes"
	"net/netip"
	"testing"
	"time"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func installation(name string, deadline time.Time) *pb.DiscoveredServiceRoute {
	return &pb.DiscoveredServiceRoute{
		Workspace: "dev", Sandbox: "demo", Name: name, Hostname: "dev--demo--" + name + ".apps.internal",
		Endpoint:            &pb.ServiceRouteEndpoint{Host: "10.0.0.7", Port: 9443},
		InstallationVersion: "v1", DeclarationRevision: 1, ExpiresAt: timestamppb.New(deadline),
	}
}

func TestInvalidInstallationWithdrawsWorkspace(t *testing.T) {
	now := time.Now()
	c := config{domain: "apps.internal", maxRoutes: 2}
	for name, change := range map[string]func(*pb.DiscoveredServiceRoute){
		"workspace":    func(r *pb.DiscoveredServiceRoute) { r.Workspace = "ops" },
		"domain":       func(r *pb.DiscoveredServiceRoute) { r.Hostname = "bad.other.internal" },
		"nested":       func(r *pb.DiscoveredServiceRoute) { r.Hostname = "nested.a.apps.internal" },
		"endpoint":     func(r *pb.DiscoveredServiceRoute) { r.Endpoint = nil },
		"hostname":     func(r *pb.DiscoveredServiceRoute) { r.Endpoint.Host = "node.local" },
		"loopback":     func(r *pb.DiscoveredServiceRoute) { r.Endpoint.Host = "::ffff:127.0.0.1" },
		"link-local":   func(r *pb.DiscoveredServiceRoute) { r.Endpoint.Host = "169.254.0.1" },
		"port":         func(r *pb.DiscoveredServiceRoute) { r.Endpoint.Port = 65536 },
		"expiry":       func(r *pb.DiscoveredServiceRoute) { r.ExpiresAt = nil },
		"installation": func(r *pb.DiscoveredServiceRoute) { r.InstallationVersion = "" },
		"duplicate":    func(r *pb.DiscoveredServiceRoute) { r.Name = "web" },
	} {
		t.Run(name, func(t *testing.T) {
			good, bad := installation("web", now.Add(time.Minute)), installation("api", now.Add(time.Minute))
			change(bad)
			view := &pb.ServiceRouteSnapshot{Revision: "one", Routes: []*pb.DiscoveredServiceRoute{good}}
			initial, err := installed(view, "dev", c, now)
			if err != nil {
				t.Fatal(err)
			}
			r := registry{}
			r.update(result{"dev", initial, nil}, now, time.Minute, 2)
			view.Routes = append(view.Routes, bad)
			services, err := installed(view, "dev", c, now)
			if status.Code(err) != codes.DataLoss || services != nil {
				t.Fatalf("partial view %v, %v", services, err)
			}
			r.update(result{"dev", services, err}, now, time.Minute, 2)
			if got, _ := r.current(now); len(got) != 0 {
				t.Fatal("stale routes after invalid snapshot")
			}
		})
	}
}

func TestLeaseRenewalAndExpiryDuringOutage(t *testing.T) {
	now := time.Now()
	web := installation("web", now.Add(2*time.Second))
	api := installation("api", now.Add(4*time.Second))
	api.Endpoint.Host = "fd00::7"
	view := &pb.ServiceRouteSnapshot{Revision: "one", Routes: []*pb.DiscoveredServiceRoute{web, api}}
	r := registry{}
	update := func(at time.Time) routes {
		t.Helper()
		services, err := installed(view, "dev", config{domain: "apps.internal", maxRoutes: 2}, at)
		if err != nil {
			t.Fatal(err)
		}
		r.update(result{"dev", services, nil}, at, time.Minute, 2)
		return services
	}
	files := func(routes routes) ([]byte, []byte) {
		t.Helper()
		cds, _, _, err := clusterSnapshot(routes, "/etc/supervisor/ca.crt")
		if err != nil {
			t.Fatal(err)
		}
		rds, _, err := snapshot("apps.example.com", routes, false)
		if err != nil {
			t.Fatal(err)
		}
		return cds, rds
	}
	firstCDS, firstRDS := files(update(now))
	web.ExpiresAt = timestamppb.New(now.Add(6 * time.Second))
	view.Revision = "two"
	cds, rds := files(update(now.Add(time.Second)))
	if !bytes.Equal(firstCDS, cds) || !bytes.Equal(firstRDS, rds) {
		t.Fatal("lease-only renewal changed Envoy configuration")
	}
	r.update(result{"dev", nil, status.Error(codes.Unavailable, "offline")}, now.Add(2*time.Second), time.Minute, 2)
	if got, next := r.current(now.Add(3 * time.Second)); len(got) != 2 || !next.Equal(now.Add(4*time.Second)) {
		t.Fatal(got, next)
	}
	got, next := r.current(now.Add(4 * time.Second))
	if len(got) != 1 || got[endpoint{"dev", "demo", "web"}].address != netip.MustParseAddrPort("10.0.0.7:9443") || !next.Equal(now.Add(6*time.Second)) {
		t.Fatal(got, next)
	}
	if got, _ := r.current(next); len(got) != 0 {
		t.Fatal("expired view retained")
	}
	if got := update(next); len(got) != 0 {
		t.Fatal("old response restored expired leases")
	}
}

func TestClusterIdentity(t *testing.T) {
	a := route{address: netip.MustParseAddrPort("10.0.0.7:9443"), host: "demo.apps.internal", installation: "first"}
	for _, modify := range []func(*route){
		func(r *route) { r.installation = "second" },
		func(r *route) { r.host = "other.apps.internal" },
		func(r *route) { r.address = netip.MustParseAddrPort("10.0.0.8:9443") },
	} {
		b := a
		modify(&b)
		if a.cluster() == b.cluster() {
			t.Fatal("reused cluster across installations")
		}
	}
}
