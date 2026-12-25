//go:build integration

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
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
	h2 := service("h2", "dev--demo--h2")
	h2.Endpoint.BackendHttpVersion = pb.ServiceBackendHttpVersion_SERVICE_BACKEND_HTTP_VERSION_HTTP2
	h2.GatewayUrl = ""
	return &pb.ListServicesResponse{Services: []*pb.ServiceEndpointResponse{
		h2,
		service("web", "dev--demo--web"),
		service("api", "b7n4q2km5w3ty6xz"),
	}}, nil
}

// Model a sandbox app mounted at / that sends the browser to /login.
func redirectResponse(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Path == "/fixture" {
		pathFixture(w, r)
		return true
	}
	if r.URL.Path == "/" && r.Host == "dev--demo--web.apps.internal" {
		w.Header().Set("Location", "/login")
		w.WriteHeader(http.StatusFound)
		return true
	}
	if r.URL.Path == "/prefix" {
		fmt.Fprint(w, strings.Join(r.Header.Values("X-Forwarded-Prefix"), ","))
		return true
	}
	if r.URL.Path == "/redirect" {
		code, _ := strconv.Atoi(r.URL.Query().Get("status"))
		w.Header().Set("Location", r.URL.Query().Get("to"))
		w.WriteHeader(code)
		return true
	}
	if r.URL.Path == "/login" {
		fmt.Fprint(w, "login on "+r.Host)
		return true
	}
	return false
}

func TestEnvoy(t *testing.T) {
	for _, mode := range []string{"gateway", "subdomain", "watch", "snapshot"} {
		t.Run(mode, func(t *testing.T) { checkEnvoy(t, mode) })
	}
}

