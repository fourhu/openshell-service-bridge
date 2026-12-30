// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// Adapted from OpenShell service-router-envoy discovery for HTTP path routing.

package main

import (
	"context"
	"errors"
	"io"
	"net/netip"
	"strings"
	"time"

	pb "github.com/ai-openshell/sdk-go/proto/openshellv1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Both RPCs deliver complete replacements. A malformed response must never
// publish a partial view. An already expired lease is a normal withdrawal.
func installed(view *pb.ServiceRouteSnapshot, workspace string, c config, now time.Time) (routes, error) {
	if view.GetRevision() == "" || len(view.Routes) > c.maxRoutes {
		return nil, status.Error(codes.DataLoss, "missing or oversized route snapshot")
	}
	found := make(routes, len(view.Routes))
	seenKeys := map[endpoint]bool{}
	for _, item := range view.Routes {
		if item.GetWorkspace() != workspace || !label.MatchString(item.Sandbox) || (item.Name != "" && !label.MatchString(item.Name)) {
			return nil, status.Error(codes.DataLoss, "invalid route identity")
		}
		prefix, ok := strings.CutSuffix(item.Hostname, "."+c.domain)
		if !ok || !label.MatchString(prefix) || len(item.Hostname) > 253 || item.InstallationVersion == "" || !item.ExpiresAt.IsValid() {
			return nil, status.Error(codes.DataLoss, "invalid installed service")
		}
		addr, err := netip.ParseAddr(item.Endpoint.GetHost())
		port := item.Endpoint.GetPort()
		if err != nil || addr.Zone() != "" || !addr.Unmap().IsGlobalUnicast() || port == 0 || port > 65535 {
			return nil, status.Error(codes.DataLoss, "invalid Supervisor endpoint")
		}
		key := endpoint{workspace, item.Sandbox, item.Name}
		if c.checks != nil {
			if seenKeys[key] {
				return nil, status.Error(codes.DataLoss, "duplicate checks endpoint")
			}
			seenKeys[key] = true
		}
		remaining := item.ExpiresAt.AsTime().Sub(now)
		if remaining <= 0 {
			continue
		}
		if _, duplicate := found[key]; duplicate {
			return nil, status.Error(codes.DataLoss, "duplicate installed route")
		}
		found[key] = route{host: item.Hostname, address: netip.AddrPortFrom(addr.Unmap(), uint16(port)), installation: item.InstallationVersion, expires: now.Add(remaining)}
	}
	return found, nil
}

func getSnapshot(ctx context.Context, client pb.ServiceDiscoveryClient, workspace string, c config, slots chan struct{}) (routes, error) {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ctx, err := authenticated(ctx, c.tokenFile)
	if err != nil {
		return nil, err
	}
	reply, err := client.GetServiceRouteSnapshot(ctx, &pb.GetServiceRouteSnapshotRequest{WorkspaceScope: scope(workspace)})
	if err != nil {
		return nil, err
	}
	return installed(reply.GetSnapshot(), workspace, c, time.Now())
}

// A watch starts with a full snapshot, including after reconnect. Reopen
// the connection to reload projected credentials at every stream boundary.
func watch(ctx context.Context, c config, workspace string, updates chan<- result) {
	delay := time.Second
	for ctx.Err() == nil {
		err := watchOnce(ctx, c, workspace, func(view routes) error {
			select {
			case updates <- result{workspace, view, nil}:
				delay = time.Second
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if ctx.Err() != nil {
			return
		}
		if !errors.Is(err, io.EOF) {
			select {
			case updates <- result{workspace, nil, err}:
			case <-ctx.Done():
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
			delay = min(2*delay, 30*time.Second)
		}
	}
}

func watchOnce(ctx context.Context, c config, workspace string, apply func(routes) error) error {
	conn, err := dialGateway(c)
	if err != nil {
		return err
	}
	defer conn.Close()
	ctx, err = authenticated(ctx, c.tokenFile)
	if err != nil {
		return err
	}
	// Gateway bounds a watch to one minute. Also bound stalled streams locally.
	ctx, cancel := context.WithTimeout(ctx, time.Minute+c.timeout)
	defer cancel()
	first := time.AfterFunc(c.timeout, cancel)
	defer first.Stop()
	stream, err := pb.NewServiceDiscoveryClient(conn).WatchServiceRoutes(ctx, &pb.WatchServiceRoutesRequest{WorkspaceScope: scope(workspace)})
	if err != nil {
		return err
	}
	for {
		msg, err := stream.Recv()
		first.Stop()
		if err != nil {
			return err
		}
		view, err := installed(msg.GetSnapshot(), workspace, c, time.Now())
		if err != nil {
			return err
		}
		if err := apply(view); err != nil {
			return err
		}
	}
}
