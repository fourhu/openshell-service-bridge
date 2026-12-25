// SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0
// Adapted from OpenShell service-router-envoy v0.1.14 cache.rs and discovery.rs.
// Replace scoped ListServices views and expire them locally for HTTP RDS.

package main

import (
	"log/slog"
	"maps"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type result struct {
	workspace string
	services  routes
	err       error
}

type workspaceState struct {
	services routes
	expires  time.Time
}

// Presence means a workspace has returned a valid snapshot or a definitive
// failure. A zero deadline records the latter without retaining any routes.
type registry map[string]workspaceState

func definitive(code codes.Code) bool {
	switch code {
	case codes.NotFound, codes.PermissionDenied, codes.Unauthenticated, codes.InvalidArgument, codes.FailedPrecondition, codes.DataLoss:
		return true
	}
	return false
}

func (r registry) validate(change result, limit int) error {
	hosts := make(map[string]bool)
	for workspace, state := range r {
		if workspace == change.workspace {
			continue
		}
		for _, host := range state.services {
			hosts[host] = true
		}
	}
	if len(hosts)+len(change.services) > limit {
		return status.Error(codes.DataLoss, "combined route limit exceeded")
	}
	for _, host := range change.services {
		if hosts[host] {
			return status.Error(codes.DataLoss, "duplicate service hostname")
		}
		hosts[host] = true
	}
	return nil
}

func (r registry) update(change result, now time.Time, maxStale time.Duration, limit int) {
	if change.err == nil {
		change.err = r.validate(change, limit)
	}
	if change.err == nil {
		r[change.workspace] = workspaceState{change.services, now.Add(maxStale)}
		return
	}
	code := status.Code(change.err)
	if definitive(code) {
		r[change.workspace] = workspaceState{}
	}
	slog.Warn("workspace sync failed", "workspace", change.workspace, "status", code, "withdrawn", definitive(code))
}

// Only the publisher owns the registry. Expiry runs even while RPCs are stalled.
func (r registry) current(now time.Time) (routes, time.Time) {
	active := routes{}
	var next time.Time
	for ws, state := range r {
		if state.expires.IsZero() {
			continue
		}
		if !now.Before(state.expires) {
			r[ws] = workspaceState{}
			slog.Warn("withdrawing expired routes", "workspace", ws)
			continue
		}
		if next.IsZero() || state.expires.Before(next) {
			next = state.expires
		}
		maps.Copy(active, state.services)
	}
	return active, next
}

func (r registry) ready(expected int) bool {
	if len(r) != expected {
		return false
	}
	for _, state := range r {
		if !state.expires.IsZero() {
			return true
		}
	}
	return false
}
