//go:build integration

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

type testGateway struct {
	pb.UnimplementedOpenShellServer
	deleted atomic.Bool
}

func (g *testGateway) ListServices(ctx context.Context, req *pb.ListServicesRequest) (*pb.ListServicesResponse, error) {
	if req.WorkspaceScope.GetWorkspace() != "dev" || strings.Join(metadata.ValueFromIncomingContext(ctx, "authorization"), "") != "Bearer fixture" {
		return nil, status.Error(codes.PermissionDenied, "unexpected discovery request")
	}
	if req.PageToken == "" {
		return &pb.ListServicesResponse{
			Services:      []*pb.ServiceEndpointResponse{service("", "dev--demo")},
			NextPageToken: "page2",
		}, nil
	}
	if req.PageToken != "page2" {
		return nil, status.Error(codes.InvalidArgument, "unknown page")
	}
	if g.deleted.Load() {
		return &pb.ListServicesResponse{}, nil
	}
	return &pb.ListServicesResponse{Services: []*pb.ServiceEndpointResponse{
		service("web", "dev--demo--web"),
		service("api", "b7n4q2km5w3ty6xz"),
	}}, nil
}

func TestEnvoy(t *testing.T) {
	gateway := &testGateway{}
	rpc := grpc.NewServer()
	pb.RegisterOpenShellServer(rpc, gateway)
	defer rpc.Stop()
	upstream := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 {
			rpc.ServeHTTP(w, r)
			return
		}
		if r.TLS.ServerName != "example.com" || r.Header.Get("Authorization") != "" {
			w.WriteHeader(400)
			return
		}
		fmt.Fprintf(w, "%s %s", r.Host, r.RequestURI)
	}))
	upstream.EnableHTTP2 = true
	upstream.StartTLS()
	defer upstream.Close()
	dir := t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	pair := upstream.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(pair.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	write("tls.key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}))
	cert := write("tls.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}))
	address := upstream.Listener.Addr().String()
	cfg := config{gateway: address, serverName: "example.com", ca: cert, tokenFile: write("token", []byte("fixture")),
		publicHost: "example.com", domain: "apps.internal", workspaces: []string{"dev"},
		interval: 150 * time.Millisecond, timeout: time.Second, maxRoutes: 4096, maxStale: 5 * time.Second, output: filepath.Join(dir, "routes.json")}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- run(ctx, cfg) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	_, port, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	chart, err := exec.Command("helm", "template", "test", "../../charts/openshell-service-bridge",
		"--show-only", "templates/configmap.yaml", "--set", "gateway.host=127.0.0.1,gateway.serverName=example.com,gateway.port="+port).CombinedOutput()
	if err != nil {
		t.Fatalf("helm: %v %s", err, chart)
	}
	_, bootstrap, ok := strings.Cut(string(chart), "envoy.yaml: |\n")
	if !ok {
		t.Fatal("missing bootstrap")
	}
	bootstrap = strings.NewReplacer("/etc/apps/", dir+"/", "/etc/gateway/ca.crt", cert,
		"/routes/routes.json", cfg.output, "0.0.0.0", "127.0.0.1").Replace(bootstrap)
	// Like the Pod entrypoint, wait for the first atomic RDS publication.
	startupDeadline := time.Now().Add(3 * time.Second)
	for {
		if info, err := os.Stat(cfg.output); err == nil && info.Size() > 0 {
			break
		}
		if time.Now().After(startupDeadline) {
			t.Fatal("initial RDS file missing")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cmd := exec.Command("envoy", "--concurrency", "1", "--disable-hot-restart", "-l", "warning", "-c", write("bootstrap.yaml", []byte(bootstrap)))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"}}}
	defer client.CloseIdleConnections()
	check := func(url string, want int, body string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		var got string
		for time.Now().Before(deadline) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = "example.com:8443"
			resp, err := client.Do(req)
			if err == nil {
				data, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err == nil && resp.StatusCode == want && string(data) == body {
					return
				}
				got = fmt.Sprintf("%d %q", resp.StatusCode, data)
			} else {
				got = err.Error()
			}
			time.Sleep(75 * time.Millisecond)
		}
		t.Fatalf("%s got %s, want %d %q", url, got, want, body)
	}
	const base = "https://127.0.0.1:8443/"
	check(base+"dev--demo--web/api?q=x", 200, "dev--demo--web.apps.internal /api?q=x")
	check("http://127.0.0.1:8081/ready", 200, "")
	check(base+"dev--demo/", 200, "dev--demo.apps.internal /")
	check(base+"dev--demo/web/index.html", 200, "dev--demo.apps.internal /web/index.html")
	check(base+"b7n4q2km5w3ty6xz/status", 200, "b7n4q2km5w3ty6xz.apps.internal /status")
	check(base+"dev--demo--api/status", 404, "")
	check(base+"dev--demo--missing/", 404, "")
	check(base+"dev--demo--web2/", 404, "")
	check(base+"dev--demo2/", 404, "")
	check(base+"dev/demo/@web/", 404, "")
	gateway.deleted.Store(true)
	check(base+"dev--demo--web/", 404, "")
	check(base+"b7n4q2km5w3ty6xz/", 404, "")
	check(base+"dev--demo/ok", 200, "dev--demo.apps.internal /ok")
	check("http://127.0.0.1:8081/ready", 200, "")
}
