{{/*
SPDX-FileCopyrightText: Copyright (c) 2025-2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
Adapted from the OpenShell v0.1.14 router bootstrap for HTTP RDS and Gateway TLS.
*/}}
{{- define "openshell-service-bridge.envoy" -}}
node:
  id: bridge
  cluster: service_bridge
admin:
  address:
    socket_address:
      address: 127.0.0.1
      port_value: 9901
overload_manager:
  resource_monitors:
    - name: envoy.resource_monitors.global_downstream_max_connections
      typed_config:
        "@type": type.googleapis.com/envoy.extensions.resource_monitors.downstream_connections.v3.DownstreamConnectionsConfig
        max_active_downstream_connections: 1024
static_resources:
  listeners:
    - name: apps
      address:
        socket_address:
          address: 0.0.0.0
          port_value: 8443
      filter_chains:
        - transport_socket:
            name: envoy.transport_sockets.tls
            typed_config:
              "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.DownstreamTlsContext
              {{- if .Values.visitorCASecret }}
              require_client_certificate: true
              {{- end }}
              common_tls_context:
                alpn_protocols: [h2, http/1.1]
                tls_certificates:
                  - certificate_chain:
                      filename: /etc/apps/tls.crt
                    private_key:
                      filename: /etc/apps/tls.key
                {{- if .Values.visitorCASecret }}
                validation_context:
                  trusted_ca:
                    filename: /etc/visitors/ca.crt
                {{- end }}
          filters:
            - name: envoy.filters.network.http_connection_manager
              typed_config:
                "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
                stat_prefix: apps
                stream_idle_timeout: 300s
                normalize_path: true
                strip_any_host_port: true
                path_with_escaped_slashes_action: REJECT_REQUEST
                upgrade_configs:
                  - upgrade_type: websocket
                rds:
                  route_config_name: sandbox_services
                  config_source:
                    resource_api_version: V3
                    path_config_source:
                      path: /routes/routes.json
                http_filters:
                  {{- if and (eq .Values.routing.addressing "path") .Values.routing.rewriteRedirects }}
                  - name: envoy.filters.http.lua
                    typed_config:
                      "@type": type.googleapis.com/envoy.extensions.filters.http.lua.v3.Lua
                      default_source_code:
                        inline_string: |
                          function envoy_on_response(handle)
                            local headers = handle:headers()
                            local status = headers:get(":status")
                            if status ~= "301" and status ~= "302" and status ~= "303"
                              and status ~= "307" and status ~= "308" then return end

                            local location = headers:get("location")
                            if not location then return end
                            local metadata = handle:metadata()
                            local prefix = metadata:get("prefix")
                            if not prefix then return end

                            -- Only the configured public authority belongs to this bridge.
                            local authority, rest = location:match("^https?://([^/?#]+)(/.*)$")
                            if authority then
                              local host = metadata:get("public_host")
                              if authority:lower() ~= host and authority:lower() ~= host .. ":443" then return end
                              location = rest
                            end
                            if location:sub(1, 1) ~= "/" or location:sub(2, 2) == "/"
                              or location:find("\\\\", 1, true) then return end

                            local path = location:match("^[^?#]*")
                            if path == prefix or path:sub(1, #prefix + 1) == prefix .. "/" then return end
                            headers:replace("location", prefix .. location)
                          end
                  {{- end }}
                  - name: envoy.filters.http.router
                    typed_config:
                      "@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router
{{- if eq .Values.routing.mode "supervisor" }}
dynamic_resources:
  cds_config:
    resource_api_version: V3
    path_config_source:
      path: /routes/clusters.json
{{- else }}
  clusters:
    - name: tenant_gateway
      type: STRICT_DNS
      connect_timeout: 5s
      circuit_breakers:
        thresholds:
          - max_connections: 1024
      load_assignment:
        cluster_name: tenant_gateway
        endpoints:
          - lb_endpoints:
              - endpoint:
                  address:
                    socket_address:
                      address: {{ .Values.gateway.host | quote }}
                      port_value: {{ .Values.gateway.port }}
      transport_socket:
        name: envoy.transport_sockets.tls
        typed_config:
          "@type": type.googleapis.com/envoy.extensions.transport_sockets.tls.v3.UpstreamTlsContext
          sni: {{ .Values.gateway.serverName | quote }}
          common_tls_context:
            alpn_protocols: [http/1.1]
            validation_context:
              trusted_ca:
                filename: /etc/gateway/ca.crt
              match_typed_subject_alt_names:
                - san_type: DNS
                  matcher:
                    exact: {{ .Values.gateway.serverName | quote }}
            {{- if .Values.gateway.clientSecret }}
            tls_certificates:
              - certificate_chain:
                  filename: /etc/upstream/tls.crt
                private_key:
                  filename: /etc/upstream/tls.key
            {{- end }}
{{- end }}
{{- end -}}
