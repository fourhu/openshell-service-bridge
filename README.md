# OpenShell Service Bridge

OpenShell Service Bridge gives each tenant one HTTPS hostname for all services published with `openshell service expose`. It uses the Gateway's service hostname label as the first URL path segment. You can add a service without adding a public DNS record or issuing a new public certificate.

The bridge targets **OpenShell v0.1.11** on Kubernetes and forwards application traffic through the existing OpenShell Gateway.

## Publish a service

With the bridge deployed, expose a web server listening on port 8080 in the `sandbox1` sandbox.

```sh
openshell service expose sandbox1 8080 web --workspace dev
```

With OpenShell's default naming policy, open `https://apps.example.com/dev--sandbox1--web/` after the bridge syncs. The CLI still prints the native OpenShell URL.

To generate links, read `gateway_url` from `ListServices`. Take the DNS label before the configured `gateway.serviceDomain` and use it unchanged under the public hostname. This also works when the Gateway uses hashed names.

| Gateway hostname | Bridge path |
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
        R["route-sync"] -->|"Atomic replacement"| F["RDS file on emptyDir"]
        F -->|"Route updates"| E["Envoy"]
    end
    R -.->|"ListServices over gRPC"| G
    U["Browser"] -->|"HTTPS request"| E
    E -->|"TLS with rewritten Host and path"| G
    G -->|"Relay"| S["Supervisor"]
    S --> A["Sandbox application"]
```

Each Pod runs two containers from the same image.

- **route-sync** uses the official OpenShell Go SDK's protobuf client to fetch every page of `ListServices` for each configured workspace. It takes the hostname from `gateway_url`, including hashed hostnames. It skips services with domain routing disabled, a missing Gateway URL, or an HTTP/2-only backend.
- **Envoy** terminates TLS, matches the request path, strips the service prefix, and sets the HTTP `Host` header to the service hostname. Helm fixes the upstream address, port, and TLS identity. Cluster DNS only needs to resolve the Gateway Service.

## Deploy on Kubernetes

### 1. Enable Gateway service routing

Enable TLS on the Gateway and set the following values in the **OpenShell Gateway** chart. Check an existing service's `gateway_url` to identify the service domain suffix. For example, `https://dev--sandbox1--web.apps.internal:8080/` uses `apps.internal`. [OpenShell v0.1.11 service routing](https://github.com/ai-openshell/openshell/blob/v0.1.11/docs/how-it-works/gateways/configuration.mdx#L620-L665)

```yaml
gatewayConfig:
  openshell.gateway:
    enable_gateway_service_routing: true
```

### 2. Configure credentials

