//go:build integration

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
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
	"google.golang.org/protobuf/types/known/timestamppb"
)

type testPKI struct {
	t   *testing.T
	dir string
}

func (p testPKI) write(name string, data []byte) string {
	p.t.Helper()
	path := filepath.Join(p.dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		p.t.Fatal(err)
	}
	return path
}

func (p testPKI) issue(name string, parent *tls.Certificate, dns string, uris ...string) tls.Certificate {
	p.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		p.t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	signer, issuer := key, cert
	if parent == nil {
		cert.IsCA = true
		cert.KeyUsage |= x509.KeyUsageCertSign
	} else {
		signer = parent.PrivateKey.(*ecdsa.PrivateKey)
		issuer = parent.Leaf
		cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}
		if dns != "" {
			cert.DNSNames = []string{dns}
			if name == "bridge" {
				cert.DNSNames = append(cert.DNSNames, "other.test")
			}
			if len(uris) == 0 {
				cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
			}
		}
		for _, id := range uris {
			u, err := url.Parse(id)
			if err != nil {
				p.t.Fatal(err)
			}
			cert.URIs = append(cert.URIs, u)
		}
		if name == "expired" {
			cert.NotAfter = time.Now().Add(-time.Minute)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, issuer, key.Public(), signer)
	if err != nil {
		p.t.Fatal(err)
	}
	raw, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		p.t.Fatal(err)
	}
	c := p.write(name+".crt", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	k := p.write(name+".key", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw}))
	pair, err := tls.LoadX509KeyPair(c, k)
	if err != nil {
		p.t.Fatal(err)
	}
	return pair
}

func (p testPKI) envoy(name, config string) {
	p.t.Helper()
	cmd := exec.Command("envoy", "--disable-hot-restart", "--concurrency", "1", "-l", "warning", "-c", p.write(name+".yaml", []byte(config)))
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		p.t.Fatal(err)
	}
	p.t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
}

const (
	dHost = "b7n4q2km5w3ty6xz.apps.internal"
	eHost = "anotherhash.apps.internal"
)

type checksDiscovery struct {
	pb.UnimplementedOpenShellServer
	pb.UnimplementedServiceDiscoveryServer
	ports    map[string]uint32
	withdraw atomic.Bool
	conflict atomic.Bool
}

func (d *checksDiscovery) ListServices(_ context.Context, req *pb.ListServicesRequest) (*pb.ListServicesResponse, error) {
	if req.WorkspaceScope.GetWorkspace() != "sre" {
		return nil, fmt.Errorf("wrong workspace")
	}
	page := &pb.ListServicesResponse{}
	add := func(alias, name, host string) {
		item := service(name, strings.TrimSuffix(host, ".apps.internal"))
		item.Endpoint.Metadata.Workspace = "sre"
		item.Endpoint.Sandbox = alias
		page.Services = append(page.Services, item)
	}
	if req.PageToken == "" {
		add("cluster-d", "", "default")
		add("cluster-e", "web", "web")
		add("cluster-f", "holmes", "other")
		add("cluster-e", "holmes", eHost)
		page.NextPageToken = "second"
	} else if !d.withdraw.Load() {
		add("cluster-d", "holmes", dHost)
		if d.conflict.Load() {
			add("cluster-d", "holmes", "another")
		}
	}
	return page, nil
}

func (d *checksDiscovery) GetServiceRouteSnapshot(_ context.Context, req *pb.GetServiceRouteSnapshotRequest) (*pb.GetServiceRouteSnapshotResponse, error) {
	if req.WorkspaceScope.GetWorkspace() != "sre" {
		return nil, fmt.Errorf("wrong workspace")
	}
	view := &pb.ServiceRouteSnapshot{Revision: "test"}
	for alias, host := range map[string]string{"cluster-d": dHost, "cluster-e": eHost} {
		if host == dHost && d.withdraw.Load() {
			continue
		}
		view.Routes = append(view.Routes, &pb.DiscoveredServiceRoute{Workspace: "sre", Sandbox: alias, Name: "holmes", Hostname: host,
			InstallationVersion: "1", Endpoint: &pb.ServiceRouteEndpoint{Host: "10.0.0.7", Port: d.ports[host]}, ExpiresAt: timestamppb.New(time.Now().Add(time.Minute))})
	}
	if d.conflict.Load() {
		view.Routes = append(view.Routes, view.Routes[0])
	}
	return &pb.GetServiceRouteSnapshotResponse{Snapshot: view}, nil
}

