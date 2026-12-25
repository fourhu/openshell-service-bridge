// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// Adapted from OpenShell service-router-envoy v0.1.14 discovery.rs.
// Share discovery credentials across both routing modes.

package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"math/rand/v2"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	model "github.com/ai-openshell/sdk-go/proto/datamodelv1"
	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

var label = regexp.MustCompile("^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$")

func validDomain(domain string) bool {
	if len(domain) > 253 {
		return false
	}
	for part := range strings.SplitSeq(domain, ".") {
		if !label.MatchString(part) {
			return false
		}
	}
	return true
}

func dialGateway(cfg config) (*grpc.ClientConn, error) {
	ca, err := readCredential(cfg.ca)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return nil, errors.New("invalid gateway CA bundle")
	}
	transport := &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, ServerName: cfg.serverName}
	if cfg.cert != "" {
		cert, err := readIdentity(cfg.cert, cfg.key)
		if err != nil {
			return nil, err
		}
		transport.Certificates = []tls.Certificate{cert}
	}
	return grpc.NewClient(cfg.gateway, grpc.WithTransportCredentials(credentials.NewTLS(transport)))
}

type endpoint struct{ workspace, sandbox, service string }
type route struct {
	host         string
	address      netip.AddrPort // Only set for an installed Supervisor route.
	installation string
	expires      time.Time
}
type routes map[endpoint]route

func gatewayHost(raw, domain string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", status.Error(codes.DataLoss, "invalid gateway_url")
	}
	host := strings.ToLower(u.Hostname())
	prefix, ok := strings.CutSuffix(host, "."+domain)
	if !ok || len(host) > 253 || !label.MatchString(prefix) {
		return "", status.Error(codes.DataLoss, "unexpected service hostname in gateway_url")
	}
	// The address, port and TLS identity come only from the static Envoy cluster.
	return host, nil
}

func authenticated(ctx context.Context, tokenFile string) (context.Context, error) {
	if tokenFile != "" {
		data, err := readCredential(tokenFile)
		if err != nil {
			return nil, err
		}
		token := strings.TrimSpace(string(data))
		if token == "" {
			return nil, status.Error(codes.Unauthenticated, "empty discovery token")
		}
		ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	}
	return ctx, nil
}

func scope(workspace string) *model.WorkspaceSelector {
	return &model.WorkspaceSelector{Selection: &model.WorkspaceSelector_Workspace{Workspace: workspace}}
}

func collect(ctx context.Context, client pb.OpenShellClient, workspace, domain, tokenFile string, limit int, metrics *skipMetrics) (routes, error) {
	ctx, err := authenticated(ctx, tokenFile)
	if err != nil {
		return nil, err
	}
	req := &pb.ListServicesRequest{
		WorkspaceScope: scope(workspace),
		PageSize:       500,
	}
	found := make(routes)
	skipped := make(map[endpoint]string)
	remaining := limit
	seen := map[string]bool{}
	for {
		page, err := client.ListServices(ctx, req)
		if err != nil {
			return nil, err
		}
		remaining -= len(page.Services)
		if remaining < 0 {
			return nil, status.Error(codes.DataLoss, "workspace service limit exceeded")
		}
		for _, item := range page.Services {
			ep := item.GetEndpoint()
			if ep.GetMetadata().GetWorkspace() != workspace {
				return nil, status.Error(codes.DataLoss, "unexpected workspace in ListServices")
			}
			if reason := skipReason(item); reason != "" {
				skipped[endpoint{workspace, ep.Sandbox, ep.Name}] = reason
				continue
			}
			if !label.MatchString(ep.Sandbox) || (ep.Name != "" && !label.MatchString(ep.Name)) {
				return nil, status.Error(codes.DataLoss, "invalid service or sandbox name")
			}
			host, err := gatewayHost(item.GatewayUrl, domain)
			if err != nil {
				return nil, err
			}
			key := endpoint{workspace, ep.Sandbox, ep.Name}
			if _, duplicate := found[key]; duplicate {
				return nil, errors.New("duplicate endpoint in paginated result")
			}
			found[key] = route{host: host}
		}
		token := page.NextPageToken
		if token == "" {
			metrics.record(workspace, skipped)
			return found, nil
		}
		if seen[token] {
			return nil, errors.New("repeated pagination token")
		}
		seen[token] = true
		req.PageToken = token
	}
}

func readCredential(path string) ([]byte, error) {
	const maxBytes = 1 << 20
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, status.Error(codes.InvalidArgument, "expected a regular credential file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if len(data) > maxBytes {
		return nil, status.Error(codes.InvalidArgument, "credential exceeds one MiB")
	}
	return data, err
}

// Kubernetes projects both files through a single ..data symlink. Pin its
// target once so a Secret refresh cannot mix the old key with the new cert.
func identityPaths(cert, key string) (string, string, error) {
	dir := filepath.Dir(cert)
	if dir != filepath.Dir(key) {
		return cert, key, nil
	}
	generation, err := os.Readlink(filepath.Join(dir, "..data"))
	if errors.Is(err, os.ErrNotExist) {
		return cert, key, nil
	}
	if err != nil {
		return "", "", err
	}
	if !filepath.IsAbs(generation) {
		generation = filepath.Join(dir, generation)
	}
	return filepath.Join(generation, filepath.Base(cert)), filepath.Join(generation, filepath.Base(key)), nil
}

func readIdentity(cert, key string) (tls.Certificate, error) {
	cert, key, err := identityPaths(cert, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	chain, err := readCredential(cert)
	if err != nil {
		return tls.Certificate{}, err
	}
	private, err := readCredential(key)
	if err != nil {
		return tls.Certificate{}, err
	}
	pair, err := tls.X509KeyPair(chain, private)
	if err != nil {
		return tls.Certificate{}, status.Error(codes.Unauthenticated, "invalid discovery client identity")
	}
	return pair, nil
}

// Spread requests without extending the configured interval or stale budget.
func jitter(d time.Duration) time.Duration {
	if d < 10 {
		return d
	}
	return d - rand.N(d/10)
}

func poll(ctx context.Context, c config, workspace string, updates chan<- result, slots chan struct{}) {
	select {
	case <-ctx.Done():
		return
	case <-time.After(rand.N(min(c.interval, time.Second))):
	}
	var conn *grpc.ClientConn
	var renew time.Time
	defer func() {
		if conn != nil {
			conn.Close()
		}
	}()
	backoff := time.Second
	for {
		var err error
		// Bound connection lifetime just as the upstream watch reconnect does.
		if conn == nil || !time.Now().Before(renew) {
			if conn != nil {
				conn.Close()
			}
			conn, err = dialGateway(c)
			renew = time.Now().Add(time.Minute)
		}
		var services routes
		if err == nil {
			if c.mode == "supervisor" {
				services, err = getSnapshot(ctx, pb.NewServiceDiscoveryClient(conn), workspace, c, slots)
			} else {
				request, cancel := context.WithTimeout(ctx, c.timeout)
				services, err = collect(request, pb.NewOpenShellClient(conn), workspace, c.domain, c.tokenFile, c.maxRoutes, c.skipped)
				cancel()
			}
		}
		select {
		case <-ctx.Done():
			return
		case updates <- result{workspace, services, err}:
		}
		delay := c.interval
		if err != nil {
			if conn != nil {
				conn.Close()
				conn = nil
			}
			delay = backoff
			backoff = min(2*backoff, 30*time.Second)
		} else {
			backoff = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(jitter(delay)):
		}
	}
}
