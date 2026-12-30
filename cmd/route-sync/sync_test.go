package main

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	model "github.com/ai-openshell/sdk-go/proto/datamodelv1"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func service(name, host string) *pb.ServiceEndpointResponse {
	return &pb.ServiceEndpointResponse{
		Endpoint:   &pb.ServiceEndpoint{Metadata: &model.ObjectMeta{Workspace: "dev"}, Sandbox: "demo", Name: name, Domain: true, TargetPort: 8080},
		GatewayUrl: "https://" + host + ".apps.internal:8080/",
		Url:        "https://preferred.listeners.internal/",
	}
}

type pages struct {
	pb.OpenShellClient
	second *pb.ListServicesResponse
}

func (p pages) ListServices(_ context.Context, req *pb.ListServicesRequest, _ ...grpc.CallOption) (*pb.ListServicesResponse, error) {
	if req.WorkspaceScope.GetWorkspace() != "dev" {
		return nil, errors.New("wrong scope")
	}
	switch req.PageToken {
	case "":
		return &pb.ListServicesResponse{Services: []*pb.ServiceEndpointResponse{service("", "default")}, NextPageToken: "2"}, nil
	case "2":
		if p.second != nil {
			return p.second, nil
		}
	}
	return nil, errors.New("page failed")
}

func TestCollect(t *testing.T) {
	direct := service("h2", "invalid")
	direct.GatewayUrl = ""
	named := service("web", "xyz234")
	page := &pb.ListServicesResponse{Services: []*pb.ServiceEndpointResponse{named, direct}}
	got, err := collect(t.Context(), pages{second: page}, "dev", config{domain: "apps.internal", maxRoutes: 4096})
	want := routes{{"dev", "demo", ""}: {host: "default.apps.internal"}, {"dev", "demo", "web"}: {host: "xyz234.apps.internal"}}
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("got %v: %v", got, err)
	}
}

func TestRejectPartialResults(t *testing.T) {
	other := service("web", "web")
	other.Endpoint.Metadata.Workspace = "prod"
	invalid := service("web", "web")
	invalid.GatewayUrl = "https://other.internal/"
	for name, page := range map[string]*pb.ListServicesResponse{
		"failure":         nil,
		"loop":            {NextPageToken: "2"},
		"duplicate":       {Services: []*pb.ServiceEndpointResponse{service("", "new")}},
		"other workspace": {Services: []*pb.ServiceEndpointResponse{other}},
		"wrong domain":    {Services: []*pb.ServiceEndpointResponse{invalid}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := collect(t.Context(), pages{second: page}, "dev", config{domain: "apps.internal", maxRoutes: 4096})
			if err == nil || got != nil {
				t.Fatalf("accepted incomplete result: %v", got)
			}
		})
	}
}