func TestEnvoyChecks(t *testing.T) {
	for _, mode := range []string{"gateway", "supervisor"} {
		t.Run(mode, func(t *testing.T) { checkAPI(t, mode) })
	}
}

func checkAPI(t *testing.T, mode string) {
	dir := t.TempDir()
	p := testPKI{t, dir}
	clientCA := p.issue("client-ca", nil, "")
	serverCA := p.issue("server-ca", nil, "")
	upstreamCA := p.issue("upstream-ca", nil, "")
	valid := p.issue("operator", &clientCA, "", operatorID)
	p.issue("bridge", &serverCA, checksHost)
	p.issue("relay", &upstreamCA, "", "spiffe://test/relay")
	p.issue("discovery", &upstreamCA, "", "spiffe://test/discovery")
	tc, err := checksTLS(checksHost, operatorID, dir+"/bridge.crt", dir+"/bridge.key", dir+"/client-ca.crt")
	if err != nil {
		t.Fatal(err)
	}

	discovery := &checksDiscovery{ports: map[string]uint32{}}
	rpc := grpc.NewServer()
	pb.RegisterOpenShellServer(rpc, discovery)
	pb.RegisterServiceDiscoveryServer(rpc, discovery)
	defer rpc.Stop()
	var hits atomic.Int32
	targets := map[string]http.Handler{}
	for host, alias := range map[string]string{dHost: "cluster-d", eHost: "cluster-e"} {
		targets[host] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			wantOrigin := ""
			if mode == "gateway" {
				wantOrigin = "https://" + host
			}
			if strings.Join(r.Header.Values("Origin"), ",") != wantOrigin {
				t.Errorf("unexpected upstream Origin for %s", mode)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if r.Host != host || r.Method != "POST" || r.RequestURI != checksPath || r.Header.Get("X-Target") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/json" {
				w.WriteHeader(400)
				return
			}
			switch r.Header.Get("X-API-Key") {
			case "fixture":
			case "redirect":
				http.Redirect(w, r, "/other", 302)
				return
			default:
				w.WriteHeader(401)
				return
			}
			body, _ := io.ReadAll(r.Body)
			fmt.Fprintf(w, "%s %s", alias, body)
		})
		if mode == "supervisor" {
			app := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.TLS.ServerName != host {
					w.WriteHeader(400)
					return
				}
				targets[host].ServeHTTP(w, r)
			}))
			app.TLS = &tls.Config{Certificates: []tls.Certificate{p.issue(alias, &upstreamCA, host)}}
			app.StartTLS()
			defer app.Close()
			discovery.ports[host] = uint32(app.Listener.Addr().(*net.TCPAddr).Port)
		}
	}
	gateway := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS.ServerName != "gateway.example.com" {
			w.WriteHeader(400)
			return
		}
		peer := r.TLS.PeerCertificates[0]
		if r.ProtoMajor == 2 && soleURI(peer, "spiffe://test/discovery") {
			rpc.ServeHTTP(w, r)
			return
		}
		if mode == "gateway" && soleURI(peer, "spiffe://test/relay") && targets[r.Host] != nil {
			targets[r.Host].ServeHTTP(w, r)
			return
		}
		w.WriteHeader(403)
	}))
	roots := x509.NewCertPool()
	roots.AddCert(upstreamCA.Leaf)
	gateway.TLS = &tls.Config{Certificates: []tls.Certificate{p.issue("gateway", &upstreamCA, "gateway.example.com")}, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert}
	gateway.EnableHTTP2 = true
	gateway.StartTLS()
	defer gateway.Close()
	address := gateway.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(address)
	settings := "checks.publisherVerified=true,gateway.host=127.0.0.1,gateway.port=" + port + ",routing.mode=" + mode + ",supervisor.caSecret=test,supervisor.serviceDomain=apps.internal,supervisor.discovery.mode=snapshot"
	chart, err := exec.Command("helm", "template", "checks-bridge", "../../charts/openshell-service-bridge", "-n", "sre-bridge", "-f", "../../examples/checks/values.yaml", "--show-only", "templates/configmap.yaml", "--set", settings).CombinedOutput()
	if err != nil {
		t.Fatalf("%v %s", err, chart)
	}
	before, bootstrap, ok := strings.Cut(string(chart), "envoy.yaml: |\n")
	if !ok {
		t.Fatal("missing bootstrap")
	}
	_, quoted, _ := strings.Cut(before, "policy.json: ")
	raw, err := strconv.Unquote(strings.TrimSpace(quoted))
	if err != nil {
		t.Fatal(err)
	}
	policy := new(checksPolicy)
	if err := json.Unmarshal([]byte(raw), policy); err != nil {
		t.Fatal(err)
	}
	c := config{mode: mode, supervisorDiscovery: "snapshot", supervisorCA: dir + "/upstream-ca.crt", gateway: address, serverName: "gateway.example.com", ca: dir + "/upstream-ca.crt", cert: dir + "/discovery.crt", key: dir + "/discovery.key", publicHost: checksHost, workspaces: []string{"sre"}, domain: "apps.internal", interval: 150 * time.Millisecond, timeout: time.Second, maxRoutes: 100, maxStale: 5 * time.Second, output: dir + "/routes.json", checks: policy}
	if err := c.validate(); err != nil {
		t.Fatal(err)
	}
	socket := dir + "/s"
	if len(socket) >= 104 {
		t.Fatalf("use shorter TMPDIR for Unix socket (%d)", len(socket))
	}
	h := newChecksHandler(c, socket)
	defer h.proxy.CloseIdleConnections()
	ctx, cancel := context.WithCancel(t.Context())
	rawUpdates, updates := make(chan result), make(chan result)
	startDiscovery(ctx, c, rawUpdates)
	go localize(ctx, rawUpdates, updates)
	done := make(chan error, 1)
	go func() { done <- publishRoutes(ctx, c, updates, h, make(chan error, 1)) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for h.current.Load() == nil || len(h.current.Load().services) != 2 {
		if time.Now().After(deadline) {
			t.Fatal("expected two eligible services")
		}
		time.Sleep(10 * time.Millisecond)
	}
	bootstrap = strings.NewReplacer("/checks/envoy.sock", socket, "/routes/", dir+"/", "/etc/gateway/ca.crt", c.ca, "/etc/upstream/tls.", dir+"/relay.").Replace(bootstrap)
	p.envoy("proxy", bootstrap)
	srv := h.server(tc)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go srv.ServeTLS(listener, "", "")
	defer srv.Close()
	_, tlsPort, _ := net.SplitHostPort(listener.Addr().String())
	sidecar, err := os.ReadFile("../../examples/checks/operator-envoy.yaml")
	if err != nil {
		t.Fatal(err)
	}
	p.envoy("sidecar", strings.NewReplacer("address: "+checksHost, "address: 127.0.0.1", "port_value: 443", "port_value: "+tlsPort, "/etc/client/tls.", dir+"/operator.", "/etc/bridge-ca/ca.crt", dir+"/server-ca.crt").Replace(string(sidecar)))
	exerciseChecks(t, p, listener.Addr().String(), valid, clientCA, serverCA, discovery, &hits)
}

