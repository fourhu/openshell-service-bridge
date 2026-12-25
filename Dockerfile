# SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
# SPDX-License-Identifier: Apache-2.0
# Adapted from OpenShell v0.1.14 Dockerfile.service-router-envoy.
# Build a standalone Go reconciler instead of an ABI-coupled network module.
ARG ENVOY_IMAGE=envoyproxy/envoy:v1.40.2@sha256:8de97e654644827d62afdbf7e1d3dc9fee01a8690d410dd1c63a30dc6b6cecbb
FROM ${ENVOY_IMAGE} AS service-bridge
ARG TARGETARCH
COPY .build/prebuilt-binaries/${TARGETARCH}/route-sync /usr/local/bin/route-sync
COPY LICENSE NOTICE /usr/share/doc/openshell-service-bridge/
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/envoy"]
