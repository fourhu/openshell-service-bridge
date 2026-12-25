# OpenShell Service Bridge Helm chart

Expose published OpenShell services by path or by subdomain. Each Pod runs route-sync and Envoy. The chart creates a Deployment, a Service and an Envoy ConfigMap.

## Install

**Chart 0.3 enables ingress NetworkPolicy with an empty allow list.** Supply the actual ingress source before deploying or upgrading. Use an enforcing CNI. The example permits only Pods labeled `app: access-proxy` in namespace `edge` on the application port. Other Kubernetes policies can grant additional access. The bridge leaves end-user authentication and authorization to the proxy or application.

Install the chart package and image from the same Actions artifact. Branch builds require preloading the archive or publishing to a registry you control. The source chart uses the local build tag.

Use Helm 3 and a Kubernetes namespace with the required Secrets. Follow the [upstream configuration guide](../../README.md#deploy-on-kubernetes) to enable Gateway routing or the Supervisor app listener. The bridge needs discovery access in each workspace.

Save a values file as `tenant.yaml`.

```yaml
networkPolicy:
  allowedFrom:
    - namespaceSelector:
        matchLabels:
          kubernetes.io/metadata.name: edge
      podSelector:
        matchLabels:
          app: access-proxy

publicHost: apps.example.com
tlsSecret: apps-tls
workspaces:
  - dev

gateway:
  host: openshell-gateway.default.svc.cluster.local
  serverName: gateway.example.com
  serviceDomain: apps.internal
  caSecret: gateway-ca

discovery:
  clientSecret: discovery-client
```

From the repository root, run the following commands.

```sh
helm upgrade --install service-bridge ./charts/openshell-service-bridge \
  --namespace openshell --values tenant.yaml --wait
kubectl -n openshell rollout status deployment/service-bridge
```

Point your HTTPS passthrough entry point at the Service on port 443. For a service named `web` in sandbox `demo` with readable hostnames, open `https://apps.example.com/dev--demo--web/`. Use the actual first DNS label for hashed names.

## Direct Supervisor routing

Merge these settings into the same values file. Keep Gateway discovery credentials in place. The CA Secret contains the CA bundle for the Supervisor listener. The bridge does not need its private key.

```yaml
routing:
  mode: supervisor
supervisor:
  serviceDomain: services.internal
  caSecret: supervisor-app-ca
  discovery:
    mode: watch
```

Each replica opens one watch per workspace. OpenShell v0.1.11 allows four watches per principal per Gateway process. Count overlapping Pods during upgrades. For larger deployments, use `supervisor.discovery.mode: snapshot` with a polling interval shorter than the route leases.

Two replicas × two workspaces × one stream per workspace already use four streams. The default extra rollout Pod raises demand to six and Helm rejects the release. For that layout select Snapshot, or permit reduced availability by setting `rollingUpdate.maxSurge: 0` and `rollingUpdate.maxUnavailable: 1`. Snapshot reduces concurrent RPCs per Pod based on peak replicas and retries throttled requests with jitter.

## Operational limits

- Gateway mode omits HTTP/2-only services. Unmatched paths return 404. Check the warning logs and `openshell_service_bridge_skipped_services` at `/metrics` on port 8081. For HTTP/2 backends, use Supervisor with HTTP/2 through the entire request path.
- Path mode automatically uses the matched route for redirects, cookie paths and selected HTML attributes. No application list is needed when sandboxes change. `routing.rewriteRedirects` controls redirects alone. The filter does not rewrite URLs that JavaScript constructs at runtime. See [dynamic applications](../../README.md#dynamic-applications) and [browser checks](../../docs/path-compatibility.md).
- All paths on one host share a browser origin. For separate origins, use `routing.addressing: subdomain`, wildcard DNS and wildcard TLS. Do not share parent-domain cookies between untrusted applications.
- Each Pod maintains its own route view. Updates converge asynchronously. Clients must reconnect long-lived streams after termination. See the [rollout and discovery guide](../../README.md#replicas-and-rollouts) for concurrency limits and failure behavior.

## Values

See [values.yaml](values.yaml) for all defaults and [values.schema.json](values.schema.json) for validation rules.

| Value | Purpose | Default |
| --- | --- | --- |
| `rollingUpdate.maxSurge`, `rollingUpdate.maxUnavailable` | Absolute Pod counts | `1`, `0` |
| `podDisruptionBudget.enabled`, `podDisruptionBudget.minAvailable` | Voluntary eviction protection for 2+ replicas | `true`, `1` |
| `topologySpreadConstraints` | Release-scoped scheduling | Prefer spreading across hosts |
| `drainSeconds` | Graceful Envoy drain time, plus five seconds for Pod exit | `20` |
| `networkPolicy.enabled` | Manage inbound Pod access | `true` |
| `networkPolicy.allowedFrom`, `networkPolicy.metricsFrom` | Kubernetes NetworkPolicyPeer lists for HTTPS and status ports | `[]` each |
| `routing.rewriteRedirects` | Prefix root-relative and public-host HTTP redirects in path mode | `true` |
| `routing.addressing` | `path` or `subdomain` | `path` |
| `replicaCount` | Number of bridge Pods | `1` |
| `image.repository` | Shared image for both containers | `joe4hu/openshell-service-bridge` |
| `image.tag` | Image tag | Empty uses the chart's appVersion |
| `image.pullPolicy` | Kubernetes image pull policy | `IfNotPresent` |
| `imagePullSecrets` | Registry Secret references | `[]` |
| `fullnameOverride` | Base name for resources | Release name |
| `service.type`, `service.port` | HTTPS Service | `ClusterIP`, `443` |
| `service.annotations` | Service annotations | `{}` |
| `publicHost`, `tlsSecret` | Application host and TLS Secret with tls.crt and tls.key | `apps.example.com`, `apps-tls` |
| `visitorCASecret` | Require visitor certificates using ca.crt | Disabled |
| `workspaces` | Explicit workspace names | `[default]` |
| `routing.mode` | Application upstream | `gateway` |
| `gateway` | gRPC connection, TLS and Gateway routing settings | See values.yaml |
| `supervisor` | App listener domain, CA and discovery mode | Watch when enabled |
| `discovery` | Client Secret, bearer token Secret, timers and route limit | See values.yaml |
| `routeSync.resources`, `envoy.resources` | Container requests and limits | `{}` each |
| `podLabels`, `podAnnotations` | Additional Pod metadata | `{}` each |
| `podSecurityContext`, `securityContext` | Pod and container security settings | Non-root, read-only root filesystems |
| `nodeSelector`, `affinity`, `tolerations` | Pod scheduling | Unset |

## Upgrade from chart 0.2

Add the ingress peer list shown above before applying the upgrade. The new policy can affect old Pods immediately because selectors stay stable. Check the Watch budget and use the matching route-sync build. Keep the same release name and namespace. The default Service name and Deployment selector remain unchanged. Use the new chart defaults with your previous overrides. Avoid `--reuse-values` alone because it can omit newly introduced defaults.

The chart still accepts a full image reference as a string and the old `replicas` value. Replace the string with `image.repository` and `image.tag` together. Remove `replicas` when moving to `replicaCount` because the legacy value takes precedence.

```yaml
replicaCount: 2
image:
  repository: joe4hu/openshell-service-bridge
  tag: dev-0d684080a575
  pullPolicy: IfNotPresent
```