func exerciseChecks(t *testing.T, p testPKI, addr string, valid, clientCA, serverCA tls.Certificate, d *checksDiscovery, hits *atomic.Int32) {
	roots := x509.NewCertPool()
	roots.AddCert(serverCA.Leaf)
	client := func(pair tls.Certificate, sni string) *http.Client {
		tc := &tls.Config{RootCAs: roots, ServerName: sni}
		if pair.Leaf != nil {
			tc.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &pair, nil }
		}
		return &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: tc, DisableKeepAlives: true}}
	}
	const loop = "http://127.0.0.1:18081"
	direct := "https://" + addr
	request := func(c *http.Client, base, method, host, path, body, key string) (int, string) {
		req, err := http.NewRequest(method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-API-Key", key)
		req.Header.Set("X-Target", "cluster-e")
		req.Header.Set("Origin", "https://untrusted.example")
		req.Header.Set("Authorization", "fixture")
		resp, err := c.Do(req)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	good := client(valid, checksHost)
	expect := func(body string, status int, want string) {
		t.Helper()
		deadline := time.Now().Add(8 * time.Second)
		for {
			code, got := request(good, loop, "POST", "", checksPath, body, "fixture")
			if code == status && (status != 200 || got == want+" "+body) {
				return
			}
			if time.Now().After(deadline) || code == 200 && status == 200 {
				t.Fatalf("got %d %q want %d %s", code, got, status, want)
			}
			time.Sleep(80 * time.Millisecond)
		}
	}
	e := strings.Replace(smoke, "cluster-d", "cluster-e", 1)
	expect(smoke, 200, "cluster-d")
	expect(strings.Replace(smoke, "smoke", scheduled, 1), 200, "cluster-d")
	expect(e, 200, "cluster-e")
	if hits.Load() != 3 {
		t.Fatal("unexpected target count")
	}
	for name, pair := range map[string]tls.Certificate{
		"missing":   {},
		"wrong":     p.issue("other", &clientCA, "", operatorID+"-other"),
		"multiple":  p.issue("multi", &clientCA, "", operatorID, "spiffe://test/other"),
		"extra DNS": p.issue("extra", &clientCA, "extra.test", operatorID),
		"expired":   p.issue("expired", &clientCA, "", operatorID),
		"untrusted": p.issue("untrusted", &serverCA, "", operatorID),
		"SNI":       valid,
	} {
		c := client(pair, checksHost)
		if name == "SNI" {
			// Isolate server-side SNI rejection from client hostname validation.
			c.Transport.(*http.Transport).TLSClientConfig.ServerName = "other.test"

		}
		if code, _ := request(c, direct, "POST", checksHost, checksPath, smoke, "fixture"); code != 0 {
			t.Errorf("TLS allowed %s", name)
		}
	}
	for _, tc := range []struct{ method, host, path, body string }{
		{"GET", checksHost, checksPath, smoke}, {"POST", "other.test", checksPath, smoke},
		{"POST", checksHost, checksPath + "?x", smoke}, {"POST", checksHost, "/api%2fchecks/execute", smoke},
		{"POST", checksHost, "/b7n4q2km5w3ty6xz/", smoke}, {"POST", checksHost, checksPath, strings.Repeat(" ", maxBody) + smoke},
		{"POST", checksHost, checksPath, strings.Replace(smoke, "cluster-d", "cluster-f", 1)},
		{"POST", checksHost, checksPath, "{\"name\":\"x\"," + smoke[1:]},
	} {
		if code, _ := request(good, direct, tc.method, tc.host, tc.path, tc.body, "fixture"); code < 400 || code >= 500 {
			t.Errorf("%s %s got %d", tc.method, tc.path, code)
		}
	}
	expect(strings.Replace(smoke, "sre-checks/", "bad/", 1), 403, "")
	if hits.Load() != 3 {
		t.Fatal("rejected request reached backend")
	}
	for key, want := range map[string]int{"wrong": 401, "redirect": 502} {
		if code, _ := request(good, loop, "POST", "", checksPath, smoke, key); code != want {
			t.Errorf("application response %d want %d", code, want)
		}
	}
	d.conflict.Store(true)
	expect(smoke, 503, "")
	expect(e, 503, "")
	d.conflict.Store(false)
	expect(e, 200, "cluster-e")
	d.withdraw.Store(true)
	expect(smoke, 404, "")
	before := hits.Load()
	expect(smoke, 404, "")
	expect(e, 200, "cluster-e")
	if hits.Load() != before+1 {
		t.Fatal("unexpected target after withdrawal")
	}
	t.Log("Operator sidecar mTLS, D/E, scheduled child, identity and HTTP denial, application key, redirect and withdrawal passed")
}
