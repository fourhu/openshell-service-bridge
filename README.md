# OpenShell Service Bridge

By default, OpenShell Service Bridge gives each tenant one HTTPS hostname for all services published with `openshell service expose`. It uses OpenShell's service hostname label as the first URL path segment. You can add a service without adding a public DNS record or issuing a new public certificate.

The bridge targets **OpenShell v0.1.11** on Kubernetes. Choose one upstream per deployment. Both modes use the same image and public path format.

| `routing.mode` | Application traffic | Discovery on the Gateway |
|---|---|---|
| `gateway` (default) | Envoy → Gateway → Supervisor | Paginated `ListServices` |
| `supervisor` | Envoy → Supervisor app listener | `WatchServiceRoutes` or `GetServiceRouteSnapshot` |

Use Gateway mode with an existing Gateway ingress. Choose Supervisor mode to keep application traffic off the Gateway or reach HTTP/2 backends. The bridge never switches modes automatically.

For the optional HolmesGPT Operator endpoint, use a [dedicated checks release](#dedicated-checks-release). The Web examples below use the default `checks.enabled: false`.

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

Configure the application's external base URL to include its path prefix if it uses absolute links, redirects, cookies, or WebSockets. Applications on the same HTTPS hostname share a browser origin. Use this layout for mutually trusted web applications.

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

Each Pod runs route-sync and Envoy. Route-sync uses the OpenShell Go SDK to discover services in each configured workspace and writes route discovery service (RDS) files. Envoy terminates public HTTPS, strips the path prefix, and sets HTTP `Host` or `:authority` to the service hostname.

- **Gateway mode** uses a fixed upstream address and TLS server name. The bridge skips services with domain routing disabled, a missing Gateway URL, or an HTTP/2-only backend.
- **Supervisor mode** publishes a cluster discovery service (CDS) file with one TLS cluster per installed service. Envoy connects to the discovered Supervisor IP and app port, sends the service hostname as SNI and verifies the certificate against that hostname. The client must use HTTP/2 for HTTP/2 backends and HTTP/1.1 for WebSocket upgrades.

## Deploy on Kubernetes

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

Save the example below as `tenant.yaml`. Set `image` to a [build of this revision](#build-and-test) available to your cluster. The example uses the local build tag. Replace the hostnames, workspaces, and Secret names with your deployment values. The Gateway certificate must cover `gateway.serverName` in its DNS subject alternative names. Both containers use the same Gateway TLS port. The example assumes the Gateway requires a client certificate from Envoy.

```yaml
image: openshell-service-bridge:0.2.0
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

Watch opens one stream per workspace per replica. OpenShell v0.1.11 allows four concurrent streams per principal on each Gateway process. Include overlapping Pods during a rollout in that count. For larger deployments, set `supervisor.discovery.mode: snapshot` and choose a `discovery.interval` shorter than the remaining leases, for example `5s`. A snapshot poll fetches a complete view of one workspace, with up to four requests in flight per Pod.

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

## Dedicated checks release

Use a **separate Helm release**, namespace, internal Service FQDN, PKI and discovery identity. Never upgrade a shared Web release into this mode. The [example values](examples/checks/values.yaml) use release `checks-bridge` in `sre-bridge`, Operator namespace `sre-checks`, and one OpenShell workspace `sre`. Keep this workspace out of every Web release and its discovery grants. Verify old cached routes have disappeared.

### Trust and deployment

1. Restrict creation, replacement, service exposure and tool uploads for every approved sandbox to audited platform publishers. Discovery provides no proof of publisher ownership. **Leave the example blocked** until this control is verified. `checks.publisherVerified` records an administrator's assertion, with no live check against the publisher. Restrict edits to Helm values, ConfigMaps, Secrets, labels and Pods. Prevent injection, exec, debugging and port forwarding by untrusted users.
2. Provision the following Secrets. Use two independent, dedicated CA chains for Operator-to-Bridge mTLS. The Gateway discovery and relay identities must also be separate. Use the [upstream configuration](#1-configure-the-openshell-upstream) and limit discovery to the single selected workspace.

| Namespace | Secret and keys | Consumer and purpose |
|---|---|---|
| sre-checks | `operator-client` with `tls.crt`, `tls.key` | TLS sidecar only. Require clientAuth with **one SAN total**, the URI `spiffe://sre.internal/ns/sre-checks/sa/holmes-operator` |
| sre-checks | `bridge-ca` with `ca.crt` | Sidecar verifies the Bridge server chain and DNS SAN |
| sre-checks | `checks-auth` with `api-key` | Operator only. Provision matching authentication at each Server separately |
| sre-bridge | `checks-tls` with `tls.crt`, `tls.key` | route-sync serves serverAuth with the exact DNS SAN `checks-bridge.sre-bridge.svc.cluster.local` |
| sre-bridge | `operator-ca` with `ca.crt` | route-sync verifies Operator clients |
| sre-bridge | `gateway-ca`, `discovery-client`, `gateway-relay` | As in the credential table above. Only route-sync gets the discovery key. Only Envoy gets the mandatory Gateway relay key in Gateway mode |

3. Build this revision with a unique image tag, make it available on the nodes, and set `image` accordingly. Review [ingress.yaml](examples/checks/ingress.yaml) and apply it before opening the Service. It admits TCP 8443 only from selected Operator Pods if the CNI enforces it and no other policy adds access. Restrict egress to DNS and necessary API, discovery and data endpoints. Block direct Gateway, Supervisor, application and tunnel access independently. The chart creates no cluster-wide controls.
4. Copy the values to a private deployment file, adjust endpoints, names and approved templates, and set `checks.publisherVerified: true` only after step 1. In Supervisor mode set `routing.mode: supervisor`, `supervisor.serviceDomain` and `supervisor.caSecret`. The Gateway still supplies discovery. Supervisor uses TLS with service SNI and DNS verification and receives no Gateway relay certificate. Restrict the listener to the Bridge at the network layer.

```sh
helm template checks-bridge ./charts/openshell-service-bridge -n sre-bridge -f approved-checks.yaml
helm install checks-bridge ./charts/openshell-service-bridge -n sre-bridge -f approved-checks.yaml
kubectl -n sre-bridge rollout status deployment/checks-bridge
kubectl -n sre-checks create configmap operator-tls --from-file=envoy.yaml=examples/checks/operator-envoy.yaml
```

5. Merge [operator-pod.yaml](examples/checks/operator-pod.yaml) into the reviewed HolmesGPT 0.50.0 Operator Pod template. Preserve the controller command, required RBAC, CRDs and service account projection. Replace existing API variables and keep application authentication enabled. The [sidecar](examples/checks/operator-envoy.yaml) listens only on `127.0.0.1:18081`, uses the fixed Service address and SNI, and shares no key with the controller. Keep the host and namespace consistent in all files. The whole Operator Pod is trusted. Enforce cluster-wide admission for CR writers, allowed templates, targets, and scheduled child ownership including parent UID. The shared Operator certificate cannot establish those identities.
6. Test denials first, then submit a single approved check. Verify each replica's RDS/CDS version, the upstream Host, application authentication and target-specific results before enabling schedules. For removal, pause scheduling and new submissions, drain active work, withdraw the publication and verify rejection on every replica. Block ingress first for emergency revocation. Roll all affected Pods on TLS or policy changes, using overlapping CA bundles during rotation. Secret updates alone do not terminate established sessions.

### Request and routing contract

The Operator sends HTTP/1.1 to `http://127.0.0.1:18081/api/checks/execute`. The sidecar sets the exact Bridge Host and connects over mTLS to ClusterIP 443 → 8443. Only `POST` with the literal path, `Content-Type: application/json`, a positive Content-Length and at most 65,536 bytes is accepted. Query strings, path variants, upgrades, encoded or chunked bodies and ambiguous control headers are rejected. Example body for the supplied scheduled template follows.

```json
{
  "name": "sre-checks/cluster-d--daily-health-20261229-020000-a1b2c3",
  "namespace": "sre-checks",
  "query": "Check payments availability over the last hour. Report missing evidence.",
  "timeout": 180,
  "mode": "monitor",
  "destinations": []
}
```

- The JSON object must have these exact, unique fields. A template with `model` also requires the matching string. The namespace must match both the name and policy. The full CR label is limited to 63 characters. Sandbox and task are lowercase DNS labels separated by a single `--`. The sandbox is the actual discovery name. `checks.targets.<sandbox>.<task>` pins the query and optional model. `scheduled: false` accepts the exact task, e.g. `cluster-d--smoke`. `scheduled: true` requires the UTC date/time and six lowercase hex digits shown above. Syntax checking establishes neither freshness nor parentage. Only monitor mode, empty destinations and integer timeouts from 1 through 180 seconds are allowed.
- In this mode **route-sync terminates mTLS** and verifies the exact SNI, CA, clientAuth and complete SAN extension before HTTP. It checks the body and live discovery view before constructing a fresh request over a Pod-private Unix socket. The original body, JSON type and optional `X-API-Key` pass through. Callers cannot set the internal authority or inject forwarding, retry or authorization headers. Keep the application Key check at each Server. A shared Key increases exposure across targets. Never log bodies, keys or request headers.
- For OpenShell 0.1.14 Gateway routing, enable both `enable_gateway_service_routing` and `enable_gateway_service_auth` in `[openshell.gateway]` and grant the relay identity workspace access. [Gateway application authentication](https://github.com/ai-openshell/openshell/blob/v0.1.14/docs/how-it-works/gateways/authentication.mdx#sandbox-service-requests) requires a matching Origin for mTLS POST requests. After authorization, route-sync sets `Origin: https://<discovered hostname>` to match the rewritten Host. The internal transport port is separate. Caller-supplied Origin is discarded. Supervisor checks receive no Origin.
- Envoy has no external application listener in this mode. Its first route lookup uses a private authority derived from workspace, sandbox, named service, discovered hostname and upstream cluster identity. Only approved endpoints enter RDS and Supervisor CDS. Envoy preserves the path, sets Host to the discovered hostname (including hashed labels), and retains the selected upstream TLS mode. Empty sets, withdrawn leases, conflicting publications, unknown targets and stale configurations have no Web or default fallback. A duplicate endpoint withdraws the checks workspace immediately. Requests already admitted may finish.
- TLS failures stop the handshake. HTTP validation failures return 4xx, missing live discovery can return 503, and upstream redirects are blocked with 502. Allow 210 seconds for the Envoy route, 240 for the sidecar and 300 for the Operator client. The proxies configure no retries. Operator retries may repeat work. Deduplication, per-user authorization, rate limits and proof of network isolation remain external responsibilities.

## Access control

OpenShell checks the publisher's identity when they expose a service. A browser visiting the resulting URL makes a separate application request. The bridge leaves user login and workspace access checks to the application or an existing access proxy. [OpenShell application authentication](https://github.com/ai-openshell/openshell/blob/v0.1.11/docs/how-it-works/sandboxes/overview.mdx#L692-L703)

If your existing entry point requires visitor certificates, configure `visitorCASecret` and enforce equivalent controls on any other reachable application entry points. The client certificate Envoy presents to the Gateway identifies the proxy. For applications that validate their own bearer tokens, publish the service with `--authorization-mode bearer-passthrough`.

## Route lifecycle

- **Discovery.** Each replica independently watches up to four workspaces or polls 1–64. The default polling interval is 10 seconds, with an 8-second deadline for all pages of a workspace. A complete empty result removes that workspace's routes. The default limit of 4,096 applies to the combined routes and to the records read in a single workspace.
- **Supervisor leases.** Each stream starts with a complete view. The bridge reconnects when the bounded watch ends. Each route expires at the earlier of its own `expires_at` or the workspace staleness limit, even with a stalled stream. A renewal alone does not reload Envoy. A new installation gets a new connection pool.
- **Failures.** A transient failure, interrupted page sequence, or repeated page token preserves the last complete result. Retries back off from 1 to 30 seconds. The bridge withdraws stale routes after `discovery.maxStale` (2 minutes by default). Set it higher than the polling interval plus the request timeout. Access denial, a missing workspace, invalid hostnames, cross-workspace records, or exceeding the route limit withdraws the affected workspace immediately.
- **Readiness.** Each workspace must first return a complete result or a definitive error. At least one workspace must have a valid result, and Envoy must have loaded the current RDS version and the expected set of active Supervisor clusters. Readiness does not check application health. Envoy's admin listener binds to loopback.
- **Updates.** The bridge replaces each configuration file only when its contents change. During a cluster change an in-flight request may briefly receive 503 until both files load. Removing a route blocks new requests. Existing WebSockets and long-lived streams remain subject to endpoint behavior and idle timeouts.
- **Credential rotation.** The sync process rereads the token on each poll or new watch and loads the CA, certificate, and key on each new connection. It reads the certificate and key from the same Kubernetes Secret generation. Polling connections rotate after one minute. When Envoy's static TLS files change, run `kubectl -n openshell rollout restart deployment/service-bridge`.

## Build and test

### GitHub Actions

The [GitHub Actions workflow](.github/workflows/image.yml) runs on every branch push and pull request. The first job checks Go formatting, module metadata, vet, race tests and Helm. Once it passes, the image job builds Linux amd64 and arm64 archives and runs both routing modes with the packaged Envoy binary.

Every successful push to `main`, including a merged pull request, publishes the multi-platform tag `joe4hu/openshell-service-bridge:dev-<first 12 characters of the commit SHA>` to Docker Hub. Set the repository secrets `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` for publishing. Pull requests and pushes to other branches build the same archives and skip publishing. Manual runs only publish when you select **publish** on `main`.

Download and extract the workflow artifact within seven days. Load the archive for your platform with `docker load -i bridge-amd64.tar` or `docker load -i bridge-arm64.tar`.

### Local builds

Install Go 1.26.12 or later, Helm 3, Make, and Docker with BuildKit. The integration test also needs a local `envoy` executable and free ports 8081, 8443, 9901 and 18081.

```sh
make test
make integration
make image IMAGE=openshell-service-bridge:0.2.0
```

The integration test uses the Helm bootstrap, a real Envoy process, and mock TLS Gateway and Supervisor listeners on loopback. It exercises pagination, watch reconnects, snapshots, lease expiry, endpoint replacement, TLS, HTTP/1.1, HTTP/2, readiness and route withdrawal. The checks tests also run the Operator sidecar with ephemeral certificates, synthetic Operator payloads and two targets in Gateway and Supervisor snapshot modes. They exercise mTLS denials, hashed hosts, task policy, response handling, conflicts and removal. They do not run Kubernetes or the Operator controller.

Run `make binaries` before invoking `docker build` directly. It cross-compiles static Linux binaries for amd64 and arm64. BuildKit selects the binary using `TARGETARCH`. To deploy a local build, push it to a registry the cluster can reach or preload it on the nodes, then set the chart's `image` value to the full image reference.

## Upstream implementation

The bridge adapts workspace snapshots, discovery retries, readiness, credential rotation, and connection limits from [OpenShell v0.1.14 service-router-envoy](https://github.com/ai-openshell/openshell/tree/7cccb5afd881b06427c0aa0f053f8e429befd348/crates/openshell-service-router-envoy). The upstream module selects a Supervisor using TLS SNI. This bridge selects the service by HTTP path and publishes file-based RDS and CDS updates from the OpenShell v0.1.11 APIs.

The image follows the [upstream Dockerfile](https://github.com/ai-openshell/openshell/blob/v0.1.14/deploy/docker/Dockerfile.service-router-envoy) for prebuilt binaries, a pinned Envoy digest, and a non-root entry point. See [NOTICE](NOTICE) for attribution.