func TestIndependentExpiry(t *testing.T) {
	now := time.Now()
	r := registry{}
	dev := routes{{"dev", "demo", ""}: {host: "dev.apps.internal"}}
	prod := routes{{"prod", "demo", ""}: {host: "prod.apps.internal"}}
	r.update(result{"dev", dev, nil}, now, time.Minute, 4096)
	r.update(result{"prod", prod, nil}, now.Add(30*time.Second), time.Minute, 4096)
	r.update(result{"dev", nil, context.DeadlineExceeded}, now.Add(40*time.Second), time.Minute, 4096)
	if got, _ := r.current(now.Add(59 * time.Second)); len(got) != 2 {
		t.Fatal(got)
	}
	if got, _ := r.current(now.Add(time.Minute)); !maps.Equal(got, prod) {
		t.Fatal(got)
	}
	r.update(result{"prod", nil, status.Error(codes.PermissionDenied, "denied")}, now.Add(time.Minute), time.Minute, 4096)
	if got, _ := r.current(now.Add(time.Minute)); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestGatewayLabelsInSnapshot(t *testing.T) {
	services := routes{
		{"dev", "demo", ""}:     {host: "dev--demo.apps.internal"},
		{"dev", "demo", "web"}:  {host: "dev--demo--web.apps.internal"},
		{"prod", "demo", "api"}: {host: "b7n4q2km5w3ty6xz.apps.internal"},
	}
	data, _, err := snapshot("apps.example.com", services)
	if err != nil {
		t.Fatal(err)
	}
	var response struct {
		Resources []struct {
			Hosts []struct {
				Routes []object `json:"routes"`
			} `json:"virtual_hosts"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		t.Fatal(err)
	}
	rules := response.Resources[0].Hosts[0].Routes
	if len(rules) != len(services)+1 {
		t.Fatalf("expected one prefix per service and one fallback, got %v", rules)
	}
	want := []string{"b7n4q2km5w3ty6xz", "dev--demo--web", "dev--demo"}
	for i, label := range want {
		match := rules[i]["match"].(object)
		action := rules[i]["route"].(object)
		if match["prefix"] != "/"+label+"/" || action["host_rewrite_literal"] != label+".apps.internal" {
			t.Fatalf("unexpected route for %q: %v", label, rules[i])
		}
	}
}

func TestNoRewrite(t *testing.T) {
	dst := filepath.Join(t.TempDir(), "routes.json")
	data, _, err := snapshot("apps.example.com", routes{})
	if err != nil {
		t.Fatal(err)
	}
	if err := publish(dst, data); err != nil {
		t.Fatal(err)
	}
	old, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if err := publish(dst, data); err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat(dst)
	if err != nil || !os.SameFile(old, current) {
		t.Fatal("unchanged file replaced")
	}
}

func TestScopedReadiness(t *testing.T) {
	now := time.Now()
	r := registry{}
	dev := routes{{"dev", "demo", ""}: {host: "dev.apps.internal"}}
	r.update(result{"dev", dev, nil}, now, time.Minute, 2)
	if r.ready(2) {
		t.Fatal("second workspace not yet initialized")
	}
	r.update(result{"prod", nil, status.Error(codes.Unavailable, "retry")}, now, time.Minute, 2)
	if r.ready(2) {
		t.Fatal("transient failure should not count as initial snapshot")
	}
	for _, code := range []codes.Code{codes.NotFound, codes.PermissionDenied, codes.InvalidArgument, codes.Unauthenticated, codes.FailedPrecondition, codes.DataLoss} {
		r.update(result{"prod", nil, status.Error(code, "withdraw")}, now, time.Minute, 2)
		if !r.ready(2) {
			t.Fatalf("healthy workspace unavailable after %s", code)
		}
	}
	r.update(result{"prod", routes{{"prod", "demo", ""}: {host: "dev.apps.internal"}}, nil}, now, time.Minute, 2)
	if got, _ := r.current(now); !maps.Equal(got, dev) {
		t.Fatal(got)
	}
	prod := routes{{"prod", "demo", ""}: {host: "prod.apps.internal"}}
	r.update(result{"prod", prod, nil}, now, time.Minute, 1)
	if got, _ := r.current(now); !maps.Equal(got, dev) {
		t.Fatal(got)
	}
	r.current(now.Add(time.Minute))
	if r.ready(2) {
		t.Fatal("all views expired")
	}
	r.update(result{"dev", routes{}, nil}, now.Add(time.Minute), time.Minute, 2)
	if !r.ready(2) {
		t.Fatal("valid empty snapshot should restore readiness")
	}
}

func TestProjectedIdentityGeneration(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "..data")
	if err := os.Symlink("first", data); err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "tls.crt")
	key := filepath.Join(dir, "tls.key")
	c, k, err := identityPaths(cert, key)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(data); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("second", data); err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(c) != filepath.Join(dir, "first") || filepath.Dir(k) != filepath.Dir(c) {
		t.Fatal("mixed generations")
	}
	c, k, err = identityPaths(cert, key)
	if err != nil || filepath.Dir(c) != filepath.Join(dir, "second") || filepath.Dir(k) != filepath.Dir(c) {
		t.Fatalf("renewal missed: %s %s %v", c, k, err)
	}
}

func TestChecksConflictBeforeFiltering(t *testing.T) {
	now := time.Now()
	for _, checks := range []*checksPolicy{nil, fixturePolicy()} {
		cfg := config{domain: "apps.internal", maxRoutes: 10, checks: checks}
		hidden := service("", "hidden")
		hidden.GatewayUrl = ""
		_, err := collect(t.Context(), pages{second: &pb.ListServicesResponse{Services: []*pb.ServiceEndpointResponse{hidden}}}, "dev", cfg)
		want := codes.OK
		if checks != nil {
			want = codes.DataLoss
		}
		if status.Code(err) != want {
			t.Errorf("gateway conflict got %v want %v", err, want)
		}
		view := &pb.ServiceRouteSnapshot{Revision: "1", Routes: []*pb.DiscoveredServiceRoute{installation("holmes", now), installation("holmes", now.Add(time.Minute))}}
		_, err = installed(view, "dev", cfg, now)
		if status.Code(err) != want {
			t.Errorf("supervisor conflict got %v want %v", err, want)
		}
	}
}
