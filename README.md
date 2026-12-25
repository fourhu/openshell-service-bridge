# OpenShell Service Bridge

By default, OpenShell Service Bridge gives each tenant one HTTPS hostname for all services published with `openshell service expose`. It uses OpenShell's service hostname label as the first URL path segment. You can add a service without adding a public DNS record or issuing a new public certificate.

The bridge targets **OpenShell v0.1.11** on Kubernetes. Choose one upstream per deployment. Both modes use the same image and support path or subdomain addressing.

| `routing.mode` | Application traffic | Discovery on the Gateway |
|---|---|---|
| `gateway` (default) | Envoy → Gateway → Supervisor | Paginated `ListServices` |
| `supervisor` | Envoy → Supervisor app listener | `WatchServiceRoutes` or `GetServiceRouteSnapshot` |

Use Gateway mode with an existing Gateway ingress. Choose Supervisor mode to keep application traffic off the Gateway or reach HTTP/2 backends. The bridge never switches modes automatically.

## Publish a service

With the bridge deployed, expose a web server listening on port 8080 in the `sandbox1` sandbox.

```sh
openshell service expose sandbox1 8080 web --workspace dev
```

With OpenShell's default naming policy, open `https://apps.example.com/dev--sandbox1--web/` after the bridge syncs. The CLI still prints the native OpenShell URL.

To generate links, use the first DNS label from `ListServices.gateway_url` in Gateway mode or `DiscoveredServiceRoute.hostname` in Supervisor mode. Keep it unchanged, including hashed labels.

| Service hostname | Bridge path |
|---|---|
| `dev--sandbox1.apps.internal` | `/dev--sandbox1/` |
| `dev--sandbox1--web.apps.internal` | `/dev--sandbox1--web/` |
| `b7n4q2km5w3ty6xz.apps.internal` | `/b7n4q2km5w3ty6xz/` |

| Request path | Destination |
|---|---|
| `/dev--sandbox1--web/api?q=1` | `/api?q=1` on the named service `web` |
| `/dev--sandbox1/web/index.html` | `/web/index.html` on the default service, if published |
| `/dev--sandbox1--missing/` | HTTP 404, even when a default service exists |

Keep the trailing slash on the service prefix. When upgrading from the previous path layout, regenerate links and update application base URLs. The bridge returns 404 for the old nested routes. To publish the default service, omit the service name in the command.

```sh
openshell service expose sandbox1 8080 --workspace dev
```

### Redirects on one hostname

Path mode works on a single HTTPS hostname and port 443. Route-sync derives every prefix from discovery. No per-service route entries or wildcard DNS are required. Both Gateway and Supervisor modes pass the selected prefix in `X-Forwarded-Prefix`, replacing any client-supplied value.

For a request to `https://apps.example.com/dev--sandbox1--web/`, the app receives `/` and `X-Forwarded-Prefix: /dev--sandbox1--web`. When it responds with `302 Location: /login?next=%2F`, Envoy sends `Location: /dev--sandbox1--web/login?next=%2F`. The next request reaches the same app at `/login?next=%2F`.

The response filter covers 301, 302, 303, 307 and 308. It accepts root-relative locations and absolute HTTP(S) locations with the configured public hostname and no explicit port or port 443. It preserves the status, query string and fragment. Already-prefixed paths, relative links, network-path references such as `//id.example.com/`, and external hosts pass through unchanged. Set `routing.rewriteRedirects: false` if a shared login endpoint intentionally lives at the public root.

### Dynamic applications

Path mode applies the same [Envoy response filter](charts/openshell-service-bridge/files/path.lua) to existing and newly discovered services. Helm installs the filter once. It needs no list of application names, per-service rules or application profiles. For each response the filter takes the prefix from the matched route and evaluates headers and content independently.