Create the following Secrets in the bridge namespace. Grant the discovery identity permission to call `ListServices` in each configured workspace. The RPC requires the `sandbox:read` scope and at least the workspace user role. [ListServices authorization](https://github.com/ai-openshell/openshell/blob/v0.1.11/proto/openshell.proto#L261-L267)

| Helm value | Secret keys | Purpose |
|---|---|---|
| `tlsSecret` | `tls.crt`, `tls.key` | Serve HTTPS for the public application hostname |
| `gateway.caSecret` | `ca.crt` | Verify the Gateway certificate in both containers |
| `discovery.clientSecret` | `tls.crt`, `tls.key` | Authenticate route-sync to the Gateway with a client certificate |
| `discovery.tokenSecret` | `token` | Authenticate route-sync with a raw bearer token, without the `Bearer ` prefix |
| `gateway.clientSecret` | `tls.crt`, `tls.key` | Authenticate Envoy to the Gateway when it requires a client certificate |
| `visitorCASecret` | `ca.crt` | Require visitors to present a client certificate signed by a trusted CA |

Provide a discovery certificate, a token, or both. For token-only discovery, set `discovery.clientSecret: ""` and specify `discovery.tokenSecret`. Only route-sync mounts discovery credentials.

### 3. Install the bridge

Save the example below as `tenant.yaml`. Set `image` to a [build of this revision](#build-and-test) available to your cluster. The example uses the local build tag. Replace the hostnames, workspaces, and Secret names with your deployment values. The Gateway certificate must cover `gateway.serverName` in its DNS subject alternative names. Both containers use the same Gateway TLS port. The example assumes the Gateway requires a client certificate from Envoy.

```yaml
image: openshell-service-bridge:0.1.0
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

## Route lifecycle

- **Discovery.** Each replica independently polls 1–64 workspaces. The default polling interval is 10 seconds, with an 8-second deadline for all pages of a workspace. A complete empty result removes that workspace's routes. The default limit of 4,096 applies to the combined routes and to the records read in a single workspace.
- **Failures.** A transient failure, interrupted page sequence, or repeated page token preserves the last complete result. Retries back off from 1 to 30 seconds. The bridge withdraws stale routes after `discovery.maxStale` (2 minutes by default). Set it higher than the polling interval plus the request timeout. Access denial, a missing workspace, invalid hostnames, cross-workspace records, or exceeding the route limit withdraws the affected workspace immediately.
- **Readiness.** Each workspace must first return a complete result or a definitive error. At least one workspace must have a valid result, and Envoy must have loaded the current RDS version. Envoy's admin listener binds to loopback.
- **Updates.** The bridge replaces the RDS file only when its contents change. Removing a route blocks new requests. Existing WebSockets and long-lived streams remain subject to endpoint behavior and idle timeouts.
- **Credential rotation.** The sync process rereads the token on each poll and loads the CA, certificate, and key on each new connection. It reads the certificate and key from the same Kubernetes Secret generation. It reconnects on the first poll after one minute. When Envoy's static TLS files change, run `kubectl -n openshell rollout restart deployment/service-bridge`.

## Build and test

### GitHub Actions

The [Build image workflow](.github/workflows/image.yml) runs Go and Helm checks and builds Linux amd64 and arm64 images on pushes to `main` and manual runs. Download and extract the workflow artifact within seven days, then load the archive for your platform with `docker load -i bridge-amd64.tar` or `docker load -i bridge-arm64.tar`.

Both archives use `joe4hu/openshell-service-bridge:dev-<first 12 characters of the commit SHA>`. To publish the multi-platform tag to Docker Hub, configure the `DOCKERHUB_USERNAME` and `DOCKERHUB_TOKEN` repository secrets, run the workflow manually on `main`, and select **publish**.

### Local builds

Install Go 1.26.12 or later, Helm 3, Make, and Docker with BuildKit. The integration test also needs a local `envoy` executable and free ports 8081, 8443, and 9901.

```sh
make test
make integration
make image IMAGE=openshell-service-bridge:0.1.0
```

The integration test starts Envoy with the Helm-rendered bootstrap and uses a mock TLS Gateway on loopback. It exercises gRPC pagination, HTTP forwarding, TLS, readiness, and route withdrawal.

Run `make binaries` before invoking `docker build` directly. It cross-compiles static Linux binaries for amd64 and arm64. BuildKit selects the binary using `TARGETARCH`. To deploy a local build, push it to a registry the cluster can reach or preload it on the nodes, then set the chart's `image` value to the full image reference.

## Upstream implementation

The bridge adapts workspace snapshots, discovery retries, readiness, credential rotation, and connection limits from [OpenShell v0.1.14 service-router-envoy](https://github.com/ai-openshell/openshell/tree/7cccb5afd881b06427c0aa0f053f8e429befd348/crates/openshell-service-router-envoy). The upstream module selects a Supervisor using TLS SNI. This bridge selects a Gateway service by HTTP path and publishes file-based RDS updates from OpenShell v0.1.11 `ListServices` responses.

The image follows the [upstream Dockerfile](https://github.com/ai-openshell/openshell/blob/v0.1.14/deploy/docker/Dockerfile.service-router-envoy) for prebuilt binaries, a pinned Envoy digest, and a non-root entry point. See [NOTICE](NOTICE) for attribution.