func checkEnvoy(t *testing.T, mode string) {
	isolated := mode == "subdomain"
	if isolated {
		mode = "gateway"
	}
	gateway := &testGateway{}
	rpc := grpc.NewServer()
	pb.RegisterOpenShellServer(rpc, gateway)
	direct := &testDiscovery{changed: make(chan struct{}, 1)}
	pb.RegisterServiceDiscoveryServer(rpc, direct)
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
		if redirectResponse(w, r) {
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
	cfg := config{snapshotConcurrency: 1, mode: "gateway", gateway: address, serverName: "example.com", ca: cert, tokenFile: write("token", []byte("fixture")),
		publicHost: "example.com", domain: "apps.internal", workspaces: []string{"dev"},
		interval: 150 * time.Millisecond, timeout: time.Second, maxRoutes: 4096, maxStale: 5 * time.Second, output: filepath.Join(dir, "routes.json")}
	settings := "gateway.host=127.0.0.1,gateway.serverName=example.com"
	if isolated {
		cfg.subdomains = true
		settings += ",routing.addressing=subdomain"
	}
	if mode != "gateway" {
		cfg.mode = "supervisor"
		cfg.supervisorDiscovery = mode
		pair := listenerCertificate(t)
		cfg.supervisorCA = write("listener.crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: pair.Certificate[0]}))
		direct.port.Store(startListener(t, pair, "first"))
		settings += ",routing.mode=supervisor,supervisor.caSecret=app-ca,supervisor.serviceDomain=apps.internal,supervisor.discovery.mode=" + mode
		direct.nextPort = startListener(t, pair, "second")
	}
	if err := cfg.validate(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		if mode == "gateway" {
			done <- run(ctx, cfg)
			return
		}
		// Keep both mock listeners bound to loopback. Substitute only the test
		// Pod IP after the production discovery and validation steps.
		raw, local := make(chan result), make(chan result)
		startDiscovery(ctx, cfg, raw)
		go localize(ctx, raw, local)
		done <- reconcile(ctx, cfg, local)
	}()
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
		"--show-only", "templates/configmap.yaml", "--set", settings+",gateway.port="+port).CombinedOutput()
	if err != nil {
		t.Fatalf("helm: %v %s", err, chart)
	}
	_, bootstrap, ok := strings.Cut(string(chart), "envoy.yaml: |\n")
	if !ok {
		t.Fatal("missing bootstrap")
	}
	bootstrap = strings.NewReplacer("/etc/apps/", dir+"/", "/etc/gateway/ca.crt", cert,
		"/routes/", dir+"/", "0.0.0.0", "127.0.0.1").Replace(bootstrap)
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
	cmd := exec.Command("envoy", "--concurrency", "1", "--disable-hot-restart", "--drain-strategy", "immediate", "--drain-time-s", "1", "-l", "warning", "-c", write("bootstrap.yaml", []byte(bootstrap)))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cmd.Process.Kill(); cmd.Wait() }()

	roots := x509.NewCertPool()
	roots.AddCert(upstream.Certificate())
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "example.com"}}}
	defer client.CloseIdleConnections()
	host := "example.com:8443"
	check := func(url string, want int, body string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		var got string
		for time.Now().Before(deadline) {
			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Host = host
			req.Header.Set("X-Forwarded-Prefix", "/untrusted")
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
	// Inspect the first response without following any external redirects.
	location := func(path string, code int, want string) {
		t.Helper()
		req, err := http.NewRequest("GET", base+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		single := &http.Client{Transport: client.Transport, Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := single.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Location"); resp.StatusCode != code || got != want {
			t.Fatalf("GET %s: %d Location %q, want %d %q", path, resp.StatusCode, got, code, want)
		}
	}
	if isolated {
		host = "dev--demo--web.example.com:8443"
		check(base+"api?q=x", 200, "dev--demo--web.apps.internal /api?q=x")
		check(base, 200, "login on dev--demo--web.apps.internal")
		location("", 302, "/login")
		testPathResponse(t, client, base, host, "", false)
		check(base+"_next/static/main.js", 200, "dev--demo--web.apps.internal /_next/static/main.js")
		check(base+"api/web-auth", 200, "dev--demo--web.apps.internal /api/web-auth")
		check(base+"dev--demo/other", 200, "dev--demo--web.apps.internal /dev--demo/other")
		host = "b7n4q2km5w3ty6xz.example.com"
		check(base, 200, "b7n4q2km5w3ty6xz.apps.internal /")
		host = "other.example.com"
		check(base, 404, "")
		host = "example.com"
		check(base+"dev--demo--web/", 404, "")
		if err := drain(ctx, time.Second); err != nil {
			t.Fatal(err)
		}
		return
	}
	if mode != "gateway" {
		const url = base + "dev--demo--web/api?q=x"
		check(url, 200, "first dev--demo--web.apps.internal /api?q=x HTTP/1.1")
		check(base+"dev--demo--web/", 200, "login on dev--demo--web.apps.internal")
		check(base+"dev--demo--web/prefix", 200, "/dev--demo--web")
		testPathResponse(t, client, base, host, "/dev--demo--web", false)
		check("http://127.0.0.1:8081/ready", 200, "")
		check(base+"dev--demo/", 404, "")
		client.CloseIdleConnections()
		transport := client.Transport.(*http.Transport).Clone()
		transport.ForceAttemptHTTP2 = true
		client.Transport = transport
		defer transport.CloseIdleConnections()
		direct.replace(direct.nextPort)
		check(url, 200, "second dev--demo--web.apps.internal /api?q=x HTTP/2.0")
		if mode == "watch" {
			// The replacement arrived on a new stream. No subsequent event
			// withdraws it. Its own lease must remove the route.
			check(url, 404, "")
			if direct.port.Load() == 0 || direct.streams.Load() != 2 {
				t.Fatal("expected a stalled second watch")
			}
		} else {
			direct.replace(0)
		}
		check(url, 404, "")
		check("http://127.0.0.1:8081/ready", 200, "")
		return
	}
	check(base+"dev--demo--web/api?q=x", 200, "dev--demo--web.apps.internal /api?q=x")
	check(base+"dev--demo--web/", 200, "login on dev--demo--web.apps.internal")
	check(base+"login", 404, "")
	check(base+"api/web-auth", 404, "")
	check(base+"_next/static/main.js", 404, "")
	check(base+"dev--demo--web/prefix", 200, "/dev--demo--web")
	check(base+"b7n4q2km5w3ty6xz/prefix", 200, "/b7n4q2km5w3ty6xz")
	check(base+"dev--demo--web/_next/static/main.js", 200, "dev--demo--web.apps.internal /_next/static/main.js")
	check(base+"dev--demo--web/api/web-auth", 200, "dev--demo--web.apps.internal /api/web-auth")
	location("dev--demo--web/", 302, "/dev--demo--web/login")
	testPathResponse(t, client, base, host, "/dev--demo--web", true)
	for _, tc := range []struct {
		code         int
		target, want string
	}{
		{301, "/", "/dev--demo--web/"},
		{302, "/login?next=%2Fhome#form", "/dev--demo--web/login?next=%2Fhome#form"},
		{303, "/dev--demo--web/login", "/dev--demo--web/login"},
		{307, "/dev--demo--web2/login", "/dev--demo--web/dev--demo--web2/login"},
		{308, "/login", "/dev--demo--web/login"},
		{302, "login", "login"},
		{302, "https://example.com/login", "/dev--demo--web/login"},
		{302, "https://example.com:443/login?next=/", "/dev--demo--web/login?next=/"},
		{307, "http://example.com/login", "/dev--demo--web/login"},
		{302, "https://example.com.other.test/login", "https://example.com.other.test/login"},
		{302, "https://id.example.com/login", "https://id.example.com/login"},
		{302, "//id.example.com/login", "//id.example.com/login"},
		{201, "/resource", "/resource"},
	} {
		location("dev--demo--web/redirect?status="+strconv.Itoa(tc.code)+"&to="+url.QueryEscape(tc.target), tc.code, tc.want)
	}
	location("b7n4q2km5w3ty6xz/redirect?status=302&to=%2Flogin", 302, "/b7n4q2km5w3ty6xz/login")
	check("http://127.0.0.1:8081/ready", 200, "")
	check(base+"dev--demo/", 200, "dev--demo.apps.internal /")
	check(base+"dev--demo/web/index.html", 200, "dev--demo.apps.internal /web/index.html")
	check(base+"b7n4q2km5w3ty6xz/status", 200, "b7n4q2km5w3ty6xz.apps.internal /status")
	check(base+"dev--demo--api/status", 404, "")
	check(base+"dev--demo--h2/", 404, "")
	resp, err := client.Get("http://127.0.0.1:8081/metrics")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || !strings.Contains(string(data), `openshell_service_bridge_skipped_services{reason="http2_only"} 1`) {
		t.Fatalf("missing skipped route metric: %s (%v)", data, err)
	}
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

type testDiscovery struct {
	pb.UnimplementedServiceDiscoveryServer
	streams  atomic.Uint32
	port     atomic.Uint32
	nextPort uint32
	changed  chan struct{}
}

func (d *testDiscovery) replace(port uint32) {
	d.port.Store(port)
	select {
	case d.changed <- struct{}{}:
	default:
	}
}

func (d *testDiscovery) view(ctx context.Context, workspace string) (*pb.ServiceRouteSnapshot, error) {
	if workspace != "dev" || strings.Join(metadata.ValueFromIncomingContext(ctx, "authorization"), "") != "Bearer fixture" {
		return nil, status.Error(codes.PermissionDenied, "unexpected discovery request")
	}
	port := d.port.Load()
	view := &pb.ServiceRouteSnapshot{Revision: fmt.Sprint(port)}
	if port != 0 {
		view.Routes = []*pb.DiscoveredServiceRoute{{
			Workspace: "dev", Sandbox: "demo", Name: "web", Hostname: "dev--demo--web.apps.internal",
			Endpoint:            &pb.ServiceRouteEndpoint{Host: "10.0.0.7", Port: port},
			InstallationVersion: fmt.Sprint(port), DeclarationRevision: 1, ExpiresAt: timestamppb.New(time.Now().Add(20 * time.Second)),
		}}
	}
	return view, nil
}

func (d *testDiscovery) GetServiceRouteSnapshot(ctx context.Context, req *pb.GetServiceRouteSnapshotRequest) (*pb.GetServiceRouteSnapshotResponse, error) {
	view, err := d.view(ctx, req.WorkspaceScope.GetWorkspace())
	if err != nil {
		return nil, err
	}
	return &pb.GetServiceRouteSnapshotResponse{Snapshot: view}, nil
}

func (d *testDiscovery) WatchServiceRoutes(req *pb.WatchServiceRoutesRequest, stream grpc.ServerStreamingServer[pb.WatchServiceRoutesResponse]) error {
	n := d.streams.Add(1)
	for {
		view, err := d.view(stream.Context(), req.WorkspaceScope.GetWorkspace())
		if err != nil {
			return err
		}
		if n == 2 {
			view.Routes[0].ExpiresAt = timestamppb.New(time.Now().Add(2 * time.Second))
		}
		if err := stream.Send(&pb.WatchServiceRoutesResponse{Snapshot: view}); err != nil {
			return err
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-d.changed:
			if n == 1 {
				return nil
			}
		}
	}
}

func localize(ctx context.Context, raw <-chan result, local chan<- result) {
	for {
		select {
		case <-ctx.Done():
			return
		case view := <-raw:
			for k, v := range view.services {
				if v.address.Addr() == netip.MustParseAddr("10.0.0.7") {
					v.address = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), v.address.Port())
					view.services[k] = v
				}
			}
			select {
			case local <- view:
			case <-ctx.Done():
				return
			}
		}
	}
}

func listenerCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"*.apps.internal"},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, BasicConstraintsValid: true, IsCA: true}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func startListener(t *testing.T, pair tls.Certificate, name string) uint32 {
	t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != r.Host || r.Header.Get("Authorization") != "" {
			w.WriteHeader(http.StatusMisdirectedRequest)
			return
		}
		if redirectResponse(w, r) {
			return
		}
		fmt.Fprintf(w, "%s %s %s %s", name, r.Host, r.RequestURI, r.Proto)
	}))
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	server.EnableHTTP2 = true
	server.StartTLS()
	t.Cleanup(server.Close)
	return uint32(server.Listener.Addr().(*net.TCPAddr).Port)
}