- **Cookies.** Each explicit `Set-Cookie` path such as `Path=/` or `Path=/api` becomes `Path=/<label>/` or `Path=/<label>/api`. The filter preserves other attributes, existing mount prefixes, omitted paths and `__Host-` cookies. The latter must stay at `Path=/` and can collide on a shared host. Old root cookies can also survive an upgrade.
- **HTML.** On eligible GET responses, Envoy prefixes literal root-relative `href`, `src`, `action`, `formaction` and `poster` attributes. This includes `<base href="/">`. Relative links, external URLs, comments and script bodies are left intact. The filter uses a conservative scanner, not a browser HTML parser.
- **Limits.** The filter asks for identity encoding on HTML navigations where allowed and handles uncompressed HTTP 200 `text/html` responses in UTF-8, ASCII or without a declared charset. It skips attachments, ranges, declared trailers, signed or digest-bearing responses and `Cache-Control: no-transform`. JSON, SSE and WebSocket traffic is never buffered for HTML rewriting. HTML processing buffers up to 256 KiB or 1,024 nonempty chunks and allows 4,096 insertions. On overflow the original body passes through. Buffering can delay the first HTML bytes. The filter removes stale length and cache validators before buffering, including for chunked pages that later exceed the limit.
- **Browser code.** The filter does not rewrite JavaScript, CSS, `srcset`, service workers or WebSocket URLs. A script can still request `/api/web-auth` without the service prefix. The bridge never infers a sandbox from a cookie, Referer or previous request. Use the forwarded prefix or a native base path for these requests. Cookie paths do not isolate applications sharing an origin.

See [application compatibility checks](docs/path-compatibility.md) for browser results with Pi Web, Jupyter Server and Grafana.

## How routing works

```mermaid
flowchart TB
    CLI["OpenShell CLI"] -->|"Publish or delete a service"| G["Tenant Gateway"]
    subgraph P["Service Bridge Pod"]
        R["route-sync"] -->|"Atomic file updates"| F["RDS and optional CDS on emptyDir"]
        F -->|"Route updates"| E["Envoy"]
    end
    R -.->|"ListServices or ServiceDiscovery over gRPC"| G
    U["Browser"] -->|"HTTPS request"| E
    E -->|"Gateway mode"| G
    G -->|"Relay"| S["Supervisor"]
    E -->|"Supervisor mode, TLS with service SNI"| S
    S --> A["Sandbox application"]
```

Each Pod runs route-sync and Envoy. Route-sync uses the OpenShell Go SDK to discover services in each configured workspace and writes route discovery service (RDS) files. Envoy terminates public HTTPS, strips the service prefix in path mode, and sets HTTP `Host` or `:authority` to the service hostname.

- **Gateway mode** uses a fixed upstream address and TLS server name. The bridge skips services with domain routing disabled, a missing Gateway URL, or an HTTP/2-only backend.
- **Supervisor mode** publishes a cluster discovery service (CDS) file with one TLS cluster per installed service. Envoy connects to the discovered Supervisor IP and app port, sends the service hostname as SNI and verifies the certificate against that hostname. The client must use HTTP/2 for HTTP/2 backends and HTTP/1.1 for WebSocket upgrades.

## Deploy on Kubernetes

