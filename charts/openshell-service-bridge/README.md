# OpenShell Service Bridge Helm chart

Expose published OpenShell services under a single HTTPS hostname. Each Pod runs route-sync and Envoy. The chart creates a Deployment, a Service and an Envoy ConfigMap.

## Install

Use Helm 3 and a Kubernetes namespace with the required Secrets. Follow the [upstream configuration guide](https://github.com/fourhu/openshell-service-bridge#deploy-on-kubernetes) to enable Gateway routing or the Supervisor app listener. The bridge needs discovery access in each workspace.

Save a values file as `tenant.yaml`.

```yaml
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

## Values

See [values.yaml](values.yaml) for all defaults and [values.schema.json](values.schema.json) for validation rules.

| Value | Purpose | Default |
| --- | --- | --- |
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

Keep the same release name and namespace. The default Service name and Deployment selector remain unchanged. Use the new chart defaults with your previous overrides. Avoid `--reuse-values` alone because it can omit newly introduced defaults.

The chart still accepts a full image reference as a string and the old `replicas` value. Replace the string with `image.repository` and `image.tag` together. Remove `replicas` when moving to `replicaCount` because the legacy value takes precedence.

```yaml
replicaCount: 2
image:
  repository: joe4hu/openshell-service-bridge
  tag: dev-0d684080a575
  pullPolicy: IfNotPresent
```