**Before installing or upgrading to chart 0.3**, allow your entry point in `networkPolicy.allowedFrom`. The default policy grants no inbound Pod traffic. On a cluster enforcing NetworkPolicy, installing with an empty list can leave the Deployment Ready while clients cannot reach it. Review [access control](#access-control) and [rollout capacity](#replicas-and-rollouts) before switching traffic.

### 1. Configure the OpenShell upstream

#### Gateway mode

Enable TLS on the Gateway and set the following values in the **OpenShell Gateway** chart. Check an existing service's `gateway_url` to identify the service domain suffix. For example, `https://dev--sandbox1--web.apps.internal:8080/` uses `apps.internal`. [OpenShell v0.1.11 service routing](https://github.com/ai-openshell/openshell/blob/v0.1.11/docs/how-it-works/gateways/configuration.mdx#L620-L665)

```yaml
gatewayConfig:
  openshell.gateway:
    enable_gateway_service_routing: true
```

#### Supervisor mode

Enable the [Supervisor app listener](https://github.com/ai-openshell/openshell/blob/v0.1.11/docs/how-it-works/gateways/configuration.mdx#L2354-L2488) in OpenShell. Gateway service routing is optional for this path.

```toml
[openshell.supervisor.app_listener]
enabled = true
port = 9443
base_url = "https://services.internal"

[openshell.drivers.kubernetes.sandbox_runtime.app_listener]
tls_secret_name = "openshell-app-tls"
```

Install the `openshell-app-tls` TLS Secret for `*.services.internal` in each Supervisor namespace. Keep its private key there. Allow the bridge to reach the listener port through NetworkPolicy. Upgrade the Gateway, driver and Supervisors together and replace older dedicated sandbox Pods. Keep clocks synchronized for lease expiry.

### 2. Configure credentials

Create the following Secrets in the bridge namespace. Grant the discovery identity permission to call the selected discovery RPC in each configured workspace. All three RPCs require the `sandbox:read` scope and at least the workspace user role. [ListServices authorization](https://github.com/ai-openshell/openshell/blob/v0.1.11/proto/openshell.proto#L261-L267)

| Helm value | Secret keys | Purpose |
|---|---|---|
| `tlsSecret` | `tls.crt`, `tls.key` | Serve HTTPS for the public application hostname |
| `gateway.caSecret` | `ca.crt` | Verify the Gateway for discovery and Gateway relay |
| `discovery.clientSecret` | `tls.crt`, `tls.key` | Authenticate route-sync to the Gateway with a client certificate |
| `discovery.tokenSecret` | `token` | Authenticate route-sync with a raw bearer token, without the `Bearer ` prefix |
| `gateway.clientSecret` | `tls.crt`, `tls.key` | Authenticate Envoy to the Gateway when it requires a client certificate |
| `supervisor.caSecret` | `ca.crt` | Verify Supervisor app certificates in direct mode |
| `visitorCASecret` | `ca.crt` | Require visitors to present a client certificate signed by a trusted CA |

Provide a discovery certificate, a token, or both. For token-only discovery, set `discovery.clientSecret: ""` and specify `discovery.tokenSecret`. Only route-sync mounts discovery credentials.

### 3. Install the bridge

Save the example below as `tenant.yaml`. Use the [Helm chart](charts/openshell-service-bridge/README.md) and image from the same build. The source chart uses the local build tag. Set `image.repository` and `image.tag` if your cluster pulls from another registry. Replace the example peer labels with your access proxy's namespace and Pod labels. Replace the hostnames, workspaces, and Secret names with your deployment values. The Gateway certificate must cover `gateway.serverName` in its DNS subject alternative names. Both containers use the same Gateway TLS port. The example assumes the Gateway requires a client certificate from Envoy.

```yaml
replicaCount: 1
networkPolicy:
  allowedFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: edge
      podSelector:
        matchLabels:
          app: access-proxy
publicHost: apps.example.com
workspaces: [dev, prod]
tlsSecret: apps-tls
gateway:
  host: openshell-gateway.default.svc.cluster.local
  port: 8080
  serverName: gateway.example.com
  serviceDomain: apps.internal
  caSecret: gateway-ca
  clientSecret: gateway-client
discovery:
  clientSecret: discovery-client
```

For direct routing, add the following to `tenant.yaml`. Set the domain to the host from the listener's `base_url`. Keep the Gateway connection and discovery credentials. Envoy ignores `gateway.clientSecret` and `gateway.serviceDomain` in this mode.

```yaml
routing:
  mode: supervisor
supervisor:
  serviceDomain: services.internal
  caSecret: supervisor-app-ca
  discovery:
    mode: watch
```

The example uses two workspaces. With one replica and one surge Pod, it uses all four available watches during an upgrade. Before scaling, check [replicas and rollouts](#replicas-and-rollouts).

Run these commands from the repository root.

```sh
helm upgrade --install service-bridge ./charts/openshell-service-bridge -n openshell -f tenant.yaml
kubectl -n openshell rollout status deployment/service-bridge
kubectl -n openshell logs deployment/service-bridge -c route-sync
```

Route the application hostname through your existing TCP or TLS passthrough entry point to port 443 of the `service-bridge` ClusterIP Service. Keep the CLI's DNS entry pointed at the Gateway.

### 4. Verify a route

To test before configuring DNS, forward the Service to a local port.

```sh
kubectl -n openshell port-forward svc/service-bridge 18443:443
```

In another terminal, request the published service. This example assumes the client trusts the CA that issued the public certificate.

```sh
curl --resolve apps.example.com:18443:127.0.0.1 https://apps.example.com:18443/dev--sandbox1--web/
```

## Access control

OpenShell checks the publisher's identity when they expose a service. A browser visiting the resulting URL makes a separate application request. The bridge leaves user login and workspace access checks to the application or an existing access proxy. [OpenShell application authentication](https://github.com/ai-openshell/openshell/blob/v0.1.11/docs/how-it-works/sandboxes/overview.mdx#L692-L703)

If your existing entry point requires visitor certificates, configure `visitorCASecret` and enforce equivalent controls on any other reachable application entry points. The client certificate Envoy presents to the Gateway identifies the proxy. For applications that validate their own bearer tokens, publish the service with `--authorization-mode bearer-passthrough`.

The default ClusterIP limits exposure to cluster networking. Any client that can reach Envoy and pass its TLS checks can request every published route served by that release. Use an authenticated access proxy or application-level authorization for per-user and per-service decisions. Visitor mTLS verifies that the caller has a certificate from the configured CA. It grants no workspace-specific permissions.

Chart 0.3 creates an ingress NetworkPolicy by default. `networkPolicy.allowedFrom` grants TCP 8443 only. `networkPolicy.metricsFrom` independently grants the Pod status port 8081. Put namespace and Pod selectors in the same peer to require both. The CNI must enforce [Kubernetes NetworkPolicy](https://kubernetes.io/docs/concepts/services-networking/network-policies/). Policies are additive, so check other policies selecting these Pods. Node-originated traffic, port forwarding and some load balancer paths may behave differently. Verify from an allowed Pod and an unrelated Pod. Disable the chart policy only if equivalent controls are already deployed.

### Browser isolation

Path prefixes share the same [browser origin](https://developer.mozilla.org/en-US/docs/Web/Security/Same-origin_policy). Use path mode only for mutually trusted applications. To separate origins, set `routing.addressing: subdomain` in either upstream mode. For `publicHost: apps.example.com`, configure wildcard DNS and a certificate covering `*.apps.example.com`. Open `https://dev--sandbox1--web.apps.example.com/api` to reach `/api`. Only exact discovered hostnames route. The base host and unknown hosts return 404. Use host-only cookies, restrict CORS and retain CSRF protection. Sibling subdomains can still be same-site. If wildcard DNS is unavailable, use separate releases on distinct hosts for separate workspace trust groups.

## Replicas and rollouts

Each Pod independently discovers all configured workspaces, stores local RDS and CDS in an emptyDir and checks its own Envoy. Kubernetes sends new connections to Ready Pods. There is no shared cache or leader. A publish, withdrawal or failover can produce different answers on two replicas until their views converge. A stale view may last up to `discovery.maxStale` during outages, bounded by individual Supervisor leases. Readiness reflects local configuration, not agreement across replicas.

| Discovery | Capacity planning |
| --- | --- |
| Gateway | Polls every workspace on every replica. Multiply replicas by workspaces and pages per poll to estimate RPCs per cycle. |
| Supervisor Watch | One stream per workspace per Pod. The chart rejects `(replicaCount + rollingUpdate.maxSurge) × workspace count > 4`. The legacy `replicas` value takes precedence when present. |
| Supervisor Snapshot | Polls one complete view per workspace. Each Pod uses at most `max(1, floor(4 / (replicas + maxSurge)))` concurrent RPCs. Set `discovery.interval` below the remaining lease time, for example `5s`. |

[OpenShell v0.1.11 discovery limits](https://github.com/ai-openshell/openshell/blob/v0.1.11/docs/how-it-works/gateways/configuration.mdx#L2462-L2482) apply per Gateway process. Watch limits are 4 per principal, 16 per workspace and 32 total. Snapshot RPC limits are 4 per principal, 8 per workspace and 16 total. The chart assumes one identity and one Gateway process. It cannot account for other releases, terminating Pods, residual streams, previous rollout settings or manual scaling. Leave headroom. More than four concurrent polling Pods can still encounter throttling. Polls start at a random offset of up to one second. Subsequent poll and retry delays vary from 90% to 100% of their nominal values.

Two replicas watching two workspaces need four streams normally and six during the default rollout. Use Snapshot, or set `rollingUpdate.maxSurge: 0` and `rollingUpdate.maxUnavailable: 1` if you can temporarily lose one replica. The latter can interrupt a single-replica deployment. No automatic discovery or upstream fallback occurs.

Pods prefer different nodes. With two or more replicas the default PodDisruptionBudget keeps one available during voluntary evictions. The Deployment controls rolling upgrades separately. During normal termination an Envoy preStop hook initiates [graceful draining](https://www.envoyproxy.io/docs/envoy/latest/operations/admin#post--drain_listeners) over loopback and waits `drainSeconds` (20 by default). Kubernetes allows an additional five seconds. Existing WebSocket, SSE and HTTP/2 connections cannot migrate to a new Pod. Clients must reconnect after a timeout, node loss or forced termination.

## Troubleshoot missing services

A Gateway route requires domain routing, a valid `gateway_url` and a compatible backend. A skipped service has no route, so an otherwise unmatched request returns 404. Route-sync logs a warning with an example when a new skip reason appears. Check `GET /metrics` on each Gateway-mode Pod at port 8081. The gauge `openshell_service_bridge_skipped_services` reports `http2_only`, `domain_disabled` and `missing_gateway_url` for the last complete lists. Failed pages do not reset it. Counts are per replica, so avoid summing identical views.

For an HTTP/2-only backend select Supervisor mode and use an HTTP/2 client over TLS. Keep HTTP/2 on any intermediate proxy. An HTTP/1.1 request can receive HTTP 505 from the Supervisor. WebSocket upgrades use HTTP/1.1.

## Route lifecycle

- **Discovery.** Each replica polls 1–64 workspaces or uses Watch within the rollout budget. The default polling interval is 10 seconds, with an 8-second deadline for all pages of a workspace. A complete empty result removes that workspace's routes. The default limit of 4,096 applies to the combined routes and to the records read in a single workspace.
- **Supervisor leases.** Each stream starts with a complete view. The bridge reconnects when the bounded watch ends. Each route expires at the earlier of its own `expires_at` or the workspace staleness limit, even with a stalled stream. A renewal alone does not reload Envoy. A new installation gets a new connection pool.
- **Failures.** A transient failure, interrupted page sequence, or repeated page token preserves the last complete result. Retries back off from 1 to 30 seconds. The bridge withdraws stale routes after `discovery.maxStale` (2 minutes by default). Set it higher than the polling interval plus the request timeout. Access denial, a missing workspace, invalid hostnames, cross-workspace records, or exceeding the route limit withdraws the affected workspace immediately.
- **Readiness.** Each workspace must first return a complete result or a definitive error. At least one workspace must have a valid result, and Envoy must have loaded the current RDS version and the expected set of active Supervisor clusters. Readiness does not check application health. Envoy's admin listener binds to loopback.
- **Updates.** The bridge replaces each configuration file only when its contents change. During a cluster change an in-flight request may briefly receive 503 until both files load. Removing a route blocks new requests. Existing WebSockets and long-lived streams remain subject to endpoint behavior and idle timeouts.
- **Credential rotation.** The sync process rereads the token on each poll or new watch and loads the CA, certificate, and key on each new connection. It reads the certificate and key from the same Kubernetes Secret generation. Polling connections rotate after one minute. When Envoy's static TLS files change, run `kubectl -n openshell rollout restart deployment/service-bridge`.

## Build and test

### GitHub Actions

The [GitHub Actions workflow](.github/workflows/image.yml) runs on every branch push and pull request. The first job checks Go formatting, module metadata, vet, race tests and Helm. Once it passes, the image job builds Linux amd64 and arm64 archives and runs both routing modes with the packaged Envoy binary.

Every successful push to `main`, including a merged pull request, publishes the multi-platform tag `joe4hu/openshell-service-bridge:dev-<first 12 characters of the commit SHA>` to Docker Hub. Set the repository secrets `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` for publishing. Pull requests and pushes to other branches build the same archives and skip publishing. Manual runs only publish when you select **publish** on `main`.

Download and extract the workflow artifact within seven days. It includes a chart package with `appVersion` pinned to the same image tag. For branch builds, preload the image onto the cluster nodes or push it to your own registry and override the repository. Load the archive for your platform with `docker load -i bridge-amd64.tar` or `docker load -i bridge-arm64.tar`.

### Local builds

Install Go 1.26.12 or later, Helm 3, [yq 4](https://github.com/mikefarah/yq), Bash, Make, and Docker with BuildKit. The integration test also needs a local `envoy` executable and free ports 8081, 8443, and 9901.

```sh
make test
make integration
make image
```

The integration test uses the Helm bootstrap, a real Envoy process, and mock TLS Gateway and Supervisor listeners on loopback. It exercises pagination, watch reconnects, snapshots, lease expiry, endpoint replacement, TLS, HTTP/1.1, HTTP/2, host isolation, readiness, draining and route withdrawal.

Run `make binaries` before invoking `docker build` directly. It cross-compiles static Linux binaries for amd64 and arm64. BuildKit selects the binary using `TARGETARCH`. To deploy a local build, push it to a registry the cluster can reach or preload it on the nodes, then set `image.repository` and `image.tag` to match your build.

## Upstream implementation

The bridge adapts workspace snapshots, discovery retries, readiness, credential rotation, and connection limits from [OpenShell v0.1.14 service-router-envoy](https://github.com/ai-openshell/openshell/tree/7cccb5afd881b06427c0aa0f053f8e429befd348/crates/openshell-service-router-envoy). The upstream module selects a Supervisor using TLS SNI. This bridge selects the service by HTTP path and publishes file-based RDS and CDS updates from the OpenShell v0.1.11 APIs.

The image follows the [upstream Dockerfile](https://github.com/ai-openshell/openshell/blob/v0.1.14/deploy/docker/Dockerfile.service-router-envoy) for prebuilt binaries, a pinned Envoy digest, and a non-root entry point. See [NOTICE](NOTICE) for attribution.
